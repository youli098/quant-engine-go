package engine

import (
	"math"
	"reflect"
	"testing"

	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
)

// [2026-10-11 假证修复] 旧 TestSortEquivalence 拿测试内复刻副本(sortSliceStableForTest)当
//   被测对象, 生产 scanCycle 排序改了测试照样绿 = 假证。现全部断言直接打真实生产函数
//   sortSigResults(engine_scan.go), 候选也用生产类型 sigResult(不再复刻 sigCandidate 副本)。

// 旧冒泡排序实现（从修复前 engine.go:870-892 原样提取），用作非LR单策略组的对照基准。
func bubbleSortOld(cands []sigResult) {
	for i := 0; i < len(cands); i++ {
		for j := i + 1; j < len(cands); j++ {
			absI := cands[i].sig.Deviation
			if absI < 0 {
				absI = -absI
			}
			if cands[i].sig.AtrPct > 0 {
				absI /= cands[i].sig.AtrPct
			}
			absJ := cands[j].sig.Deviation
			if absJ < 0 {
				absJ = -absJ
			}
			if cands[j].sig.AtrPct > 0 {
				absJ /= cands[j].sig.AtrPct
			}
			if absJ > absI {
				cands[i], cands[j] = cands[j], cands[i]
			}
		}
	}
}

func mkCand(sym string, dev, atr float64) sigResult {
	return sigResult{sig: &signal.Signal{Symbol: sym, Deviation: dev, AtrPct: atr}, symbol: sym}
}

func candSyms(cands []sigResult) []string {
	syms := make([]string, len(cands))
	for i := range cands {
		syms[i] = cands[i].symbol
	}
	return syms
}

// TestSortEquivalence 非LR单策略组: 真实生产 sortSigResults 与旧冒泡排序结果完全一致
//   (排序键=标准化异常度降序, 同键稳定)。LR/混排语义见 TestSortSigResults_*。
func TestSortEquivalence(t *testing.T) {
	cases := [][]sigResult{
		{mkCand("A", 2.0, 1.0), mkCand("B", 5.0, 0), mkCand("C", -3.0, 2.0)},
		{mkCand("X", 1.0, 0.5), mkCand("Y", 1.0, 0.5), mkCand("Z", 1.0, 0.5)}, // 全相等→稳定
		{mkCand("P", -10.0, 5.0), mkCand("Q", 10.0, 5.0), mkCand("R", 0, 0)},
		{mkCand("H", 0.5, 0.1), mkCand("I", 0.5, 0.1)}, // 同分
	}
	for ci, c := range cases {
		old := make([]sigResult, len(c))
		copy(old, c)
		bubbleSortOld(old)
		got := make([]sigResult, len(c))
		copy(got, c)
		sortSigResults(got) // 真实生产函数(禁止复刻副本)
		if !reflect.DeepEqual(candSyms(old), candSyms(got)) {
			t.Errorf("case %d: 排序结果不一致\n旧=%v\n新=%v", ci, candSyms(old), candSyms(got))
		}
	}
}

// TestSortSigResults_LRSeq LR 组按币序 Seq 升序(champion 配置), 不按异常度。
func TestSortSigResults_LRSeq(t *testing.T) {
	mkLR := func(sym string, seq int, dev float64) sigResult {
		r := mkCand(sym, dev, 1.0)
		r.sig.Strategy = signal.LRStrategyName
		r.sig.Seq = seq
		return r
	}
	cands := []sigResult{mkLR("S3", 3, 9.0), mkLR("S1", 1, 0.1), mkLR("S2", 2, 5.0)}
	sortSigResults(cands)
	if want := []string{"S1", "S2", "S3"}; !reflect.DeepEqual(candSyms(cands), want) {
		t.Errorf("LR 应按 Seq 升序: got=%v want=%v", candSyms(cands), want)
	}
}

// TestSortSigResults_StrategyFirst 混合策略先按 strategy 字典序分组(与 goroutine 完成序无关),
//   组内再按各自排序键 —— 同一候选集合任意输入顺序排出同一结果。
func TestSortSigResults_StrategyFirst(t *testing.T) {
	mk := func(sym, strategy string, dev float64) sigResult {
		r := mkCand(sym, dev, 1.0)
		r.sig.Strategy = strategy
		return r
	}
	a1 := mk("ALow", "aaa", 0.1)
	a2 := mk("AHigh", "aaa", 50.0)
	b1 := mk("BHigh", "bbb", 99.0)
	for _, order := range [][]sigResult{
		{b1, a2, a1},
		{a1, b1, a2},
		{a2, a1, b1},
	} {
		cands := make([]sigResult, len(order))
		copy(cands, order)
		sortSigResults(cands)
		if want := []string{"AHigh", "ALow", "BHigh"}; !reflect.DeepEqual(candSyms(cands), want) {
			t.Errorf("混排应 strategy 分组+组内异常度降序: 入序=%v got=%v want=%v",
				candSyms(order), candSyms(cands), want)
		}
	}
}

// TestNormDeviation 验证标准化异常度计算正确（含 ATR=0 回退、绝对值）。
func TestNormDeviation(t *testing.T) {
	if got := normDeviation(&signal.Signal{Deviation: -4.0, AtrPct: 2.0}); math.Abs(got-2.0) > 1e-9 {
		t.Errorf("normDeviation(-4/2)=%v, want 2.0", got)
	}
	if got := normDeviation(&signal.Signal{Deviation: 3.0, AtrPct: 0}); math.Abs(got-3.0) > 1e-9 {
		t.Errorf("normDeviation(3/0)=%v, want 3.0 (atr=0回退绝对值)", got)
	}
	if got := normDeviation(nil); got != 0 {
		t.Errorf("normDeviation(nil)=%v, want 0", got)
	}
}

// TestCalcDynamicLeverage_ATR 验证波动率因子：ATR越高杠杆越低; ATR缺失(≤0)≠低波动。
func TestCalcDynamicLeverage_ATR(t *testing.T) {
	t.Setenv("LEVER_FIX", "0") // [2026-12-06] 本用例验证旧动态公式, 必须显式关闭固定档
	e := &Engine{}
	baseSig := func(atr float64) *signal.Signal {
		return &signal.Signal{Score: 0.7, AtrPct: atr}
	}
	bal := 50.0
	levLowVol := e.calcDynamicLeverage(baseSig(0.5), bal, 0)  // 低波动
	levHighVol := e.calcDynamicLeverage(baseSig(5.0), bal, 0) // 高波动
	if levHighVol >= levLowVol {
		t.Errorf("波动率因子失效: 低波动杠杆=%d 应> 高波动杠杆=%d", levLowVol, levHighVol)
	}
	// [P1 修复 2026-10-11] ATR 缺失(=0)是"波动未知"≠低波动: 必须走 ATR_LEVER_FLOOR
	//   保守档(默认0.4), 杠杆应严格低于已知低波动(volFactor=1.0)。旧实现放行 1.0=满杠杆。
	levNoAtr := e.calcDynamicLeverage(baseSig(0), bal, 0)
	if levNoAtr <= 0 {
		t.Fatalf("ATR=0 时杠杆=%d, 应>0", levNoAtr)
	}
	if levNoAtr >= levLowVol {
		t.Errorf("ATR缺失应按保守档降杠杆: 缺失=%d 应 < 低波动=%d", levNoAtr, levLowVol)
	}
	// 高波动应被 floor 夹住（ATR=5% → volFactor=1.0-4*0.25=0.0→夹到0.4）
	// base 15 * bal(0.8~1.0) * sig(1.2) * pos(1.0) * 0.4 ≈ 5.76~7.2
	if levHighVol > 8 {
		t.Errorf("高波动杠杆=%d 超出 floor 预期上限", levHighVol)
	}
}

// TestCalcDynamicLeverage_MissingATRUsesFloor 缺失 ATR 真的接在 ATR_LEVER_FLOOR 旋钮上:
//   floor 调低→杠杆降, 调高(≤1)→杠杆升; floor>1 的非法配置不得变成杠杆放大器。
func TestCalcDynamicLeverage_MissingATRUsesFloor(t *testing.T) {
	t.Setenv("LEVER_FIX", "0") // [2026-12-06] 验证旧动态公式
	e := &Engine{}
	sig := &signal.Signal{Score: 0.7, AtrPct: 0}
	bal := 50.0
	t.Setenv("ATR_LEVER_FLOOR", "0.2")
	lev02 := e.calcDynamicLeverage(sig, bal, 0)
	t.Setenv("ATR_LEVER_FLOOR", "0.8")
	lev08 := e.calcDynamicLeverage(sig, bal, 0)
	if lev02 >= lev08 {
		t.Errorf("缺失ATR应随地板线下调而降杠杆: floor0.2=%d 应 < floor0.8=%d", lev02, lev08)
	}
	// floor>1 非法配置: 按 1.0 处理(不得放大杠杆)
	t.Setenv("ATR_LEVER_FLOOR", "3")
	levBad := e.calcDynamicLeverage(sig, bal, 0)
	t.Setenv("ATR_LEVER_FLOOR", "1.0")
	levOne := e.calcDynamicLeverage(sig, bal, 0)
	if levBad != levOne {
		t.Errorf("ATR_LEVER_FLOOR>1 应按 1.0 处理: floor3=%d, floor1=%d", levBad, levOne)
	}
}

const gateSym = "T-USDT-SWAP"

// mkGateEngine 构造带合约缓存的测试 Engine(ctVal/lotSz/minSz 决定单笔风险闸输入)。
func mkGateEngine(ctVal, lotSz, minSz float64) *Engine {
	return &Engine{
		logs:     make([]string, 0),
		maxLogs:  500,
		executor: &trade.Executor{},
		_instrumentsCache: []okx.Instrument{{
			InstID: gateSym, CtVal: ctVal, LotSz: lotSz, MinSz: minSz, Lever: 10,
		}},
	}
}

// TestPerTradeRiskGate_MissingDataRejects [P1 修复 2026-10-11] ctVal<=0 或 SLPct<=0(数据缺失)
//   必须拒开(allow=false) —— 旧 `if ctVal > 0 && SLPct > 0` 把整段 MAX_RISK_PCT 上限+
//   riskCutSize 缩仓静默跳过 = 无单笔风险上限裸开仓(fail-safe 反向)。数据不全不开仓。
func TestPerTradeRiskGate_MissingDataRejects(t *testing.T) {
	t.Setenv("MAX_RISK_PCT", "0.05")
	t.Setenv("RISK_SLIP_K", "1.5")
	e := mkGateEngine(1, 1, 1)
	// ctVal 缺失: 合约不在缓存
	if _, ok := e.perTradeRiskGate("MISSING-USDT-SWAP", 6, 1, 10, 100, 5, 100, 5); ok {
		t.Error("ctVal 缺失(合约不在缓存)必须拒开, 不得裸开")
	}
	// SLPct 缺失(=0)
	if _, ok := e.perTradeRiskGate(gateSym, 0, 1, 10, 100, 5, 100, 5); ok {
		t.Error("SLPct=0 必须拒开, 不得裸开")
	}
	// SLPct 负值同样视为缺失
	if _, ok := e.perTradeRiskGate(gateSym, -2, 1, 10, 100, 5, 100, 5); ok {
		t.Error("SLPct<0 必须拒开, 不得裸开")
	}
}

// TestPerTradeRiskGate_CutsAndPass 超阈值缩仓到最坏亏损≤MAX_RISK_PCT×权益; 未超阈值原样放行。
func TestPerTradeRiskGate_CutsAndPass(t *testing.T) {
	t.Setenv("MAX_RISK_PCT", "0.05")
	t.Setenv("RISK_SLIP_K", "1.5")
	e := mkGateEngine(1, 1, 1)
	// 超阈值: 最坏 = 100×1×6%×1.5 = $9 > 阈值 $100×5% = $5 → 必须缩仓到阈值内
	size, ok := e.perTradeRiskGate(gateSym, 6, 1, 10, 100, 5, 100, 5)
	if !ok {
		t.Fatal("数据齐全且缩仓可行时应放行")
	}
	if size >= 100 {
		t.Fatalf("最坏风险超阈值应缩仓: got %v", size)
	}
	if worst := size * 1 * 6 / 100 * 1.5; worst > 5+1e-9 {
		t.Errorf("缩仓后最坏$%.4f 仍超阈值$5", worst)
	}
	// 未超阈值: 原样放行(闸只砍不加)
	size2, ok2 := e.perTradeRiskGate(gateSym, 6, 1, 10, 10, 5, 100, 5)
	if !ok2 || size2 != 10 {
		t.Errorf("未超阈值应原样放行: ok=%v size=%v", ok2, size2)
	}
}

// TestPerTradeRiskGate_RejectsWhenCutTooSmall 风险缩仓后 < minSz 或名义 < minNotional → 拒开
//   (禁止抬到 minSz 硬开, 也不硬开碎片仓)。
func TestPerTradeRiskGate_RejectsWhenCutTooSmall(t *testing.T) {
	t.Setenv("MAX_RISK_PCT", "0.05")
	t.Setenv("RISK_SLIP_K", "1.5")
	// 缩仓后 55 张 < minSz 60 → 拒开
	e := mkGateEngine(1, 1, 60)
	if _, ok := e.perTradeRiskGate(gateSym, 6, 1, 10, 100, 5, 100, 5); ok {
		t.Error("风险缩仓后低于 minSz 必须拒开")
	}
	// 缩仓后名义 $55 < minNotional $1000 → 拒开(碎片化保护)
	e2 := mkGateEngine(1, 1, 1)
	if _, ok := e2.perTradeRiskGate(gateSym, 6, 1, 10, 100, 5, 100, 1000); ok {
		t.Error("风险缩仓后名义低于 minNotional 必须拒开")
	}
}

// TestCalcDynamicLeverage_FixedMode [2026-12-06 用户拍板] 杠杆固定档：
//   LEVER_FIX>0(默认 4) → 与余额/持仓数/波动率全部解耦，恒返回该档
//   (仍受合约上限 maxLeverOf 与 15 硬顶夹取)；LEVER_FIX=0 → 回滚旧动态公式
//   (逐位不变，由 TestCalcDynamicLeverage_ATR / _MissingATRUsesFloor 守护)。
//   注意：止损放不下的降档不在本层 —— 由 trade.openLeverageCap(SL%/mmr) 在执行层封顶，
//   删掉那层才是事故(4x 强平距 23% 装不下 SL=25%)。
func TestCalcDynamicLeverage_FixedMode(t *testing.T) {
	e := &Engine{}
	// 1) 默认档(环境变量为空 → 默认 4)：任何 ATR/余额/持仓数组合都必须是 4
	t.Setenv("LEVER_FIX", "")
	for _, atr := range []float64{0, 0.3, 1.0, 3.0, 8.0} {
		for _, bal := range []float64{1, 20, 200, 5000} {
			for _, op := range []int{0, 3, 4, 9} {
				if got := e.calcDynamicLeverage(&signal.Signal{Score: 0.3, AtrPct: atr}, bal, op); got != 4 {
					t.Fatalf("固定档失效: atr=%v bal=%v pos=%v got=%d want=4", atr, bal, op, got)
				}
			}
		}
	}
	// 2) 显式档位
	t.Setenv("LEVER_FIX", "7")
	if got := e.calcDynamicLeverage(&signal.Signal{Score: 0.3, AtrPct: 1}, 200, 2); got != 7 {
		t.Errorf("LEVER_FIX=7 应返回 7, got=%d", got)
	}
	// 3) 非法高值 → 硬顶 15(不得变成杠杆放大器)
	t.Setenv("LEVER_FIX", "20")
	if got := e.calcDynamicLeverage(&signal.Signal{Score: 0.3, AtrPct: 1}, 200, 0); got != 15 {
		t.Errorf("LEVER_FIX=20 应夹到 15, got=%d", got)
	}
	// 4) 合约自身上限夹取(只有 3x 的标的不能给 4x，否则 SetLeverage 报 59102)
	le := &Engine{_instrumentsCache: []okx.Instrument{
		{InstID: "STK-USDT-SWAP", Lever: 3, CtVal: 1, LotSz: 1},
	}}
	t.Setenv("LEVER_FIX", "4")
	if got := le.calcDynamicLeverage(&signal.Signal{Symbol: "STK-USDT-SWAP", Score: 0.3, AtrPct: 1}, 200, 0); got != 3 {
		t.Errorf("合约上限 3x 应夹到 3, got=%d", got)
	}
	// 5) nil 信号不得 panic(Conviction=0 语义)
	if got := e.calcDynamicLeverage(nil, 200, 0); got != 4 {
		t.Errorf("nil 信号应返回固定档 4, got=%d", got)
	}
}
