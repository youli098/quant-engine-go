package engine

import (
	"math"
	"testing"
	"time"

	"quant-engine/okx"
	"quant-engine/trade"
)

// ============================================================================
// 2026-10-28 P1 修复回归: 仓位预算与影子权益同源
//
// 事故链(10-28 06:00:24 DATA-USDT-SWAP, 观察模式):
//
//	[开仓预算] 每仓$480.71 (总权益$961.42)        ← dynamicMargin 按影子权益算
//	[杠杆封顶] 7x→4x 保证金$228.34→$399.59        ← 突破 maxPerPos(228.34)
//	[尺寸计算] margin=$399.59 rawSize=1138 张
//	[风险限额] 通过 最坏风险$35.68 ≤ 阈值$138.44   ← 反推实发只有 403 张
//	→ 无 [名义硬顶] 行(名义 $566 < 上限 $865, 静默)
//
// 两处根因:
//  1. calcPositionSizeFixed 用 e.getTotalEq()(真账户 $148.96) 封顶名额, 而 dynamicMargin
//     按影子 $961.42 算 → 张数被砍到 403, 名义敞口 0.59x(设计 0.90x), 影子收益被低估 26%。
//  2. 杠杆封顶在 maxPerPos 之后执行, 把保证金 ×1.75 → 单仓 41.6% 权益, 4 床需 166%
//     → 总杠杆刹车让 4 床退化成 2 床。
// ============================================================================

// TestCapLeverageKeepNotionalBudget 杠杆封顶后必须重夹单仓预算。
func TestCapLeverageKeepNotionalBudget(t *testing.T) {
	cases := []struct {
		lever, wantLever       int
		margin, cap, maxPerPos float64
		wantMargin             float64
		wantCut                bool
		why                    string
	}{
		{7, 4, 228.34, 4, 228.34, 228.34, true, "事故场景: 封顶后$399.59超预算, 夹回228.34"},
		{7, 4, 100.0, 4, 300.0, 175.0, false, "封顶后$175未超预算, 保持名义不变(旧语义)"},
		{6, 4, 83.0, 4, 500.0, 124.5, false, "6x→4x 保证金×1.5, 预算宽松不动"},
		{4, 4, 100.0, 4, 50.0, 50.0, true, "杠杆已在 cap 但保证金本身超预算, 仍须夹"},
		{3, 3, 120.0, 4, 200.0, 120.0, false, "低于 cap 不动"},
		{7, 7, 228.34, 0, 228.34, 228.34, false, "cap=0 关闭封顶"},
		{7, 4, 228.34, 4, 0, 399.59, false, "maxPerPos=0(未知)时不夹, 保持旧行为"},
	}
	for _, c := range cases {
		gl, gm, cut := capLeverageKeepNotionalBudget(c.lever, c.margin, c.cap, c.maxPerPos)
		if gl != c.wantLever {
			t.Errorf("%s: lever got %d want %d", c.why, gl, c.wantLever)
		}
		if math.Abs(gm-c.wantMargin) > 0.02 {
			t.Errorf("%s: margin got %.2f want %.2f", c.why, gm, c.wantMargin)
		}
		if cut != c.wantCut {
			t.Errorf("%s: budgetCut got %v want %v", c.why, cut, c.wantCut)
		}
	}
}

// TestFourSlotsFitAfterBudgetCut 修复后 4 床必须能开满(总杠杆刹车 ≤ 权益×1.00)。
//
//	保证金/仓 = 权益/4×0.95 = 23.75% 权益 → 4 仓 = 95% 权益 ✓
//	修复前(不夹预算): 7x→4x 后 41.56% 权益/仓 → 4 仓 = 166% → 第 3 仓就 break。
func TestFourSlotsFitAfterBudgetCut(t *testing.T) {
	const eq = 961.42
	maxPerPos := eq / 4 * MarginSafetyPct // 与 scanCycle 同公式
	_, margin, cut := capLeverageKeepNotionalBudget(7, maxPerPos, 4, maxPerPos)
	if !cut {
		t.Fatalf("该场景应被判为「封顶后超预算」, 否则测试前提已变")
	}
	if four := margin * 4; four > eq {
		t.Fatalf("4 床保证金合计 $%.2f > 权益 $%.2f — 第 4 床会被总杠杆刹车砍掉", four, eq)
	}
	// 修复前对照: 不夹预算的保证金 ×4 必须超权益(证明本测试确实能抓到回归)
	_, oldMargin := capLeverageKeepNotional(7, maxPerPos, 4)
	old := oldMargin * 4
	if old <= eq {
		t.Fatalf("对照组失效: 不夹预算时 4 床 $%.2f 竟未超权益 $%.2f", old, eq)
	}
	t.Logf("对照组(修复前): 单仓$%.2f, 4床$%.2f > 权益$%.2f → 只开得下 %d 床",
		oldMargin, old, eq, int(eq/oldMargin))
}

// TestCalcPositionSizeFixed_ObserveModeUsesShadowEquity
//
//	观察模式下 calcPositionSizeFixed 的名额封顶必须用影子权益(与 dynamicMargin 同源),
//	否则张数被真账户权益砍掉, 名义敞口远低于设计值且无任何日志。
func TestCalcPositionSizeFixed_ObserveModeUsesShadowEquity(t *testing.T) {
	mk := func() *Engine {
		e := &Engine{
			logs:     make([]string, 0),
			maxLogs:  500,
			executor: &trade.Executor{},
			_instrumentsCache: []okx.Instrument{
				{InstID: gateSym, CtVal: 1, LotSz: 1, MinSz: 1, Lever: 10},
			},
			// 规格缓存必须标"新鲜": 否则 calcPositionSizeFixed 会去 e.client.IsDemo()
			// 重拉合约表, 而测试的 Engine 没有 client(nil) → panic。
			_instrumentsCacheTs: time.Now().Unix(),
		}
		e.setTotalEq(5000) // "真账户权益" 故意给大, 与影子 100 拉开区分度
		return e
	}

	const price, lever, marginBudget = 1.0, 4, 500.0

	trade.SetObserveOnly(false)
	sizeReal := mk().calcPositionSizeFixed(gateSym, price, lever, 1.0, marginBudget)

	e := mk()
	trade.SetObserveOnly(true)
	defer trade.SetObserveOnly(false)
	shadow := e.executor.ShadowEquityOr(0)
	sizeShadow := e.calcPositionSizeFixed(gateSym, price, lever, 1.0, marginBudget)

	t.Logf("影子权益=$%.2f | 真账户口径 %g 张(名义$%g) | 影子口径 %g 张(名义$%g)",
		shadow, sizeReal, sizeReal*price, sizeShadow, sizeShadow*price)

	if shadow <= 0 || shadow >= 5000 {
		t.Fatalf("测试前提不成立: 影子权益 $%.2f 应显著小于真账户 $5000", shadow)
	}
	if sizeShadow >= sizeReal {
		t.Fatalf("观察模式未生效: 影子口径 %g 张 >= 真账户口径 %g 张 —— getTotalEq 仍在穿透", sizeShadow, sizeReal)
	}
	// 影子口径名义不得超过 影子权益×0.95×lever(名额上限)
	if lim := shadow * MarginSafetyPct * lever; sizeShadow*price > lim+1e-6 {
		t.Errorf("影子口径名义 $%.2f 超过名额上限 $%.2f", sizeShadow*price, lim)
	}
	if sizeShadow <= 0 {
		t.Errorf("影子口径算出 0 张, 修复把仓位彻底关死了")
	}
}