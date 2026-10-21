package trade

import (
	"math"
	"strconv"
	"testing"
	"time"
)

// p0p1_fixes_test.go — [2026-10-21 P0/P1/P2 必加测试]
//   ① 补保护永不产生 trigger+reduceOnly 组合(OKX 拒 51205 = 死路), tp=0 场景必须走双腿 OCO
//   ② calcStopsRef 几何钉死: 空单 SL=min(12ATR,8%)/地板2%/TP=36ATR地板4%,
//      多单 SL=min(16ATR,8%)/地板2%/TP=24ATR地板4% 的代表性场景逐位断言(回测最优参数防漂移钉)
//   ③ 防线②收窄后 SL<2% 地板 = 拒挂(绝不开贴身止损仓, 也绝不放宽)
//   ④ ClosePositionLimit 失败必须清 AlgoID(交看门狗接管, 不留"假保护"失明状态)
//   ⑤ 占位TP存0 + 重建读回 tp=0 仍走 placeholderTP 双腿(全链只有一套"0=无止盈"语义)

// === ① 补保护永不产生 trigger+reduceOnly 组合 ===

// assertNoTriggerOnlyOrder 断言挂单请求体里没有"单腿 trigger+reduceOnly"形态:
// OKX 拒 trigger+reduceOnly(sCode 51205, 实测4/4必败), 保护单必须双腿 OCO。
func assertNoTriggerOnlyOrder(t *testing.T, bodies []map[string]string) {
	t.Helper()
	if len(bodies) == 0 {
		t.Fatal("没有任何挂单请求体可断言")
	}
	for i, b := range bodies {
		if b["ordType"] != "oco" {
			t.Fatalf("第%d张挂单 ordType=%q, 必须是 oco(双腿; trigger+reduceOnly 被OKX拒51205)", i+1, b["ordType"])
		}
		if b["slTriggerPx"] == "" || b["tpTriggerPx"] == "" {
			t.Fatalf("第%d张挂单必须双腿齐挂(SL=%q TP=%q), 单腿trigger=51205死路: %v",
				i+1, b["slTriggerPx"], b["tpTriggerPx"], b)
		}
		if b["reduceOnly"] != "true" {
			t.Fatalf("第%d张保护单必须 reduceOnly=true, got %q", i+1, b["reduceOnly"])
		}
	}
}

func pxOf(t *testing.T, s string) float64 {
	t.Helper()
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatalf("挂单价格解析失败 %q: %v", s, err)
	}
	return v
}

// TestMergeProtectFull_补保护永不TriggerReduceOnly [①] tp=0(占位语义=无止盈) 场景:
// 原实现走 PlaceTriggerOrder(trigger+reduceOnly) → OKX 必拒 51205 → 补保护永远挂不上。
// 必须走 placeholderTP 极远占位 + 双腿 OCO。
func TestMergeProtectFull_补保护永不TriggerReduceOnly(t *testing.T) {
	const sym = "P01TRIG-USDT-SWAP"
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{
		{"instId": sym, "pos": "-100", "availPos": "100", "avgPx": "0.63"},
	}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	openT := time.Now().Add(-5 * time.Minute)
	e.positions[sym] = &Position{
		Symbol: sym, Side: "sell", EntryPrice: 0.63, Size: 100,
		StopLoss: 0.65, TakeProfit: 0, // [P0-2] 占位TP语义: 本地存0 = 无止盈
		EntryTime: openT, Filled: true, FilledAt: openT,
	}

	// tp=0: 补保护必须挂双腿 OCO(极远占位TP), 绝不产生 trigger+reduceOnly
	algoID, ok := e.mergeProtectFull(sym, "sell", 100, 0.65, 0)
	if !ok || algoID == "" {
		t.Fatalf("tp=0 也必须挂出全仓保护(双腿OCO), got ok=%v algoID=%q", ok, algoID)
	}
	bodies := m.placedBodies()
	assertNoTriggerOnlyOrder(t, bodies)
	tpPx := pxOf(t, bodies[0]["tpTriggerPx"])
	// 空单占位TP = 1% 价(极远不可达, 语义=不挂止盈)
	if math.Abs(tpPx-0.63*0.01) > 1e-6 {
		t.Fatalf("tp=0 应挂 placeholderTP(空=1%%价=0.0063), got %v", tpPx)
	}
	if math.Abs(pxOf(t, bodies[0]["slTriggerPx"])-0.65) > 1e-6 {
		t.Fatalf("SL 必须原几何 0.65, got %q", bodies[0]["slTriggerPx"])
	}
}

// TestCheckProtectCoverage_tp0缺口补保护走双腿 [①] 覆盖校验补保护链(读 pos.TakeProfit=0)
// 同样不得走 trigger 单腿, 必须 placeholderTP 双腿 OCO。
func TestCheckProtectCoverage_tp0缺口补保护走双腿(t *testing.T) {
	const sym = "P01COV-USDT-SWAP"
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{
		{"instId": sym, "pos": "-100", "availPos": "100", "avgPx": "0.63"},
	}
	// 已有 40 张保护 → 缺口 60 → 合并式挂一副全仓 100 张
	m.algoRows = []map[string]interface{}{
		{"algoId": "part-1", "instId": sym, "side": "buy", "sz": "40", "slTriggerPx": "0.65", "reduceOnly": "true"},
	}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	openT := time.Now().Add(-5 * time.Minute)
	e.positions[sym] = &Position{
		Symbol: sym, Side: "sell", EntryPrice: 0.63, Size: 100,
		StopLoss: 0.65, TakeProfit: 0, // 占位TP语义
		EntryTime: openT, Filled: true, FilledAt: openT,
	}

	e.CheckProtectCoverageNow(nil)

	bodies := m.placedBodies()
	assertNoTriggerOnlyOrder(t, bodies)
	found := false
	for _, b := range bodies {
		if sz := pxOf(t, b["sz"]); math.Abs(sz-100) < 1e-9 {
			found = true
		}
	}
	if !found {
		t.Fatalf("合并式补保护应挂一副全仓100张双腿OCO, bodies=%v", bodies)
	}
}

// === ② calcStopsRef 几何钉死(回测最优参数防漂移) ===

// atrStopsPct 回测终审最优参数(策略侧, 与 signal 路由同口径):
//
//	空单: SL=min(12×ATR, 8%) 地板2% / TP=36×ATR 地板4%
//	多单: SL=min(16×ATR, 8%) 地板2% / TP=24×ATR 地板4%
//
// 只为钉死 calcStopsRef 输入口径, 不替代 signal 侧实现。
func atrStopsPct(direction string, atr float64) (slPct, tpPct float64) {
	if direction == "sell" {
		slPct, tpPct = 12*atr, 36*atr
	} else {
		slPct, tpPct = 16*atr, 24*atr
	}
	if slPct > 8.0 {
		slPct = 8.0
	}
	if slPct < 2.0 {
		slPct = 2.0
	}
	if tpPct < 4.0 {
		tpPct = 4.0
	}
	return slPct, tpPct
}

// TestCalcStopsRef_回测几何钉死 [②] 代表性场景逐位断言(Float64bits 相等 = 逐位):
// 基准 basis=max(price,refClosed)、SL/TP 距离、空单TP钳到1%价、999=不挂止盈 全部钉死。
// 任何对 calcStopsRef 口径的改动都会在此炸出(=回测最优几何漂移)。
func TestCalcStopsRef_回测几何钉死(t *testing.T) {
	type scen struct {
		name           string
		price, ref     float64
		dir            string
		atr            float64 // >=0: 按回测最优参数(12/16×ATR封顶8%/地板2%, 36/24×ATR地板4%)推导
		slPct, tpPct   float64 // atr<0 时直接用(999 显式不挂止盈标记场景)
		wantSL, wantTP float64
	}
	cases := []scen{
		// 空单 IRYS实况 ATR=3.53%: SL=min(42.36,8)=8%, TP=36×3.53=127.08% → TP钳到1%价
		{"空单_IRYS_ATR3.53", 0.01544, 0, "sell", 3.53, 0, 0, 0.0166752, 0.0001544},
		// 空单低波动 ATR=0.1%: SL=1.2%→地板2%, TP=3.6%→地板4%
		{"空单_低波动ATR0.1", 0.50, 0, "sell", 0.1, 0, 0, 0.51, 0.48},
		// 多单 ATR=1%: SL=min(16,8)=8%, TP=24%
		{"多单_ATR1", 100.0, 95.0, "buy", 1.0, 0, 0, 92.0, 124.0},
		// 多单地板 ATR=0.05%: SL→2%, TP→4%
		{"多单_地板ATR0.05", 10.0, 0, "buy", 0.05, 0, 0, 9.8, 10.4},
		// basis=max(price,refClosed): ref=120 > price=100 → 距离按 120 算, 锚仍 price
		{"多单_basis取refClosed", 100.0, 120.0, "buy", 1.0, 0, 0, 90.4, 128.8},
		// 999 = 显式不挂止盈 → TP=0(挂单层用占位腿, 不在这里出价)
		{"空单_999不挂止盈", 0.63, 0, "sell", -1, 8, 999, 0.6804, 0.0},
	}
	for _, c := range cases {
		slPct, tpPct := c.slPct, c.tpPct
		if c.atr >= 0 {
			slPct, tpPct = atrStopsPct(c.dir, c.atr)
		}
		sl, tp := calcStopsRef(c.price, c.ref, c.dir, slPct, tpPct)
		if math.Float64bits(sl) != math.Float64bits(c.wantSL) {
			t.Fatalf("%s: SL 逐位漂移: got %.17g (bits=%x) want %.17g (bits=%x) [slPct=%.4f]",
				c.name, sl, math.Float64bits(sl), c.wantSL, math.Float64bits(c.wantSL), slPct)
		}
		if math.Float64bits(tp) != math.Float64bits(c.wantTP) {
			t.Fatalf("%s: TP 逐位漂移: got %.17g (bits=%x) want %.17g (bits=%x) [tpPct=%.4f]",
				c.name, tp, math.Float64bits(tp), c.wantTP, math.Float64bits(c.wantTP), tpPct)
		}
	}
}

// === ③ 防线②收窄后 SL<2% 地板 = 拒挂 ===

// TestSlBelowFloor_防线②地板闸 纯函数: 收窄结果 <2% → 拒挂; =2% → 放行(地板不含自身)。
func TestSlBelowFloor_防线2地板闸(t *testing.T) {
	if !slBelowFloor(100.0, 101.7) {
		t.Fatal("收窄后 1.7% < 2% 地板 → 必须拒挂")
	}
	if slBelowFloor(100.0, 102.0) {
		t.Fatal("恰好 2% 不低于地板 → 放行")
	}
	if slBelowFloor(100.0, 108.0) {
		t.Fatal("8% 宽止损不得被地板闸拦(它拦的是贴身止损)")
	}
	if slBelowFloor(0, 0) || slBelowFloor(100, 0) {
		t.Fatal("非法输入不判地板(交由调用方防御)")
	}
}

// TestPlaceOCOWithPrice_防线②收窄低于地板拒挂 [③] 行为级: OKX 实际强平价倒逼收窄后
// SL<2% → 拒挂 + 标 NeedsStopGuard(绝不开贴身止损仓, 也绝不放宽回宽值)。
func TestPlaceOCOWithPrice_防线2收窄低于地板拒挂(t *testing.T) {
	const sym = "P01FLOOR-USDT-SWAP"
	m := &mockOKX{cancelOK: true}
	// 空单入场0.63, 实际强平价0.6426 → 强平距2%; 越界收紧到 0.85×强平距 = 0.64071
	// (距锚1.7% < 2% 地板) → 必须拒挂。
	m.posRows = []map[string]interface{}{
		{"instId": sym, "pos": "-100", "availPos": "100", "avgPx": "0.63", "liqPx": "0.6426", "lever": "10"},
	}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	openT := time.Now().Add(-5 * time.Minute)
	pos := &Position{
		Symbol: sym, Side: "sell", EntryPrice: 0.63, Size: 100,
		StopLoss: 0.65, TakeProfit: 0.55, EntryTime: openT, Filled: true, FilledAt: openT,
	}
	e.positions[sym] = pos

	id, reused, _ := e.placeOCOWithPrice(sym, "sell", 100, 0.65, 0.55)
	if id != "" || reused {
		t.Fatalf("防线②收窄后SL<2%%必须拒挂, got id=%q reused=%v", id, reused)
	}
	if _, placeN := m.counts(); placeN != 0 {
		t.Fatalf("拒挂时不得发出任何挂单, placeN=%d", placeN)
	}
	if !pos.NeedsStopGuard {
		t.Fatal("拒挂后必须标 NeedsStopGuard 交看门狗接管")
	}
	// 收窄只收紧不放宽: 本地记录不得回到 0.65 宽值
	if pos.StopLoss > 0.65 {
		t.Fatalf("SL 不得被放宽: StopLoss=%v", pos.StopLoss)
	}
}

// === ④ ClosePositionLimit 失败必须清 AlgoID ===

// TestClosePositionLimit_失败清AlgoID交看门狗 [④] 撤保护后任何平仓失败分支都不得留
// p.AlgoID!=” —— 那会让 nakedSuspects 跳过 = 看门狗对零保护的仓失明。
func TestClosePositionLimit_失败清AlgoID交看门狗(t *testing.T) {
	const sym = "P01ALGO-USDT-SWAP"
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{
		{"instId": sym, "pos": "-100", "availPos": "100", "avgPx": "0.63"},
	}
	m.orderPlaceOK = false // 限价平仓单挂单失败
	m.closePosErr = true   // 市价兜底也失败
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	openT := time.Now().Add(-10 * time.Minute)
	pos := &Position{
		Symbol: sym, Side: "sell", EntryPrice: 0.63, Size: 100,
		StopLoss: 0.65, TakeProfit: 0.55, AlgoID: "old-algo-1",
		EntryTime: openT, Filled: true, FilledAt: openT,
	}
	e.positions[sym] = pos

	if err := e.ClosePositionLimit(sym, "测试-平仓失败"); err == nil {
		t.Fatal("两层平仓都失败时应返回错误")
	}
	if pos.AlgoID != "" {
		t.Fatalf("平仓失败分支必须清残留 AlgoID(看门狗失明根因), got %q", pos.AlgoID)
	}
	if pos.Closing {
		t.Fatal("失败后必须复位 Closing")
	}
	// 看门狗必须立刻看得见它(AlgoID 已清 + NeedsStopGuard 加急)
	suspects := e.nakedSuspects(time.Now(), 60*time.Second)
	hit := false
	for _, s := range suspects {
		if s.Symbol == sym {
			hit = true
			if !s.Urgent {
				t.Fatal("NeedsStopGuard 仓必须按加急(5s)口径进入看门狗视野")
			}
		}
	}
	if !hit {
		t.Fatalf("零保护的仓必须回到看门狗视野(nakedSuspects), suspects=%v", suspects)
	}
}

// === ⑤ 占位TP存0 + 重建走双腿 ===

// Test占位TP存0_重建走双腿 [⑤] 占位腿(placeholderTP)=不挂止盈:
//   - 挂单层双腿 OCO(TP腿=极远占位价), 但 placedTP 必须存 0(占位价绝不冒充真实止盈);
//   - pos_stops/pos.TakeProfit 存 0; 重建读回 tp=0 后仍走 placeholderTP 双腿, 全链一套语义。
func Test占位TP存0_重建走双腿(t *testing.T) {
	const sym = "P01TP0-USDT-SWAP"
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{
		{"instId": sym, "pos": "-100", "availPos": "100", "avgPx": "0.63"},
	}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	openT := time.Now().Add(-5 * time.Minute)
	pos := &Position{
		Symbol: sym, Side: "sell", EntryPrice: 0.63, Size: 100,
		StopLoss: 0.65, TakeProfit: 0, EntryTime: openT, Filled: true, FilledAt: openT,
	}
	e.positions[sym] = pos

	// 首挂: tp=0 → 占位腿
	id, reused, placedTP := e.placeOCOWithPrice(sym, "sell", 100, 0.65, 0)
	if id == "" || reused {
		t.Fatalf("tp=0 应挂出双腿OCO(占位腿), got id=%q reused=%v", id, reused)
	}
	if placedTP != 0 {
		t.Fatalf("占位腿必须存0(占位=无止盈), 绝不把占位价当真实TP回写, got %v", placedTP)
	}
	bodies := m.placedBodies()
	assertNoTriggerOnlyOrder(t, bodies)
	if tpPx := pxOf(t, bodies[0]["tpTriggerPx"]); math.Abs(tpPx-0.0063) > 1e-6 {
		t.Fatalf("占位腿应是空单1%%价(0.0063), got %v", tpPx)
	}

	// [P0-2] SavePosStops 存 0: 占位时落盘 tp=0
	e.SavePosStops(sym, 0.65, placedTP)
	s, tp, ok := e.LoadPosStopsAt(sym, time.Now())
	if !ok || math.Abs(s-0.65) > 1e-9 {
		t.Fatalf("pos_stops 应存 SL=0.65, got (%v,%v,%v)", s, tp, ok)
	}
	if tp != 0 {
		t.Fatalf("占位TP必须存0(pos_stops), got %v", tp)
	}

	// 重建: 读回 tp=0 → 再挂仍走 placeholderTP 双腿(不是单腿trigger, 也不是空TP)
	m2 := &mockOKX{cancelOK: true}
	m2.posRows = []map[string]interface{}{
		{"instId": sym, "pos": "-100", "availPos": "100", "avgPx": "0.63"},
	}
	cli2 := startMockOKX(t, m2)
	e2 := NewExecutor(cli2, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e2.positions[sym] = pos

	id2, reused2, placedTP2 := e2.placeOCOWithPrice(sym, "sell", 100, s, tp) // tp=0 读回值
	if id2 == "" || reused2 {
		t.Fatalf("重建读回 tp=0 也必须挂双腿OCO, got id=%q reused=%v", id2, reused2)
	}
	if placedTP2 != 0 {
		t.Fatalf("重建占位腿同样必须存0, got %v", placedTP2)
	}
	bodies2 := m2.placedBodies()
	assertNoTriggerOnlyOrder(t, bodies2)
	if tpPx := pxOf(t, bodies2[0]["tpTriggerPx"]); math.Abs(tpPx-0.0063) > 1e-6 {
		t.Fatalf("重建占位腿应是空单1%%价(0.0063), got %v", tpPx)
	}
}
