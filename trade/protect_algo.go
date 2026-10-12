package trade

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// protect_algo.go — 孤儿保护单认领校验 [2026-10-11 P1]。
//
// 背景: 多条链路把「OKX 上有 pending 保护单」直接认领给本地仓位(回填 AlgoID/
// 复用不重挂/免补挂)。但交易所上可能躺着**孤儿单** —— 旧仓位平掉后残留、
// 或别的仓位挂的单(net 模式保护单不是 reduceOnly, 触发会反向开仓)。
// 把孤儿单认领成"本仓已有保护" = 本仓实际裸奔 + 孤儿触发反向开仓, 双重事故。
//
// 认领前必须四重校验(ValidProtectAlgo), 校验不过一律当作"无保护单"处理,
// 走新挂流程(fail-safe: 宁可多挂/多撤+告警, 不猜)。
//
// 校验项(全部通过才认领):
//   ①方向: algo 的 side 必须是"平掉本仓"的方向(多单保护单=卖方向, 空单=买方向);
//   ②张数: 0 < algoSz ≤ posSz×1.25(部分保护单合法——覆盖校验器按总覆盖记账;
//     超整仓25%以上=疑旧仓大单, 拒), sz 缺失/解析失败=不合法;
//   ③触发价带: slTriggerPx 距 entryPx 在 0.2%~30% 内(解析失败=不合法);
//   ④年代: algo 行有 cTime/uTime 时必须晚于持仓开仓时刻(孤儿单是旧仓遗留,
//     创建时间早于新仓开仓)。双方任一时间拿不到 → 前三条通过即通过,
//     但打 logWarn「algo年代不可验」可见化。

const (
	// protectAlgoSzTol 张数容差: 保护单张数与持仓张数偏差上限(±25%),
	// 覆盖拆单/部分成交后的正常偏差, 超出即疑孤儿单。
	protectAlgoSzTol = 0.25
	// protectAlgoSLMinPct / protectAlgoSLMaxPct 触发价距入场价的合理带宽。
	protectAlgoSLMinPct = 0.2
	protectAlgoSLMaxPct = 30.0
)

// ValidProtectAlgo 孤儿保护单四重校验(纯函数+时间戳可验性告警)。
//
//	posSide     持仓方向 "buy"(多)/"sell"(空) —— 保护单方向必须与之相反;
//	posSz       持仓张数(正数);
//	entryPx     入场价(正数);
//	posOpenTime 持仓开仓时刻; 零值=拿不到, ④降级放行并 logWarn。
//
// algo 为 GetPendingProtectAlgos/GetAllPendingProtectAlgos 返回的原始行
// (字段: side/sz/slTriggerPx/cTime/uTime, 金额与时间为 OKX 字符串)。
func ValidProtectAlgo(algo map[string]interface{}, posSide string, posSz, entryPx float64, posOpenTime time.Time) bool {
	if algo == nil {
		return false
	}
	// ①方向: 保护单是"平仓"方向 —— 空单的保护单是平空的买方向, 多单=卖方向。
	wantSide := "sell"
	if posSide == "sell" {
		wantSide = "buy"
	}
	if got := strings.ToLower(algoStr(algo, "side")); got != wantSide {
		return false
	}
	// ②张数: 0 < algoSz ≤ posSz×1.25 — 部分保护单(覆盖校验缺口补挂)合法;
	//   超整仓 25% 以上 = 疑旧仓遗留大单, 拒。sz 缺失/解析失败/非正 = 不合法(不猜)。
	if posSz <= 0 {
		return false
	}
	algoSz, ok := algoFloat(algo, "sz")
	if !ok || algoSz <= 0 {
		return false
	}
	if algoSz > posSz*(1.0+protectAlgoSzTol) {
		return false
	}
	// ③触发价带: slTriggerPx 距 entryPx 在 0.2%~30%; 解析失败/非正 = 不合法。
	if entryPx <= 0 {
		return false
	}
	slPx, ok := algoFloat(algo, "slTriggerPx")
	if !ok || slPx <= 0 {
		return false
	}
	if dist := math.Abs(slPx-entryPx) / entryPx * 100; dist < protectAlgoSLMinPct || dist > protectAlgoSLMaxPct {
		return false
	}
	// ④年代: 有 cTime/uTime 必须晚于开仓时刻; 拿不到时间戳 → 前三条通过即通过。
	algoMs, hasAlgoTime := algoTimeMs(algo)
	if !hasAlgoTime || posOpenTime.IsZero() {
		logWarn("protect", "algo年代不可验(algo时间=%v 开仓时刻=%v), 前三条已过按认领处理", hasAlgoTime, posOpenTime)
		return true
	}
	return time.UnixMilli(algoMs).After(posOpenTime)
}

// PosOpenTimeFor 校验④年代用的"可信开仓时刻": 近似合成的 EntryTime(重启恢复时
// 取 time.Now())不是真实开仓时刻, 拿它校验会把重启前挂的合法保护单误判成孤儿
// (cTime 早于合成时刻) → 返回零值走"年代不可验"降级(logWarn)。
func PosOpenTimeFor(p *Position) time.Time {
	if p == nil || p.EntryTimeApprox || p.EntryTime.IsZero() {
		return time.Time{}
	}
	return p.EntryTime
}

// FirstValidProtectAlgo 在候选保护单行里找第一条通过四重校验的, 返回其 algoId。
// 没有合法行 → ("", false), 调用方按"无保护单"走新挂流程(不认领孤儿单)。
func FirstValidProtectAlgo(rows []map[string]interface{}, posSide string, posSz, entryPx float64, posOpenTime time.Time) (string, bool) {
	for _, a := range rows {
		if id, _ := a["algoId"].(string); id != "" && ValidProtectAlgo(a, posSide, posSz, entryPx, posOpenTime) {
			return id, true
		}
	}
	return "", false
}

// algoStr 取 algo 行的字符串字段; 缺失/类型不符返回 ""。
func algoStr(a map[string]interface{}, key string) string {
	if v, ok := a[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// algoFloat 取 algo 行的数值字段(OKX 返回字符串数字, 测试/fixture 里可能是 float64)。
// 缺失/解析失败返回 (0, false) —— 调用方按"不合法"处理, 不给合理默认值蒙混。
func algoFloat(a map[string]interface{}, key string) (float64, bool) {
	switch v := a[key].(type) {
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
}

// algoTimeMs 取 algo 行的毫秒时间戳(cTime 优先, uTime 兜底)。
func algoTimeMs(a map[string]interface{}) (int64, bool) {
	for _, key := range []string{"cTime", "uTime"} {
		switch v := a[key].(type) {
		case string:
			if ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && ms > 0 {
				return ms, true
			}
		case float64:
			if v > 0 {
				return int64(v), true
			}
		}
	}
	return 0, false
}
