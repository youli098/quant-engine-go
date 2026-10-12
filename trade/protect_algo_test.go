package trade

import (
	"testing"
	"time"
)

// protect_algo_test.go — ValidProtectAlgo 四重校验, 每项一个反例 + 通过样例。
// [2026-10-11 P1] 孤儿保护单不得被认领成本仓保护(认领=本仓裸奔+孤儿触发反向开仓)。

// validAlgoRow 一张"本该被认领"的合法保护单(空单保护单: side=buy 平空)。
func validAlgoRow() map[string]interface{} {
	return map[string]interface{}{
		"algoId":      "algo-1",
		"instId":      "TIA-USDT-SWAP",
		"side":        "buy", // 平空方向
		"sz":          "100",
		"slTriggerPx": "0.6500", // 距入场 0.6300 约 3.17%
		"cTime":       "1728600000000",
	}
}

func TestValidProtectAlgo_通过(t *testing.T) {
	openT := time.UnixMilli(1728590000000)
	if !ValidProtectAlgo(validAlgoRow(), "sell", 100, 0.6300, openT) {
		t.Fatal("方向/张数/价带/年代全对的保护单必须认领")
	}
	// 多单: 保护单是平多的卖方向
	long := validAlgoRow()
	long["side"] = "sell"
	if !ValidProtectAlgo(long, "buy", 100, 0.6300, openT) {
		t.Fatal("多单的卖方向保护单必须认领")
	}
}

// ①方向反例: 空单的保护单是平空的买方向, 拿到卖方向单 = 孤儿/别人的单。
func TestValidProtectAlgo_反例_方向不符(t *testing.T) {
	openT := time.UnixMilli(1728590000000)
	a := validAlgoRow()
	a["side"] = "sell" // 空单持仓却认到卖方向单(会反向开仓)
	if ValidProtectAlgo(a, "sell", 100, 0.6300, openT) {
		t.Fatal("方向与持仓不匹配的保护单不得认领")
	}
	// side 缺失 = 不合法, 不猜
	b := validAlgoRow()
	delete(b, "side")
	if ValidProtectAlgo(b, "sell", 100, 0.6300, openT) {
		t.Fatal("side 缺失必须按不合法处理")
	}
}

// ②张数反例: |algoSz-posSz|/posSz > 25% = 孤儿单张数对不上, 认了会导致部分裸奔。
func TestValidProtectAlgo_反例_张数不符(t *testing.T) {
	openT := time.UnixMilli(1728590000000)
	a := validAlgoRow()
	a["sz"] = "130" // 仓位 100, 超整仓30% = 疑旧仓大单
	if ValidProtectAlgo(a, "sell", 100, 0.6300, openT) {
		t.Fatal("超整仓25%以上的保护单不得认领")
	}
	// [2026-10-12 新语义] 部分保护单(覆盖校验缺口补挂)合法: 70/100 应认领
	partial := validAlgoRow()
	partial["sz"] = "70"
	if !ValidProtectAlgo(partial, "sell", 100, 0.6300, openT) {
		t.Fatal("部分保护单(70<100)在新语义下必须认领——覆盖校验按总覆盖记账")
	}
	// sz 缺失/解析失败 = 不合法
	b := validAlgoRow()
	b["sz"] = "abc"
	if ValidProtectAlgo(b, "sell", 100, 0.6300, openT) {
		t.Fatal("sz 解析失败必须按不合法处理")
	}
	c := validAlgoRow()
	delete(c, "sz")
	if ValidProtectAlgo(c, "sell", 100, 0.6300, openT) {
		t.Fatal("sz 缺失必须按不合法处理")
	}
}

// ③触发价带反例: slTriggerPx 距 entryPx 必须在 0.2%~30%。
func TestValidProtectAlgo_反例_触发价带外(t *testing.T) {
	openT := time.UnixMilli(1728590000000)
	tooNear := validAlgoRow()
	tooNear["slTriggerPx"] = "0.6305" // 距 0.6300 仅 0.08% —— 贴身假止损
	if ValidProtectAlgo(tooNear, "sell", 100, 0.6300, openT) {
		t.Fatal("slTriggerPx 距入场 <0.2% 的贴身单不得认领")
	}
	tooFar := validAlgoRow()
	tooFar["slTriggerPx"] = "0.8500" // 距 0.6300 约 35%
	if ValidProtectAlgo(tooFar, "sell", 100, 0.6300, openT) {
		t.Fatal("slTriggerPx 距入场 >30% 的失控单不得认领")
	}
	bad := validAlgoRow()
	bad["slTriggerPx"] = "n/a"
	if ValidProtectAlgo(bad, "sell", 100, 0.6300, openT) {
		t.Fatal("slTriggerPx 解析失败必须按不合法处理")
	}
}

// ④年代反例: algo 创建时间早于持仓开仓时刻 = 旧仓遗留孤儿单。
func TestValidProtectAlgo_反例_年代早于开仓(t *testing.T) {
	openT := time.UnixMilli(1728610000000) // 开仓晚于 algo cTime(1728600000000)
	if ValidProtectAlgo(validAlgoRow(), "sell", 100, 0.6300, openT) {
		t.Fatal("创建时间早于开仓时刻的孤儿单不得认领")
	}
}

// ④可验性降级: 双方任一时间戳拿不到 → 前三条通过即通过(带 logWarn)。
func TestValidProtectAlgo_时间不可验降级放行(t *testing.T) {
	openT := time.UnixMilli(1728590000000)
	noTime := validAlgoRow()
	delete(noTime, "cTime")
	if !ValidProtectAlgo(noTime, "sell", 100, 0.6300, openT) {
		t.Fatal("algo 无时间戳时前三条通过应放行(附年代不可验告警)")
	}
	if !ValidProtectAlgo(validAlgoRow(), "sell", 100, 0.6300, time.Time{}) {
		t.Fatal("开仓时刻缺失时前三条通过应放行(附年代不可验告警)")
	}
}

func TestFirstValidProtectAlgo_跳过孤儿认领合法行(t *testing.T) {
	openT := time.UnixMilli(1728590000000)
	orphan := validAlgoRow() // 超整仓的孤儿(旧仓大单)
	orphan["sz"] = "999"
	orphan["algoId"] = "orphan"
	good := validAlgoRow()
	good["algoId"] = "good"
	id, ok := FirstValidProtectAlgo([]map[string]interface{}{orphan, good}, "sell", 100, 0.6300, openT)
	if !ok || id != "good" {
		t.Fatalf("应跳过孤儿行认领合法行, got id=%q ok=%v", id, ok)
	}
	if _, ok := FirstValidProtectAlgo([]map[string]interface{}{orphan}, "sell", 100, 0.6300, openT); ok {
		t.Fatal("全部为孤儿时不得认领")
	}
}
