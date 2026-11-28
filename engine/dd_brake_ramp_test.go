package engine

import "testing"

// TestDDBrakeRamp_渐进释放 [2026-11-29] 回撤刹车「渐进释放」的行为钉。
//
//	规则: DD_BRAKE_RAMP>0 时, 恢复线之上留 RAMP 宽的过渡带, 缩放从 DD_BRAKE_SCALE 线性爬到 1。
//	      mult = sc + (1-sc) * clamp((eq/peak - line)/RAMP, 0, 1),  line = 1 - DD_BRAKE_PCT/100。
//	动机: 防「权益刚爬回恢复线就开最大仓」(O-USDT-SWAP 2026-11-28 19:20 实证)。
func TestDDBrakeRamp_渐进释放(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "8")
	t.Setenv("DD_BRAKE_SCALE", "0.5")
	t.Setenv("DD_BRAKE_RAMP", "0.05")

	const peak = 1000.0
	line := 1.0 - 8.0/100.0 // 0.92

	cases := []struct {
		name string
		eq   float64
		want float64
	}{
		{"线下仍半仓", peak*0.90, 0.5},
		{"恰好在恢复线 -> 仍半仓(不跳满)", peak * line, 0.5},
		{"过渡带 1/4 处", peak*(line + 0.05*0.25), 0.5 + 0.5*0.25},
		{"过渡带正中 -> 0.75", peak*(line + 0.05*0.50), 0.75},
		{"过渡带 3/4 处", peak*(line + 0.05*0.75), 0.5 + 0.5*0.75},
		{"过渡带上沿 -> 满仓", peak * (line + 0.05), 1.0},
		{"上沿之上 -> 满仓", peak * (line + 0.20), 1.0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ddBrakeScale(c.eq, peak)
			if diff := got - c.want; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("ddBrakeScale(%.2f, %.2f) = %.4f, want %.4f", c.eq, peak, got, c.want)
			}
		})
	}
}

// TestDDBrakeRamp_关闭时逐位退回二值行为 [2026-11-29] RAMP<=0 是原行为的严格超集。
func TestDDBrakeRamp_关闭时逐位退回二值行为(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "8")
	t.Setenv("DD_BRAKE_SCALE", "0.5")
	for _, ramp := range []string{"", "0", "-1", "0.05"} {
		t.Setenv("DD_BRAKE_RAMP", ramp)
		if ramp == "0.05" {
			continue // 该档是新行为, 由上一个用例覆盖
		}
		if got := ddBrakeScale(1000*0.99, 1000); got != 1 {
			t.Fatalf("RAMP=%q 线上应满仓, got %.4f", ramp, got)
		}
		if got := ddBrakeScale(1000*0.90, 1000); got != 0.5 {
			t.Fatalf("RAMP=%q 线下应半仓, got %.4f", ramp, got)
		}
	}
}

// TestDDBrakeRamp_渐进不改变线下行为 [2026-11-29] 过渡带只在恢复线【之上】; 线下恒为 DD_BRAKE_SCALE。
func TestDDBrakeRamp_渐进不改变线下行为(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "8")
	t.Setenv("DD_BRAKE_SCALE", "0.5")
	t.Setenv("DD_BRAKE_RAMP", "0.05")
	for _, eq := range []float64{1000 * 0.50, 1000 * 0.80, 1000 * 0.91, 1000 * 0.919} {
		if got := ddBrakeScale(eq, 1000); got != 0.5 {
			t.Fatalf("eq=%.2f 线下应恒 0.5, got %.4f", eq, got)
		}
	}
}

// TestDDBrakeRamp_缩放系数无效时置1 [2026-11-29] DD_BRAKE_SCALE 显式越界(<=0 或 >=1)返回 1。
// 注意: 空串不是"无效" —— envFloat 对空串返回默认 0.5, 属有效档, 不在本用例范围。
func TestDDBrakeRamp_缩放系数无效时置1(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "8")
	t.Setenv("DD_BRAKE_RAMP", "0.05")
	for _, sc := range []string{"0", "-0.5", "1", "1.5"} {
		t.Setenv("DD_BRAKE_SCALE", sc)
		if got := ddBrakeScale(1000*0.90, 1000); got != 1 {
			t.Fatalf("SC=%q 无效应返回 1, got %.4f", sc, got)
		}
		if got := ddBrakeScale(1000*0.94, 1000); got != 1 {
			t.Fatalf("SC=%q 无效应返回 1(过渡带内), got %.4f", sc, got)
		}
	}
	// 空串 = 用默认 0.5, 属有效档: 线下半仓、过渡带内渐进
	t.Setenv("DD_BRAKE_SCALE", "")
	if got := ddBrakeScale(1000*0.90, 1000); got != 0.5 {
		t.Fatalf("SC 空串应取默认 0.5(线下), got %.4f", got)
	}
	if got := ddBrakeScale(1000*0.94, 1000); got < 0.6999 || got > 0.7001 {
		t.Fatalf("SC 空串 + 过渡带中点应 0.70, got %.4f", got)
	}
}

// TestDDBrakeRamp_单调不减 [2026-11-29] 缩放必须随权益单调不减 —— 权益涨不该让新仓更小。
func TestDDBrakeRamp_单调不减(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "8")
	t.Setenv("DD_BRAKE_SCALE", "0.5")
	t.Setenv("DD_BRAKE_RAMP", "0.05")
	prev := 0.0
	for i := 0; i <= 100; i++ {
		eq := 1000 * (0.85 + 0.30*float64(i)/100.0)
		got := ddBrakeScale(eq, 1000)
		if got < prev-1e-12 {
			t.Fatalf("eq=%.2f 缩放 %.4f 低于前值 %.4f —— 非单调", eq, got, prev)
		}
		prev = got
	}
}
