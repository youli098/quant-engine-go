package engine

import (
	"math"
	"testing"

	"quant-engine/okx"
)

// medianOf: 奇偶/空集 语义对齐 numpy.median (空=0)。
func TestMedianOf(t *testing.T) {
	if got := medianOf(nil); got != 0 {
		t.Errorf("空集应返回0, got %v", got)
	}
	if got := medianOf([]float64{3, 1, 2}); got != 2 {
		t.Errorf("奇数中位应2, got %v", got)
	}
	if got := medianOf([]float64{4, 1, 2, 3}); got != 2.5 {
		t.Errorf("偶数中位应2.5, got %v", got)
	}
}

// feedRegime/poolRegime: 24h收益登记与全池中位 (last vs 288根前, 无未来函数)。
func TestRegimeBook(t *testing.T) {
	b := &V2Bridge{regimeRet: map[string]float64{}}
	mk := func(last float64) []okx.Candle {
		cs := make([]okx.Candle, 289)
		for i := range cs {
			cs[i] = okx.Candle{Close: 100}
		}
		cs[len(cs)-1].Close = last
		return cs
	}
	// 空簿=0(跌regime默认)
	if got := b.poolRegime(); got != 0 {
		t.Errorf("空簿应0, got %v", got)
	}
	b.feedRegime("A", mk(102)) // +2%
	b.feedRegime("B", mk(98))  // -2%
	got := b.poolRegime()
	if math.Abs(got-0) > 1e-9 {
		t.Errorf("两币 +2%%/-2%% 中位应≈0, got %v", got)
	}
	b.feedRegime("C", mk(104)) // +4% → 中位=+2%
	if math.Abs(b.poolRegime()-0.02) > 1e-9 {
		t.Errorf("三币中位应+2%%, got %v", b.poolRegime())
	}
	// 长度不足不登记
	b.feedRegime("D", []okx.Candle{{Close: 50}})
	if _, ok := b.regimeRet["D"]; ok {
		t.Errorf("不足289根不应登记")
	}
}
