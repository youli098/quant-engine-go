package lgb_long

import (
	"math"
	"testing"

	"quant-engine/internal/contract"
)

// ---------------------------------------------------------------------------
// 2-3 脏 K 线不得进入模型（NaN/Inf 全字段校验 + 出口兜底）
// ---------------------------------------------------------------------------
//
// OKX 在合成/断线重连时偶发给出 NaN 或 Inf。只要 h/l/o/v 里有一个是 NaN，
// 34 维里就会有 NaN；LightGBM 对 NaN 的处理是走 default_left 分支 ——
// 不报错、不返回 false，只是静默给出一个错的分数。这类信号事后完全无法排查。

func withBrokenField(base []contract.OHLC, mutate func(*contract.OHLC)) []contract.OHLC {
	out := make([]contract.OHLC, len(base))
	copy(out, base)
	mutate(&out[len(out)-1]) // 只弄坏最后一根（参与特征的那一根）
	return out
}

func TestFeat拒绝NaN高开低收量(t *testing.T) {
	_, c1h, c4h, nowMs := goodHist()
	nan := math.NaN()
	pinf := math.Inf(1)

	cases := []struct {
		name   string
		mutate func(*contract.OHLC)
	}{
		{"High=NaN", func(c *contract.OHLC) { c.High = nan }},
		{"Low=NaN", func(c *contract.OHLC) { c.Low = nan }},
		{"Open=NaN", func(c *contract.OHLC) { c.Open = nan }},
		{"Volume=NaN", func(c *contract.OHLC) { c.Volume = nan }},
		{"High=+Inf", func(c *contract.OHLC) { c.High = pinf }},
		{"Low=+Inf", func(c *contract.OHLC) { c.Low = pinf }},
		{"Open=-Inf", func(c *contract.OHLC) { c.Open = math.Inf(-1) }},
		{"Volume=+Inf", func(c *contract.OHLC) { c.Volume = pinf }},
		{"Volume<0", func(c *contract.OHLC) { c.Volume = -1 }},
	}
	for _, c := range cases {
		c5m := withBrokenField(synthOHLC(1200, nowMs-tStep5m*1200, tStep5m, 100), c.mutate)
		if _, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{}); ok {
			t.Fatalf("%s 必须被拒绝(ok=false)，否则脏数据会静默喂进模型", c.name)
		}
	}
}

// TestFeat允许成交量为零
//
// 真的没成交时 volume=0 是合法数据，不能因为"0"就把整根 bar 丢掉 ——
// 那会误杀低流动性币的整个扫描周期。
func TestFeat允许成交量为零(t *testing.T) {
	c5m, c1h, c4h, nowMs := goodHist()
	for i := range c5m {
		c5m[i].Volume = 0
	}
	if _, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{}); !ok {
		t.Fatal("成交量为 0 是合法数据(真没成交)，不应丢弃该 bar")
	}
}

// TestFeat出口兜底拦NaN_poolMom
//
// 出口兜底的意义：poolMom 上游异常(除零/强平距算错)会传导到特征 31-33，
// 逐项校验覆盖不到，只能靠出口这一道。
func TestFeat出口兜底拦NaN_poolMom(t *testing.T) {
	c5m, c1h, c4h, nowMs := goodHist()
	nan := math.NaN()
	if _, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{nan, nan, nan}); ok {
		t.Fatal("poolMom 为 NaN 时必须在出口兜底被拦下(ok=false)")
	}
}

// TestFeat正常数据仍可用 锁住"修了脏数据但不能把好数据也挡在外面"
func TestFeat正常数据仍可用(t *testing.T) {
	c5m, c1h, c4h, nowMs := goodHist()
	feats, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{})
	if !ok {
		t.Fatal("正常合成数据必须可用")
	}
	for k, v := range feats {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("正常数据第 %d 维不应为 NaN/Inf，实际 %v", k, v)
		}
	}
}
