package engine

import "testing"

// TestCapLeverageKeepNotional 杠杆封顶必须"名义不变、保证金增加"。
//
// [2026-10-27 用户要求] "每仓保证金太少了, 想增加" —— 但放大会放大回撤。
// 正确做法: 只降杠杆并按比例加保证金, 名义/盈亏/回撤分毫不变, 强平距离拉远。
func TestCapLeverageKeepNotional(t *testing.T) {
	cases := []struct {
		lever       int
		margin      float64
		cap         float64
		wantLever   int
		wantMargin  float64
		why         string
	}{
		{6, 83.0, 4, 4, 124.5, "6x→4x 保证金×1.5(名义不变)"},
		{10, 50.0, 4, 4, 125.0, "10x→4x 保证金×2.5"},
		{4, 100.0, 4, 4, 100.0, "已在封顶值不动"},
		{3, 120.0, 4, 3, 120.0, "低于封顶不动"},
		{6, 83.0, 0, 6, 83.0, "cap=0 关闭"},
		{6, 83.0, 5, 5, 99.6, "6x→5x 保证金×1.2"},
	}
	for _, c := range cases {
		gl, gm := capLeverageKeepNotional(c.lever, c.margin, c.cap)
		if gl != c.wantLever {
			t.Fatalf("%s: lever got %d want %d", c.why, gl, c.wantLever)
		}
		if d := gm - c.wantMargin; d > 0.05 || d < -0.05 {
			t.Fatalf("%s: margin got %.2f want %.2f", c.why, gm, c.wantMargin)
		}
	}
}

// TestCapLeverageNotionalInvariant 名义必须严格不变: margin×lever 恒定
func TestCapLeverageNotionalInvariant(t *testing.T) {
	const margin, lever = 83.0, 6
	base := margin * float64(lever)
	for _, cap := range []float64{5, 4, 3, 2} {
		_, m := capLeverageKeepNotional(lever, margin, cap)
		if d := m*cap - base; d > 0.01 || d < -0.01 {
			t.Fatalf("cap=%.0f 名义漂移: got %.2f want %.2f", cap, m*cap, base)
		}
	}
}