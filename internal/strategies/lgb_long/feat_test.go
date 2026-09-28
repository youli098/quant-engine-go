package lgb_long

import (
	"testing"

	"quant-engine/internal/contract"
)

const (
	tStep5m = int64(300_000)
	tStep1h = int64(3_600_000)
	tStep4h = int64(14_400_000)
	tNowMs  = int64(1_700_389_700_000)
)

func synthOHLC(n int, startMs, step int64, base float64) []contract.OHLC {
	out := make([]contract.OHLC, n)
	px := base
	for i := 0; i < n; i++ {
		px *= 1.0003
		out[i] = contract.OHLC{
			Ts: startMs + int64(i)*step,
			Open: px * 0.9995, High: px * 1.001, Low: px * 0.999,
			Close: px, Volume: 1000,
		}
	}
	return out
}

// goodHist 历史充足: 5m×1200, H1×80(全部 ≤ now-1h), H4×40(全部 ≤ now-4h)
func goodHist() (c5m, c1h, c4h []contract.OHLC, nowMs int64) {
	nowMs = tNowMs
	c5m = synthOHLC(1200, nowMs-tStep5m*1200, tStep5m, 100)
	c1h = synthOHLC(80, nowMs-tStep1h*80, tStep1h, 100)
	c4h = synthOHLC(40, nowMs-tStep4h*40, tStep4h, 100)
	return
}

func TestFeatShortC5MNotOK(t *testing.T) {
	_, c1h, c4h, nowMs := goodHist()
	c5m := synthOHLC(100, nowMs-tStep5m*100, tStep5m, 100)
	if _, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{}); ok {
		t.Fatal("short c5m must return ok=false")
	}
}

func TestFeatH1InsufficientNotOK(t *testing.T) {
	c5m, _, c4h, nowMs := goodHist()
	c1h := synthOHLC(5, nowMs-tStep1h*5, tStep1h, 100)
	if _, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{}); ok {
		t.Fatal("short c1H must return ok=false (no silent zero H1 feats)")
	}
}

func TestFeatH1UnalignedNotOK(t *testing.T) {
	c5m, _, c4h, nowMs := goodHist()
	// 80 根 H1 全部晚于 ts-1h → lastClosedIdx=-1, 历史不足
	c1h := synthOHLC(80, nowMs, tStep1h, 100)
	if _, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{}); ok {
		t.Fatal("c1H without closed bars at ts-1h must return ok=false")
	}
}

func TestFeatH4InsufficientNotOK(t *testing.T) {
	c5m, c1h, _, nowMs := goodHist()
	c4h := synthOHLC(5, nowMs-tStep4h*5, tStep4h, 100)
	if _, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{}); ok {
		t.Fatal("short c4H must return ok=false (no silent zero H4 feats)")
	}
}

func TestFeatMomInsufficientNotOK(t *testing.T) {
	c5m, c1h, _, nowMs := goodHist()
	// j=16: 旧逻辑 H4(r1/rsi) 可算, 但 mom72 需要 lag=18 → 不得 ok=true
	c4h := synthOHLC(17, nowMs-tStep4h*17, tStep4h, 100)
	if _, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{}); ok {
		t.Fatal("c4H short of mom lag 18 must return ok=false")
	}
}

func TestFeatOKWhenHistorySufficient(t *testing.T) {
	c5m, c1h, c4h, nowMs := goodHist()
	feats, ok := ExtractLGBLongFeatures(c5m, c1h, c4h, nowMs, [3]float64{})
	if !ok {
		t.Fatal("sufficient history must return ok=true")
	}
	// H1/H4/mom 段不应为静默 0 占位（合成序列有漂移, 数值非 0）
	if feats[22] == 0 && feats[23] == 0 {
		t.Fatal("H1 feats look silently zero-filled")
	}
	if feats[28] == 0 && feats[30] == 0 {
		t.Fatal("H4 feats look silently zero-filled")
	}
}
