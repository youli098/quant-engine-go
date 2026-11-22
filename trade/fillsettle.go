package trade

// fillsettle.go — [2026-11-22 撤单逻辑修复] 部分成交的窗口后决策: 留仓 / 补单 / 弃单。
//
// 机制真相(OKX 订单原始记录实测, 勿再翻案):
//
//	入场限价单是【排队单】—— PROS 333→2 张那单的余量活了 2.3 秒被旧码撤掉
//	(cancelSource=1=用户撤单), AI 的余量 176 张在 +0.96s 真实成交。
//	"吃不满"的主因是旧码 1~2 秒内就撤余量, 不是盘口快照失真(那是次因)。
//
// 用户定规(2026-11-22): 挂单期间别动它, 等窗口结束再决策。决策三档:
//
//	≥50%              → 留仓, 按实际成交挂保护单
//	5%~50%            → 补单一次(按当前盘口对手价±IOC窗), 补完仍低于弃单线则弃单
//	<5% 或名义<$10    → 弃单: 残仓平掉不占床(冷却30min, 连亏计数豁免)
//
// 阈值 env 可调(默认即最优): FILL_KEEP_PCT=50 / FILL_DISCARD_PCT=5 /
// FILL_DISCARD_MIN_USD=10 / FILL_WAIT_SEC=120 / FILL_TOPUP_WAIT_SEC=30。

import (
	"math"
	"time"
)

// fillTier 部分成交处置档位。
type fillTier int

const (
	fillTierDiscard fillTier = iota // 弃单: 残仓平掉
	fillTierTopup                   // 补单一次
	fillTierKeep                    // 留仓
)

// decideFillTier 纯函数: 按成交比例与名义定档。阈值均为"比例小数/美元"口径
// (调用方把 env 的百分数除好再传), 便于单测钉边界。
//
//	名义 < discMinUsd          → 弃单(钱太少, 哪怕比例高也不值得占床)
//	比例 < discPct             → 弃单(残仓是事故不是仓位)
//	比例 < keepPct             → 补单
//	其余                       → 留仓
func decideFillTier(fillSize, size, fillPx, ctVal, keepPct, discPct, discMinUsd float64) fillTier {
	if fillSize <= 0 || size <= 0 {
		return fillTierDiscard
	}
	notional := fillSize * fillPx * ctVal
	if fillPx <= 0 || ctVal <= 0 {
		notional = 0 // 面值/价格缺失时保守: 只看比例
	}
	if notional < discMinUsd {
		return fillTierDiscard
	}
	ratio := fillSize / size
	if ratio < discPct {
		return fillTierDiscard
	}
	if ratio < keepPct {
		return fillTierTopup
	}
	return fillTierKeep
}

// mergeFillVWAP 纯函数: 补单成交并入原成交 → 合量 + 成交量加权均价。
func mergeFillVWAP(sz0, px0, sz1, px1 float64) (float64, float64) {
	if sz1 <= 0 {
		return sz0, px0
	}
	if sz0 <= 0 {
		return sz1, px1
	}
	sz := sz0 + sz1
	if sz <= 0 {
		return 0, 0
	}
	px := (sz0*px0 + sz1*px1) / sz
	if px0 <= 0 {
		px = px1
	}
	if px1 <= 0 {
		px = px0
	}
	return sz, px
}

// fillTopup [补单] 把没成交的差额按当前盘口补上(一次, 不递归):
//
//	对手价 ± ENTRY_IOC_CAP_PCT 限价(有价格上限保护, 不追飞刀), 等 FILL_TOPUP_WAIT_SEC
//	(默认30s)或订单终态, 返回实际补入张数与均价(补不进返回 0, 上层按弃单线裁决)。
//	差额太小过不了 OKX minSz/最小名义($5) 时直接放弃(留仓量本来就在 5% 以上)。
func (e *Executor) fillTopup(symbol, direction string, want float64) (float64, float64) {
	if want <= 0 || e.client == nil {
		return 0, 0
	}
	lotSz := e.lotSzOf(symbol)
	want = math.Floor(want/lotSz+1e-9) * lotSz
	if want <= 0 {
		return 0, 0
	}
	bid, ask, err := e.client.GetBestBidAsk(symbol)
	if err != nil {
		logWarn("executor", "[补单] %s 盘口获取失败, 放弃补单: %v", symbol, err)
		return 0, 0
	}
	iocCap := envFloat("ENTRY_IOC_CAP_PCT", 0.2) / 100.0
	tk := e.tickSzOf(symbol)
	if tk <= 0 {
		tk = 1e-6
	}
	side := "buy"
	pxStr := formatPriceTickSz(parsePx(ask)*(1+iocCap), tk)
	if direction == "sell" {
		side = "sell"
		pxStr = formatPriceTickSz(parsePx(bid)*(1-iocCap), tk)
	}
	pxVal := parsePx(pxStr)
	// minSz/最小名义闸: 太小的差额 OKX 会拒(51121/51008), 提前放弃不白跑
	if inst := e.instOf(symbol); inst != nil {
		sz2, ok, reason := ensureLegalOrderSize(want, pxVal, lotSz, inst.MinSz, inst.CtVal)
		if !ok {
			logWarn("executor", "[补单] %s 差额%.4g张不合法(%s), 放弃补单", symbol, want, reason)
			return 0, 0
		}
		want = sz2
	}
	szStr := formatSize(want, lotSz)
	res, err := e.client.PlaceOrderIOCWithID(symbol, side, "", "limit", szStr, pxStr, newClOrdID())
	if err != nil || res == nil || res.OrderID == "" {
		logWarn("executor", "[补单] %s 下单失败(差额%s张@%s): %v", symbol, szStr, pxStr, err)
		return 0, 0
	}
	logInfo("executor", "[补单] %s 差额%.4g张已挂出(%s %s ordId=%s), 等成交", symbol, want, side, pxStr, res.OrderID)
	deadline := int(envFloat("FILL_TOPUP_WAIT_SEC", 30))
	if deadline < 2 {
		deadline = 2
	}
	acc, avg := 0.0, 0.0
	for i := 0; i < deadline; i++ {
		time.Sleep(1 * time.Second)
		state, a, p, sErr := e.client.GetOrderState(symbol, res.OrderID)
		if sErr != nil {
			continue
		}
		if a > acc {
			acc, avg = a, p
		}
		if state == "filled" || state == "canceled" {
			break
		}
	}
	if acc < want-1e-9 {
		// 还有余量(或零成交): 撤掉防留尾巴; 51400=已成交/已撤 幂等
		if _, cerr := e.client.CancelOrder(symbol, res.OrderID); cerr != nil {
			logWarn("executor", "[补单] %s 撤余量: %v (可能已终态)", symbol, cerr)
		}
	}
	if acc <= 0 {
		return 0, 0
	}
	if avg <= 0 {
		if px, perr := e.client.GetTickerPrice(symbol); perr == nil && px > 0 {
			avg = px
		}
	}
	return acc, avg
}
