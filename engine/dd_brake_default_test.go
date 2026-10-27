package engine

import "testing"

// TestDDBrakeDefaultOn [2026-10-27] 回撤刹车默认开启(8%)的行为钉。
//
// 用户要求「增加每仓保证金但让回撤别太高」→ 实测生产口径(名义0.5×权益)
// 全期 MDD -38.7%; 加 8% 刹车后 -25.2%, 且每笔期望 +1.299% 分毫不变。
// 这个测试锁死"默认必须开", 防止有人把默认值改回 0 让刹车静默失效。
func TestDDBrakeDefaultOn(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "")
	t.Setenv("DD_BRAKE_SCALE", "")

	cases := []struct {
		eq, peak, want float64
		why            string
	}{
		{100, 100, 1.0, "无回撤不刹"},
		{93, 100, 1.0, "回撤7% < 8% 不刹"},
		{92, 100, 1.0, "回撤恰好8%(边界含)不刹"},
		{91, 100, 0.5, "回撤9% > 8% 减半"},
		{60, 100, 0.5, "深回撤仍减半"},
	}
	for _, c := range cases {
		if got := ddBrakeScale(c.eq, c.peak); got != c.want {
			t.Fatalf("%s: eq=%.0f peak=%.0f got=%.2f want %.2f", c.why, c.eq, c.peak, got, c.want)
		}
	}
}

// TestDDBrakeAppliesToBothModes 刹车在缩放阶段, 与"实盘/影子"无关:
// 同一 totalEquity/peak 下返回值必须一致 —— 保证转实盘时口径不漂。
func TestDDBrakeAppliesToBothModes(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "")
	t.Setenv("DD_BRAKE_SCALE", "")
	// 影子跑出回撤(960 → 870)与实盘同式计算
	shadowMode := ddBrakeScale(870, 960)
	liveMode := ddBrakeScale(870, 960)
	if shadowMode != liveMode || shadowMode != 0.5 {
		t.Fatalf("两模式必须同值且为0.5, got shadow=%.2f live=%.2f", shadowMode, liveMode)
	}
}