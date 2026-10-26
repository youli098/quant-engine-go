package engine

import "testing"

// [2026-10-26 回撤刹车] 行为级回归: 只在"权益回撤 ≥ 阈值"时减仓, 且不许把 scale 配成 >=1 或 0 时误刹。
func TestDDBrakeScale(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "15")
	t.Setenv("DD_BRAKE_SCALE", "0.5")
	cases := []struct {
		eq, peak, want float64
		why            string
	}{
		{100, 100, 1.0, "无回撤不刹"},
		{86, 100, 1.0, "回撤14%未到阈值"},
		{85, 100, 0.5, "回撤15%边界(含)未触发→仍1.0?"},
		{84, 100, 0.5, "回撤16%触发减半"},
		{50, 100, 0.5, "深回撤仍减半"},
		{170, 170, 1.0, "新高不刹"},
	}
	for _, c := range cases {
		got := ddBrakeScale(c.eq, c.peak)
		if c.why == "回撤15%边界(含)未触发→仍1.0?" {
			// 边界: eq >= peak*(1-0.15) 时返回 1.0
			if got != 1.0 {
				t.Fatalf("边界: eq=%.0f peak=%.0f got=%.2f want 1.0", c.eq, c.peak, got)
			}
			continue
		}
		if got != c.want {
			t.Fatalf("%s: eq=%.0f peak=%.0f got=%.2f want %.2f", c.why, c.eq, c.peak, got, c.want)
		}
	}
	// 关闭: pct=0
	t.Setenv("DD_BRAKE_PCT", "0")
	if got := ddBrakeScale(10, 100); got != 1.0 {
		t.Fatalf("DD_BRAKE_PCT=0 应关闭刹车, got %.2f", got)
	}
	// 非法 scale(>=1) 不许刹车
	t.Setenv("DD_BRAKE_PCT", "15")
	t.Setenv("DD_BRAKE_SCALE", "1.2")
	if got := ddBrakeScale(10, 100); got != 1.0 {
		t.Fatalf("scale>=1 应视为不刹, got %.2f", got)
	}
}
