package engine

import (
	"testing"

	"quant-engine/okx"
)

// btc24hFrom5m [10-29 extreme_dip_long] 纯函数表驱动测试。
// 口径必须与回测逐位一致: (close[t]/close[t-288]-1)*100, 288 = 24h/5m。

func edlCandles(n int, first, last float64) []okx.Candle {
	cs := make([]okx.Candle, n)
	if n == 0 {
		return cs
	}
	step := 0.0
	if n > 1 {
		step = (last - first) / float64(n-1)
	}
	for i := 0; i < n; i++ {
		cs[i].Close = first + step*float64(i)
	}
	return cs
}

func TestBtc24hFrom5m_Table(t *testing.T) {
	cases := []struct {
		name   string
		cs     []okx.Candle
		want   float64
		wantOK bool
	}{
		// 289 根: 首根 100 → 末根 92 = -8.00%
		{"跌8pct", edlCandles(289, 100, 92), -8.0, true},
		// 涨: 100 → 110 = +10.00%
		{"涨10pct", edlCandles(289, 100, 110), 10.0, true},
		// 平: 100 → 100 = 0
		{"平盘", edlCandles(289, 100, 100), 0.0, true},
		// 不足 289 根 = 未知 (预热期不许出单)
		{"288根不足", edlCandles(288, 100, 92), 0.0, false},
		{"空数组", nil, 0.0, false},
	}
	for _, c := range cases {
		got, ok := btc24hFrom5m(c.cs)
		if ok != c.wantOK {
			t.Fatalf("%s: ok=%v want %v", c.name, ok, c.wantOK)
		}
		if ok && (got-c.want > 1e-9 || c.want-got > 1e-9) {
			t.Fatalf("%s: got %.6f want %.6f", c.name, got, c.want)
		}
	}
}

// 参照价 <=0 必须判未知, 不许算出 Inf/NaN 灌进策略 (会让 <= 阈值恒真 → 任何时刻开多)
func TestBtc24hFrom5m_ZeroRef(t *testing.T) {
	cs := edlCandles(289, 100, 92)
	cs[0].Close = 0 // 289-1-288 = 0 → ref 即 cs[0]
	if _, ok := btc24hFrom5m(cs); ok {
		t.Fatal("参照价=0 必须返回 ok=false")
	}
	cs2 := edlCandles(289, 100, 92)
	cs2[288].Close = 0 // 最后一根
	if _, ok := btc24hFrom5m(cs2); ok {
		t.Fatal("末根价=0 必须返回 ok=false")
	}
}

// 口径核对: 用的是 t-288 而非 t-287 / t-289 (差一根就与回测漂移)
func TestBtc24hFrom5m_ExactLag(t *testing.T) {
	cs := make([]okx.Candle, 300)
	for i := range cs {
		cs[i].Close = 100
	}
	// 只把 t-288 改成 50 → 应算出 (100/50-1)*100 = +100%
	cs[300-1-288].Close = 50
	got, ok := btc24hFrom5m(cs)
	if !ok {
		t.Fatal("应可算")
	}
	if got-100 > 1e-9 || 100-got > 1e-9 {
		t.Fatalf("lag 口径错: got %.4f want 100 (必须用 t-288)", got)
	}
}
