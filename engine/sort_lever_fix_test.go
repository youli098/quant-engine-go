package engine

import (
	"math"
	"reflect"
	"sort"
	"testing"

	"quant-engine/signal"
)

// 旧冒泡排序实现（从修复前 engine.go:870-892 原样提取），用于对照验证。
func bubbleSortOld(cands []sigCandidate) {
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

// sigCandidate 是 scanCycle 内部类型，复制一份避免依赖未导出字段顺序变化。
type sigCandidate struct {
	sig    *signal.Signal
	symbol string
	price  float64
}

func mkCand(sym string, dev, atr float64) sigCandidate {
	return sigCandidate{sig: &signal.Signal{Symbol: sym, Deviation: dev, AtrPct: atr}, symbol: sym}
}

// TestSortEquivalence 验证新 sort.SliceStable 与旧冒泡排序结果完全一致。
func TestSortEquivalence(t *testing.T) {
	cases := [][]sigCandidate{
		{mkCand("A", 2.0, 1.0), mkCand("B", 5.0, 0), mkCand("C", -3.0, 2.0)},
		{mkCand("X", 1.0, 0.5), mkCand("Y", 1.0, 0.5), mkCand("Z", 1.0, 0.5)}, // 全相等→稳定
		{mkCand("P", -10.0, 5.0), mkCand("Q", 10.0, 5.0), mkCand("R", 0, 0)},
		{mkCand("H", 0.5, 0.1), mkCand("I", 0.5, 0.1)}, // 同名分
	}
	for ci, c := range cases {
		old := make([]sigCandidate, len(c))
		copy(old, c)
		bubbleSortOld(old)
		// 复刻新逻辑
		newC := make([]sigCandidate, len(c))
		copy(newC, c)
		sortSliceStableForTest(newC)
		oldSyms := make([]string, len(old))
		newSyms := make([]string, len(newC))
		for i := range old {
			oldSyms[i] = old[i].symbol
			newSyms[i] = newC[i].symbol
		}
		if !reflect.DeepEqual(oldSyms, newSyms) {
			t.Errorf("case %d: 排序结果不一致\n旧=%v\n新=%v", ci, oldSyms, newSyms)
		}
	}
}

// sortSliceStableForTest 复刻 scanCycle 当前的 sort.SliceStable 调用
func sortSliceStableForTest(cands []sigCandidate) {
	sort.SliceStable(cands, func(i, j int) bool {
		return normDeviation(cands[i].sig) > normDeviation(cands[j].sig)
	})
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

// TestCalcDynamicLeverage_ATR 验证波动率因子：ATR越高杠杆越低。
func TestCalcDynamicLeverage_ATR(t *testing.T) {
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
	// 边界：ATR=0 不应 panic 且应等于无 volFactor 惩罚的旧值
	levNoAtr := e.calcDynamicLeverage(baseSig(0), bal, 0)
	if levNoAtr <= 0 {
		t.Errorf("ATR=0 时杠杆=%d, 应>0", levNoAtr)
	}
	// 高波动应被 floor 夹住（ATR=5% → volFactor=1.0-4*0.25=0.0→夹到0.4）
	// base 15 * bal(0.8~1.0) * sig(1.2) * pos(1.0) * 0.4 ≈ 5.76~7.2
	if levHighVol > 8 {
		t.Errorf("高波动杠杆=%d 超出 floor 预期上限", levHighVol)
	}
}
