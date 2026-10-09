package lr_short

import (
	"math"
	"testing"

	"quant-engine/internal/contract"
)

// ---------------------------------------------------------------------------
// [P1-③] 脏 K 线 / 毒池中位数不得进入 LR 特征 (NaN/Inf 入口+出口校验)
// ---------------------------------------------------------------------------
//
// NaN 不满足任何大小比较, 旧 `v <= 0` 完全拦不住: 一根 NaN 收盘价会进 Wilder
// RSI/ATR 递推把 ag/al 永久毒化 → 该币此后所有 bar 静默 0 信号。
// 与 signal/lr_feature.go(=parity 基准实现)同口径, 毒值一律返回 invalid(ok=false)。
// parity 对拍: cmd/lrparity + signal/golden_parity_test.go TestGoldenLRParity。

// goodHist 构造一份刚好够长、数值健康的 5m + 4H 历史(特征应 ok=true)。
func goodHist() (c5m, c4H []contract.OHLC, nowMs int64) {
	for i := 0; i < 130; i++ {
		px := 100 + 0.05*float64(i) + 0.5*math.Sin(float64(i))
		c5m = append(c5m, contract.OHLC{
			Ts: int64(i) * 300000, Open: px, High: px * 1.001, Low: px * 0.999, Close: px,
		})
	}
	for k := 0; k < 25; k++ {
		px := 100 + 0.3*float64(k) + 0.8*math.Sin(float64(k))
		c4H = append(c4H, contract.OHLC{
			Ts: int64(k) * 14400000, Open: px, High: px * 1.002, Low: px * 0.998, Close: px,
		})
	}
	nowMs = 25 * 14400000 // c4H 最后一根 Ts=24*4h = nowMs-4h → 恰好 j=24
	return c5m, c4H, nowMs
}

func withBroken5m(mutate func(*contract.OHLC)) ([]contract.OHLC, []contract.OHLC, int64) {
	c5m, c4H, nowMs := goodHist()
	mutate(&c5m[len(c5m)-1]) // 只弄坏参与特征的最后一根
	return c5m, c4H, nowMs
}

func TestFeat拒绝NaN收盘价(t *testing.T) {
	c5m, c4H, nowMs := withBroken5m(func(b *contract.OHLC) { b.Close = math.NaN() })
	if _, ok := ExtractLRFeatures(c5m, c4H, nowMs, [3]float64{}); ok {
		t.Fatal("NaN 收盘价必须返回 invalid(ok=false), 否则 Wilder 递推被永久毒化")
	}
}

func TestFeat拒绝Inf收盘价(t *testing.T) {
	c5m, c4H, nowMs := withBroken5m(func(b *contract.OHLC) { b.Close = math.Inf(1) })
	if _, ok := ExtractLRFeatures(c5m, c4H, nowMs, [3]float64{}); ok {
		t.Fatal("Inf 收盘价必须返回 invalid")
	}
}

func TestFeat拒绝NaN高低价(t *testing.T) {
	c5m, c4H, nowMs := withBroken5m(func(b *contract.OHLC) { b.High = math.NaN() })
	if _, ok := ExtractLRFeatures(c5m, c4H, nowMs, [3]float64{}); ok {
		t.Fatal("NaN High 会毒化 ATR, 必须返回 invalid")
	}
	c5m, c4H, nowMs = withBroken5m(func(b *contract.OHLC) { b.Low = math.Inf(-1) })
	if _, ok := ExtractLRFeatures(c5m, c4H, nowMs, [3]float64{}); ok {
		t.Fatal("-Inf Low 必须返回 invalid")
	}
}

func TestFeat出口兜底拦NaN_poolMom(t *testing.T) {
	c5m, c4H, nowMs := goodHist()
	pool := [3]float64{math.NaN(), 0, 0}
	if _, ok := ExtractLRFeatures(c5m, c4H, nowMs, pool); ok {
		t.Fatal("poolMomMed 毒值 → 特征含 NaN, 必须出口兜底判 invalid")
	}
}

func TestFeat正常数据仍可用(t *testing.T) {
	c5m, c4H, nowMs := goodHist()
	feats, ok := ExtractLRFeatures(c5m, c4H, nowMs, [3]float64{0.1, -0.2, 0.3})
	if !ok {
		t.Fatal("健康数据应 ok=true, 不能被新校验误杀")
	}
	for i, f := range feats {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			t.Fatalf("feats[%d]=%v 含 NaN/Inf", i, f)
		}
	}
}
