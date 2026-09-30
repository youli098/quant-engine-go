package engine

import (
	"testing"
	"time"

	"quant-engine/internal/risk"
	"quant-engine/okx"
)

// [G1] trendFromDaily: 样本不足/坏价 → ok=false; 30天口径 = 最后一根 vs 倒数第31根。
func TestTrendFromDaily(t *testing.T) {
	mk := func(closes ...float64) []okx.Candle {
		out := make([]okx.Candle, len(closes))
		for i, c := range closes {
			out[i] = okx.Candle{Ts: int64(i) * 86400000, Close: c}
		}
		return out
	}
	if _, ok := trendFromDaily(mk(1, 2, 3)); ok {
		t.Fatalf("3根样本必须 ok=false")
	}
	ds := make([]float64, 31)
	for i := range ds {
		ds[i] = 100
	}
	ds[30] = 110 // 涨10%
	chg, ok := trendFromDaily(mk(ds...))
	if !ok || chg < 0.0999 || chg > 0.1001 {
		t.Fatalf("涨段: chg=%.4f ok=%v", chg, ok)
	}
	ds[30] = 90
	chg, _ = trendFromDaily(mk(ds...))
	if chg >= 0 {
		t.Fatalf("跌段必须 <0: %.4f", chg)
	}
	ds[0] = 0 // 坏价
	if _, ok := trendFromDaily(mk(ds...)); ok {
		t.Fatalf("坏价必须 ok=false")
	}
}

// [G1] g1LongBlock 三闸全表: 时段/BTC30d/LR共识, fail-closed 语义。
func TestG1LongBlock(t *testing.T) {
	b := &V2Bridge{}
	// 北京 21 点 (UTC 13:00)
	t21 := time.Date(2026, 10, 1, 13, 0, 0, 0, time.UTC).UnixMilli()
	if why := b.g1LongBlock(t21, 0.9, true); why == "" {
		t.Fatalf("21点必须拦")
	}
	// 北京 10 点 (UTC 02:00) + 趋势未知 → fail-closed
	t10 := time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC).UnixMilli()
	if why := b.g1LongBlock(t10, 0.9, true); why == "" {
		t.Fatalf("趋势未知必须拦(fail-closed)")
	}
	// 已知非涨段
	b.SetBtcTrend(-0.02, true)
	if why := b.g1LongBlock(t10, 0.9, true); why == "" {
		t.Fatalf("非涨段必须拦")
	}
	// 涨段但 LR 缺失/不通过
	b.SetBtcTrend(0.05, true)
	if why := b.g1LongBlock(t10, 0.9, false); why == "" {
		t.Fatalf("LR缺失必须拦(fail-closed)")
	}
	if why := b.g1LongBlock(t10, 0.49, true); why == "" {
		t.Fatalf("LR p<0.5 必须拦")
	}
	// 全过
	if why := b.g1LongBlock(t10, 0.5, true); why != "" {
		t.Fatalf("全条件满足必须放行, got %q", why)
	}
	_ = risk.AsiaShanghai // 时区口径锚定(与 risk sessionGate 同源)
}
