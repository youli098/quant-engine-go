package lgb_long

import (
	"math"
	"testing"
)

// AtrPct 必须与 atrPctAt 末根同值; 禁止 SMA 种子第二套 ATR.
func TestAtrPct_MatchesAtrPctAtLast(t *testing.T) {
	// 构造 30 根序列
	n := 30
	h := make([]float64, n)
	l := make([]float64, n)
	c := make([]float64, n)
	for i := 0; i < n; i++ {
		c[i] = 100 + float64(i)*0.5
		h[i] = c[i] + 2
		l[i] = c[i] - 1.5
	}
	got := AtrPct(h, l, c, 14)
	want := atrPctAt(h, l, c, 14, n-1)
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("AtrPct=%v atrPctAt=%v", got, want)
	}
	if got <= 0 {
		t.Fatal("ATR must be positive on this series")
	}
}

// 与 Python _atr_pct 同构: a[0]=tr[0]; a[i]=(a[i-1]*(p-1)+tr[i])/p
func TestAtrPct_SeedIsTr0(t *testing.T) {
	// 构造 20 根 (n=14 需要至少 15 根才能算末根)
	N := 20
	h := make([]float64, N)
	l := make([]float64, N)
	c := make([]float64, N)
	for i := 0; i < N; i++ {
		c[i] = 100 + float64(i)*2
		h[i] = c[i] + 3
		l[i] = c[i] - 2
	}
	// 手算 Wilder: 种子 tr[0], k=1/14
	k := 1.0 / 14.0
	tr0 := h[0] - l[0] // 5
	a := tr0
	for i := 1; i < N; i++ {
		d1 := h[i] - l[i]
		d2 := math.Abs(h[i] - c[i-1])
		d3 := math.Abs(l[i] - c[i-1])
		tri := math.Max(d1, math.Max(d2, d3))
		a = k*tri + (1-k)*a
	}
	want := a / c[N-1] * 100
	got := AtrPct(h, l, c, 14)
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("AtrPct=%v want=%v (tr0-seed Wilder)", got, want)
	}
}
