package trade

import (
	"math"
	"strconv"
	"testing"
	"time"
)

// protect_coverage_test.go — [2026-10-12 W-USDT-SWAP 裸奔事故] 保护单覆盖校验+缺口补挂
// 的行为级测试。事故: 部分成交 1944/3834 张, 剩余 1890 张后来成交裸奔无止损,
// -34.5% 靠 360min 超时兜底才平。用 mockOKX(protect_claim_test.go)全程无真实网络。

// covTestPos W 事故同构空单本地记录: Size 停在过时的 1944 张(补成交盲区),
// 交易所实际 3834 张 —— 覆盖校验必须以交易所张数为准。
func covTestPos() *Position {
	now := time.Now()
	return &Position{
		Symbol:     "COVTEST-USDT-SWAP",
		Side:       "sell",
		EntryPrice: 0.63,
		Size:       1944,
		StopLoss:   0.65,
		TakeProfit: 0.55,
		EntryTime:  now,
		FilledAt:   now,
		Filled:     true,
	}
}

// covPosRow 交易所持仓行: 空单 3834 张(pos 带负号)。
func covPosRow() map[string]interface{} {
	return map[string]interface{}{
		"instId": "COVTEST-USDT-SWAP", "pos": "-3834", "availPos": "3834",
		"avgPx": "0.63", "liqPx": "0.75", "markPx": "0.63", "mgnRatio": "0.5",
	}
}

// covAlgoRow 保护单行: 平空方向 buy, SL 触发价 0.65(距入场 0.63 约 3.2%, 在合理带内)。
func covAlgoRow(id, sz string) map[string]interface{} {
	return map[string]interface{}{
		"algoId": id, "instId": "COVTEST-USDT-SWAP", "side": "buy",
		"sz": sz, "slTriggerPx": "0.65", "reduceOnly": "true",
	}
}

// TestProtectCoverageGap_缺口计算 [①②③] 纯函数: 仓3834/OCO1944→补1890;
// 完全覆盖→0; 零保护→3834; 零头对齐噪声不补; 超覆盖不为负; 空单负张数取绝对值。
func TestProtectCoverageGap_缺口计算(t *testing.T) {
	cases := []struct {
		name             string
		pos, prot, lot   float64
		want             float64
		wantReplenishNow bool
	}{
		{"事故①: 3834/1944→1890", 3834, 1944, 1, 1890, true},
		{"②: 完全覆盖→0", 3834, 3834, 1, 0, false},
		{"③: 零保护→全量3834", 3834, 0, 1, 3834, true},
		{"空单负张数取绝对值", -3834, 1944, 1, 1890, true},
		{"超覆盖不为负", 3834, 4000, 1, 0, false},
		{"零头(不足一手)不补", 3834, 3833.5, 1, 0, false},
		{"缺口恰一手: >lotSz阈值不补", 3834, 3833, 1, 1, false},
		{"lotSz=0.5 照样算", 3834, 1944, 0.5, 1890, true},
		{"无仓→0", 0, 0, 1, 0, false},
	}
	for _, c := range cases {
		got := ProtectCoverageGap(c.pos, c.prot, c.lot)
		if math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("%s: ProtectCoverageGap(%g,%g,%g)=%g, want %g", c.name, c.pos, c.prot, c.lot, got, c.want)
		}
		if r := NeedProtectReplenish(got, c.lot); r != c.wantReplenishNow {
			t.Fatalf("%s: NeedProtectReplenish(%g,%g)=%v, want %v", c.name, got, c.lot, r, c.wantReplenishNow)
		}
	}
}

// TestProtectCoverageSz_保护张数统计 纯函数: 只计"平本仓方向+sz>0+SL价带合理+非显式
// 非reduceOnly"的行; 方向反/缺sz/触发价离谱的孤儿单不计(当它有保护=本仓裸奔)。
func TestProtectCoverageSz_保护张数统计(t *testing.T) {
	rows := []map[string]interface{}{
		covAlgoRow("ok-1", "1944"),
		covAlgoRow("ok-2", "1890"),
		{"algoId": "wrong-side", "side": "sell", "sz": "9999", "slTriggerPx": "0.65", "reduceOnly": "true"}, // 反向
		{"algoId": "no-sz", "side": "buy", "slTriggerPx": "0.65", "reduceOnly": "true"},                     // 缺sz
		{"algoId": "orphan-px", "side": "buy", "sz": "500", "slTriggerPx": "0.01", "reduceOnly": "true"},    // 触发价距入场>30% = 孤儿
		{"algoId": "not-reduce", "side": "buy", "sz": "700", "slTriggerPx": "0.65", "reduceOnly": "false"},  // 显式非reduceOnly
		{"algoId": "trigger-px", "side": "buy", "sz": "300", "triggerPx": "0.65", "reduceOnly": "true"},     // trigger单字段口径
	}
	got := ProtectCoverageSz(rows, "sell", 0.63)
	want := 1944.0 + 1890.0 + 300.0
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("ProtectCoverageSz=%g, want %g(只计同向+sz>0+价带合理+reduceOnly)", got, want)
	}
	if got := ProtectCoverageSz(nil, "sell", 0.63); got != 0 {
		t.Fatalf("空列表应为0, got %g", got)
	}
	// 多单保护单方向是 sell
	if got := ProtectCoverageSz([]map[string]interface{}{
		{"algoId": "a", "side": "sell", "sz": "100", "slTriggerPx": "0.61", "reduceOnly": "true"},
	}, "buy", 0.63); math.Abs(got-100) > 1e-9 {
		t.Fatalf("多单保护方向应计 sell 行, got %g", got)
	}
}

// TestHasSameSidePriceOrder_同价同向同量去重 纯函数: 张数必须参与比较 ——
// 补挂单与原 OCO 同价同向是设计使然, 只看"同价同向"会把补挂永远挡死。
func TestHasSameSidePriceOrder_同价同向同量去重(t *testing.T) {
	rows := []map[string]interface{}{
		covAlgoRow("ok-1", "1944"),
		covAlgoRow("gap-1", "1890"),
	}
	if !HasSameSidePriceOrder(rows, "sell", 0.65, 1890, 1e-6, 1) {
		t.Fatal("同向+同价+张数≈缺口 → 应判已挂, 不重挂")
	}
	if HasSameSidePriceOrder(rows, "sell", 0.65, 500, 1e-6, 1) {
		t.Fatal("张数≠缺口(500 vs 1890) → 不算重复, 该补挂")
	}
	if HasSameSidePriceOrder(rows, "sell", 0.70, 1890, 1e-6, 1) {
		t.Fatal("触发价不同 → 不算重复")
	}
	if HasSameSidePriceOrder(rows, "buy", 0.65, 1890, 1e-6, 1) {
		t.Fatal("方向不同 → 不算重复")
	}
}

// TestCheckProtectCoverage_部分覆盖合并全仓 [① 合并式 2026-10-15] 仓3834(交易所)/OCO1944
// → 挂一副全仓3834张 + 撤旧副(用户10-11定规: 一个仓位永远一副全仓; 旧补挂式作废):
// 同款几何(SL=0.65/TP=0.55, 本地恢复几何), 平空方向 buy, reduceOnly。
func TestCheckProtectCoverage_部分覆盖合并全仓(t *testing.T) {
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{covPosRow()}
	m.algoRows = []map[string]interface{}{covAlgoRow("ok-1", "1944")}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.positions["COVTEST-USDT-SWAP"] = covTestPos()

	e.CheckProtectCoverageNow(nil)

	placeN, cancelN := 0, 0
	cancelN, placeN = m.counts()
	if placeN != 1 {
		t.Fatalf("应挂一副全仓OCO1次, placeN=%d", placeN)
	}
	if cancelN != 1 {
		t.Fatalf("挂新后应撤旧副1张(algoId=ok-1), cancelN=%d", cancelN)
	}
	bodies := m.placedBodies()
	p := bodies[0]
	sz, _ := strconv.ParseFloat(p["sz"], 64)
	if math.Abs(sz-3834) > 1e-9 {
		t.Fatalf("合并式必须挂全仓3834张(非缺口1890), got %q", p["sz"])
	}
	if p["side"] != "buy" {
		t.Fatalf("空单保护单方向应为buy, got %q", p["side"])
	}
	sl, _ := strconv.ParseFloat(p["slTriggerPx"], 64)
	tp := 0.0
	if v := p["tpTriggerPx"]; v != "" {
		tp, _ = strconv.ParseFloat(v, 64)
	}
	if math.Abs(sl-0.65) > 1e-9 || math.Abs(tp-0.55) > 1e-9 {
		t.Fatalf("补挂必须同一SL/TP触发价(0.65/0.55), got SL=%q TP=%q", p["slTriggerPx"], p["tpTriggerPx"])
	}
	if p["reduceOnly"] != "true" {
		t.Fatalf("补挂单必须reduceOnly, got %q", p["reduceOnly"])
	}
}

// TestCheckProtectCoverage_完全覆盖零动作 [②] 1944+1890=3834 全覆盖 → 零补挂。
func TestCheckProtectCoverage_两张凑齐仍合并为一副(t *testing.T) {
	// [合并式 2026-10-15] 1944+1890=3834 张数虽满, 但是两张 —— 与 ACT 实案
	// (17400+340 vs 17738) 同构。合并式收敛为一副全仓: 挂3834 + 撤两张。
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{covPosRow()}
	m.algoRows = []map[string]interface{}{covAlgoRow("ok-1", "1944"), covAlgoRow("ok-2", "1890")}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.positions["COVTEST-USDT-SWAP"] = covTestPos()

	e.CheckProtectCoverageNow(nil)

	cancelN, placeN := m.counts()
	if placeN != 1 || cancelN != 2 {
		t.Fatalf("两张凑齐应合并(挂全仓1次+撤旧2副), placeN=%d cancelN=%d", placeN, cancelN)
	}
	bodies := m.placedBodies()
	sz, _ := strconv.ParseFloat(bodies[0]["sz"], 64)
	if math.Abs(sz-3834) > 1e-9 {
		t.Fatalf("合并应挂全仓3834张, got %q", bodies[0]["sz"])
	}
}

// TestCheckProtectCoverage_零保护全量补挂 [③] 交易所无任何保护单 → 全量3834张补挂。
func TestCheckProtectCoverage_零保护全量补挂(t *testing.T) {
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{covPosRow()}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.positions["COVTEST-USDT-SWAP"] = covTestPos()

	e.CheckProtectCoverageNow(nil)

	if _, placeN := m.counts(); placeN != 1 {
		t.Fatalf("零保护应全量补挂1次, placeN=%d", placeN)
	}
	bodies := m.placedBodies()
	sz, _ := strconv.ParseFloat(bodies[0]["sz"], 64)
	if math.Abs(sz-3834) > 1e-9 {
		t.Fatalf("零保护应全量补挂3834张, got %q", bodies[0]["sz"])
	}
}

// TestCheckProtectCoverage_幂等重复调用不重挂 [④] 补挂后单子已落交易所,
// 重复调用覆盖校验 → 覆盖完整, 不再补挂(挂单次数不增)。
func TestCheckProtectCoverage_幂等重复调用不重挂(t *testing.T) {
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{covPosRow()}
	m.algoRows = []map[string]interface{}{covAlgoRow("ok-1", "1944")}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.positions["COVTEST-USDT-SWAP"] = covTestPos()

	e.CheckProtectCoverageNow(nil)
	e.CheckProtectCoverageNow(nil) // 第二次: mock 已学习全仓副 → 一副全仓态, 不重挂
	e.CheckProtectCoverageNow(nil)

	if _, placeN := m.counts(); placeN != 1 {
		t.Fatalf("重复调用不得重复补挂, placeN=%d", placeN)
	}
}

// TestCheckProtectCoverage_挂前重查已收敛不重挂 [④ 合并式] TOCTOU: 覆盖校验的快照
// 还没看到并发链刚收敛成的全仓副(3834@0.65), 挂单前重查发现 → 幂等跳过, 不双挂。
func TestCheckProtectCoverage_挂前重查已收敛不重挂(t *testing.T) {
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{covPosRow()}
	m.algoRowsOnce = []map[string]interface{}{covAlgoRow("ok-1", "1944")} // 快照: 只看到旧单
	m.algoRows = []map[string]interface{}{covAlgoRow("ok-1", "3834")}     // 重查: 并发链已挂全仓副
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.positions["COVTEST-USDT-SWAP"] = covTestPos()

	e.CheckProtectCoverageNow(nil)

	cancelN, placeN := m.counts()
	if placeN != 0 {
		t.Fatalf("并发链已收敛为一副全仓, 不得重挂, placeN=%d", placeN)
	}
	if cancelN != 0 {
		t.Fatalf("全仓副已在, 无多余副可撤, cancelN=%d", cancelN)
	}
}

// TestCheckProtectCoverage_补挂失败退避重试 [⑤] 补挂失败后: 记录指数退避(5s起翻倍, ≤30s),
// 退避期内不重试; 到点后下一轮同步周期重试成功 → 清退避。
func TestCheckProtectCoverage_补挂失败退避重试(t *testing.T) {
	m := &mockOKX{cancelOK: true, placeErr: true}
	m.posRows = []map[string]interface{}{covPosRow()}
	m.algoRows = []map[string]interface{}{covAlgoRow("ok-1", "1944")}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.positions["COVTEST-USDT-SWAP"] = covTestPos()
	const sym = "COVTEST-USDT-SWAP"

	e.CheckProtectCoverageNow(nil) // 第1次: 补挂失败
	if _, placeN := m.counts(); placeN != 1 {
		t.Fatalf("应尝试补挂1次, placeN=%d", placeN)
	}
	until := e.protectRetryUntil(sym)
	if until.Before(time.Now()) {
		t.Fatal("补挂失败后必须记录退避重试时刻(指数退避≤30s)")
	}
	if d := e.protectRetryDur[sym]; d != protectRetryMin || d > protectRetryMax {
		t.Fatalf("首次退避应为%v(≤30s), got %v", protectRetryMin, d)
	}

	e.CheckProtectCoverageNow(nil) // 立即再跑: 退避期内不重试
	if _, placeN := m.counts(); placeN != 1 {
		t.Fatalf("退避期内不得重试, placeN=%d", placeN)
	}

	// 到点后重试仍失败 → 退避翻倍(5s→10s)
	e.protectCovMu.Lock()
	e.protectRetryAt[sym] = time.Now().Add(-time.Second)
	e.protectCovMu.Unlock()
	e.CheckProtectCoverageNow(nil)
	if _, placeN := m.counts(); placeN != 2 {
		t.Fatalf("到点后应重试, placeN=%d", placeN)
	}
	if d := e.protectRetryDur[sym]; d != 2*protectRetryMin {
		t.Fatalf("退避应翻倍为%v, got %v", 2*protectRetryMin, d)
	}

	// 退避封顶 ≤30s
	for i := 0; i < 6; i++ {
		e.bumpProtectRetry(sym)
	}
	if d := e.protectRetryDur[sym]; d > protectRetryMax {
		t.Fatalf("退避必须封顶%v, got %v", protectRetryMax, d)
	}

	// 恢复后重试成功 → 补挂落地 + 清退避
	m.mu.Lock()
	m.placeErr = false
	m.mu.Unlock()
	e.clearProtectRetry(sym)
	e.CheckProtectCoverageNow(nil)
	if _, placeN := m.counts(); placeN != 3 {
		t.Fatalf("重试成功应补挂第3次, placeN=%d", placeN)
	}
	bodies := m.placedBodies()
	sz, _ := strconv.ParseFloat(bodies[len(bodies)-1]["sz"], 64)
	if math.Abs(sz-3834) > 1e-9 {
		t.Fatalf("重试成功应挂全仓3834张(合并式), got %q", bodies[len(bodies)-1]["sz"])
	}
	if !e.protectRetryUntil(sym).IsZero() {
		t.Fatal("补挂成功后应清退避状态")
	}
}

// TestRetryCancelAndGuard_成交即补保护 撤单失败路径升级: 后台重试撤单(≤5次/退避),
// 且一旦发现被撤方成交张数变化(剩余单盲区补成交)立即触发覆盖校验补保护。
// W 事故场景: 1944/3834 成交, 剩余 1890 张随后成交 → 合并式挂全仓 3834 张, 不再只告警了事。
func TestRetryCancelAndGuard_成交即补保护(t *testing.T) {
	m := &mockOKX{cancelOK: false} // 撤单一直失败
	m.posRows = []map[string]interface{}{covPosRow()}
	m.algoRows = []map[string]interface{}{covAlgoRow("ok-1", "1944")}
	m.orderStates = []map[string]string{
		{"state": "partially_filled", "accFillSz": "1944", "avgPx": "0.63"},
		{"state": "filled", "accFillSz": "3834", "avgPx": "0.63"}, // 剩余1890张在盲区成交
	}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.cancelRetryBaseDur = 5 * time.Millisecond // 测试注入小退避, 生产默认2s
	e.positions["COVTEST-USDT-SWAP"] = covTestPos()

	e.retryCancelAndGuard("COVTEST-USDT-SWAP", "ord-1", 1944)

	if _, placeN := m.counts(); placeN != 1 {
		t.Fatalf("被撤方成交张数变化必须立即触发补保护, placeN=%d", placeN)
	}
	bodies := m.placedBodies()
	sz, _ := strconv.ParseFloat(bodies[0]["sz"], 64)
	if math.Abs(sz-3834) > 1e-9 {
		t.Fatalf("盲区补成交 → 合并式应挂全仓3834张, got %q", bodies[0]["sz"])
	}
	if cancelN, _ := m.counts(); cancelN < 1 {
		t.Fatalf("后台撤单重试应发生, cancelN=%d", cancelN)
	}
}

// TestRetryCancelAndGuard_撤单持续失败仍补保护 撤单5次全失败且查不到订单状态:
// 5次后最终触发一次覆盖校验兜底(不再"告警了事,需人工核查")。
func TestRetryCancelAndGuard_撤单持续失败仍补保护(t *testing.T) {
	m := &mockOKX{cancelOK: false}
	m.posRows = []map[string]interface{}{covPosRow()}
	m.algoRows = []map[string]interface{}{covAlgoRow("ok-1", "1944")}
	cli := startMockOKX(t, m) // 无 orderStates: GetOrderState 一直失败(状态未知)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.cancelRetryBaseDur = 2 * time.Millisecond
	e.positions["COVTEST-USDT-SWAP"] = covTestPos()

	e.retryCancelAndGuard("COVTEST-USDT-SWAP", "ord-1", 1944)

	// 合并式: 5次撤单重试 + 最终兜底合并挂成后撤旧副1次(撤失败也计数) = cancelN>=5
	if cancelN, _ := m.counts(); cancelN < 5 {
		t.Fatalf("撤单应后台重试满5次(合并撤旧另计), cancelN=%d", cancelN)
	}
	if _, placeN := m.counts(); placeN != 1 {
		t.Fatalf("5次全失败后必须最终触发覆盖校验兜底合并保护, placeN=%d", placeN)
	}
}
