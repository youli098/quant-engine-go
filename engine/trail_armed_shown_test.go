package engine

import (
	"testing"

	"quant-engine/trade"
)

// TestTrailArmedShownAt_与判定同口径 面板"上膛"必须与 trailDecideRel 的实际判定一致。
//
// 事故(2026-11-28): arm 7->10 上调后, 在途仓 TrailArmed 还是 7% 时代写下的 true,
// 面板渲染成绿色"TRAIL 上膛 10%", 而峰值只有 7.8% —— 差 2.2pp 根本不会平。
// 这里把"显示=判定"钉成契约: 只要 shown=false, 价格回到开仓价也不许 hit。
func TestTrailArmedShownAt_与判定同口径(t *testing.T) {
	const entry = 100.0
	peaks := []float64{0, 1.0, 5.0, 7.5, 9.99, 10.0, 12.0, 20.0}
	arms := []float64{7.0, 10.0}
	for _, arm := range arms {
		for _, pk := range peaks {
			best := entry * (1.0 - pk/100.0) // 空单: 浮盈 = (entry-best)/entry
			p := &trade.Position{Side: "sell", EntryPrice: entry, TrailBest: best, TrailArmed: true, TrailArmPct: arm}
			shown := trailArmedShownAt(p, arm, true)
			want := pk >= arm
			if shown != want {
				t.Fatalf("arm=%.0f 峰值=%.2f: shown=%v want %v", arm, pk, shown, want)
			}
			// 价格回到开仓价(对空单=最不利), 判定必须与 shown 一致
			_, hit := trailDecideRel("sell", entry, best, true, entry, arm, 0.30)
			if shown && !hit {
				t.Fatalf("arm=%.0f 峰值=%.2f: shown=true 但判定 hit=false (显示说已上膛, 实际不平)", arm, pk)
			}
			if !shown && hit {
				t.Fatalf("arm=%.0f 峰值=%.2f: shown=false 但判定 hit=true (显示说没上膛, 实际会平)", arm, pk)
			}
		}
	}
}

// TestTrailArmedShownAt_未武装与非回撤模式 abs 模式下武装即生效(没有峰值门槛), 未武装恒 false。
func TestTrailArmedShownAt_未武装与非回撤模式(t *testing.T) {
	p := &trade.Position{Side: "sell", EntryPrice: 100, TrailBest: 95, TrailArmed: true, TrailArmPct: 10}
	if !trailArmedShownAt(p, 10, false) {
		t.Fatal("abs 模式已武装应显示上膛")
	}
	p.TrailArmed = false
	if trailArmedShownAt(p, 10, true) {
		t.Fatal("未武装不许显示上膛")
	}
	if trailArmedShownAt(nil, 10, true) {
		t.Fatal("nil 持仓不许显示上膛")
	}
	if trailArmedShownAt(&trade.Position{Side: "sell", EntryPrice: 100, TrailArmed: true}, 0, true) {
		t.Fatal("档位<=0(TRAIL 关闭)不许显示上膛")
	}
}

// TestShouldResetArmed 档位上调后旧武装标志必须失效(否则日志/面板都停在旧档)。
func TestShouldResetArmed(t *testing.T) {
	cases := []struct {
		name  string
		armed bool
		peak  float64
		arm   float64
		want  bool
	}{
		{"峰值不足新档_清零", true, 7.8, 10, true},
		{"刚好到线_保留", true, 10, 10, false},
		{"超过线_保留", true, 12.5, 10, false},
		{"本来未武装_不动", false, 0, 10, false},
		{"档位0(TRAIL关)_不清", true, 7.8, 0, false},
		{"旧档7正常武装_不动", true, 7.8, 7, false},
	}
	for _, c := range cases {
		if got := shouldResetArmed(c.armed, c.peak, c.arm); got != c.want {
			t.Fatalf("%s: got=%v want %v", c.name, got, c.want)
		}
	}
}

// TestTrailPeakPct 峰值口径: 分母必须是开仓价(与日志"盈亏/最高"一致), 空多对称。
func TestTrailPeakPct(t *testing.T) {
	if got := trailPeakPct("sell", 100, 93); got < 6.999 || got > 7.001 {
		t.Fatalf("空单峰值=%.4f want 7", got)
	}
	if got := trailPeakPct("buy", 100, 107); got < 6.999 || got > 7.001 {
		t.Fatalf("多单峰值=%.4f want 7", got)
	}
	if got := trailPeakPct("sell", 100, 0); got != 0 {
		t.Fatalf("best=0 应回落为 0 峰值, got %.4f", got)
	}
	if got := trailPeakPct("sell", 0, 90); got != 0 {
		t.Fatalf("entry=0 应返回 0, got %.4f", got)
	}
	// 反向(浮亏)不得算成正峰值
	if got := trailPeakPct("sell", 100, 105); got > 0 {
		t.Fatalf("空单 best 高于 entry 应为负峰值, got %.4f", got)
	}
}