package trade

import "testing"

// ---------------------------------------------------------------------------
// 1-5 止损必须在强平线以内
// ---------------------------------------------------------------------------

// TestClampSLTarget_止损必须留在强平线内
//
// 硬约束：止损 > 强平距 = 挂在强平线外的假止损，价格先碰强平价被市价强平，
// 保证金全没，而本地/OCO 的止损单一笔都成交不了。
// 旧实现的固定下限 2.0% 会在高杠杆下违反这条（25x/mmr2% → 强平距仅 2.0%）。
func TestClampSLTarget_止损必须留在强平线内(t *testing.T) {
	cases := []struct {
		name    string
		liqDist float64 // 强平距离(%)
		slPct   float64 // 传入止损(%)
	}{
		{"25x/mmr2% 强平距2.0%", 2.0, 8.0},
		{"20x/mmr3% 强平距1.0%", 1.0, 8.0},
		{"30x/mmr2% 强平距1.33%", 1.3333, 8.0},
		{"16x/mmr2% 强平距3.95%", 3.95, 10.0},
		{"极小强平距0.1%", 0.1, 8.0},
	}
	for _, c := range cases {
		got := clampSLTarget(c.liqDist, c.slPct)
		if got >= c.liqDist {
			t.Fatalf("%s: 止损%.4f%% 必须 < 强平距%.4f%%（否则是永远不触发的假止损）",
				c.name, got, c.liqDist)
		}
		if got <= 0 {
			t.Fatalf("%s: 止损%.4f%% 必须为正", c.name, got)
		}
	}
}

// TestClampSLTarget_低杠杆不动止损
//
// 强平距很大时（8x/mmr0.5% → 12% 强平距，配置 SL 10% 本来就在里面），
// 绝对不能动 —— 无条件收窄在回测 20 档里是净 -447%。
func TestClampSLTarget_低杠杆不动止损(t *testing.T) {
	if got := clampSLTarget(12.0, 10.0); got != 10.0 {
		t.Fatalf("强平距12%% 时配置SL10%% 本来就安全，不该被改成 %.4f%%", got)
	}
	if got := clampSLTarget(11.5, 10.0); got != 10.0 {
		t.Fatalf("强平距11.5%% 时 SL10%% 安全，不该被改成 %.4f%%", got)
	}
}

// TestClampSLTarget_高杠杆才收窄
func TestClampSLTarget_高杠杆才收窄(t *testing.T) {
	// 14x/mmr1.14% → 强平距约 6.0%，配置 SL10% 确实越界 → 收到 0.95×6.0=5.7%
	got := clampSLTarget(6.0, 10.0)
	if got < 5.6 || got > 5.8 {
		t.Fatalf("强平距6%% 时 SL 应收到 ~5.7%%，实际 %.4f%%", got)
	}
	if got >= 6.0 {
		t.Fatalf("收窄后仍不在强平线内: %.4f%%", got)
	}
}

// TestClampSLTarget_下限不为零
func TestClampSLTarget_下限不为零(t *testing.T) {
	// 强平距极小(0.05%)时也要给出一个正的、且在强平线内的止损
	got := clampSLTarget(0.05, 8.0)
	if got <= 0 {
		t.Fatalf("止损必须为正，实际 %.6f%%", got)
	}
	if got >= 0.05 {
		t.Fatalf("止损必须留在强平线内，实际 %.6f%% >= 0.05%%", got)
	}
}
