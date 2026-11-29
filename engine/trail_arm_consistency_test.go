package engine

import (
	"math"
	"testing"
)

// TestTrailArm_单一口径 武装判定必须与「面板最高」/「平仓线保护」/「重放脚本」同一分母。
//
// 2026-11-28 事故(AT-USDT-SWAP): trailDecide 用比值口径 (entry/best-1),
// 而 trailPeakPct/面板/trailDecideRel/1m重放 用开仓价口径 (entry-best)/entry。
// arm=10 时两者差 0.909pp 的带: [9.0909%, 10%) 内 armed 每 tick 被清零又重设 ——
// 日志每秒刷「追踪止损启动 lvl=0.000000」, 且 rel 保护恒不动作, 该仓永远不会被 TRAIL 平掉。
//
// 本测试用网格扫一遍: 武装结果必须与 trailPeakPct >= arm 完全一致(双向)。
func TestTrailArm_单一口径(t *testing.T) {
	const (
		entry = 100.0
		arm   = 10.0
	)
	for _, side := range []string{"sell", "buy"} {
		for i := 0; i <= 500; i++ { // 峰值 0% ~ 25%, 步长 0.05pp
			peak := float64(i) * 0.05
			var best float64
			if side == "sell" {
				best = entry * (1 - peak/100.0)
			} else {
				best = entry * (1 + peak/100.0)
			}
			_, armed, _, _ := trailDecide(side, entry, best, false, best, arm, 10)
			want := trailPeakPct(side, entry, best) >= arm
			if armed != want {
				t.Fatalf("side=%s peak=%.4f%%: trailDecide armed=%v 但 trailPeakPct=%.6f%% (>=%.0f = %v)",
					side, peak, armed, trailPeakPct(side, entry, best), arm, want)
			}
		}
	}
}

// TestTrailArm_AT实盘回归 2026-11-28 18:45 的真实数值。
//
// entry=0.057050 / best=0.051790 / arm=10:
//
//	开仓价口径峰值 = 9.219982%  → 未到线, 不得武装
//	旧比值口径     = 10.156401% → 会被误判"已到线", 就是这次日志刷屏的来源
//
// 同时钉死: 连续两次判定都必须是未武装(禁止 armed 在两条口径之间反复翻转)。
func TestTrailArm_AT实盘回归(t *testing.T) {
	const (
		entry = 0.057050
		best  = 0.051790
		arm   = 10.0
	)
	denomPeak := trailPeakPct("sell", entry, best)
	ratioPeak := (entry/best - 1.0) * 100.0
	if math.Abs(denomPeak-9.219982) > 1e-4 {
		t.Fatalf("开仓价口径峰值=%v 期望 9.219982", denomPeak)
	}
	if ratioPeak < arm {
		t.Fatalf("旧比值口径=%v 本应 >= %.0f 才会触发误武装, 测试前提失效", ratioPeak, arm)
	}
	for i := 0; i < 3; i++ {
		_, armed, _, _ := trailDecide("sell", entry, best, false, entry*0.97, arm, 10)
		if armed {
			t.Fatalf("第%d次: 峰值 %.6f%% 未到 %.0f%% 却武装了 —— 翻转带复发", i+1, denomPeak, arm)
		}
		// rel 模式的平仓线也必须不动作(lvl=0), 否则会出现"未武装却按线平仓"
		if lvl, hit := trailDecideRel("sell", entry, best, armed, entry*0.97, arm, 0.30); lvl != 0 || hit {
			t.Fatalf("第%d次: 未武装时 rel 判定必须 (0,false), got (%v,%v)", i+1, lvl, hit)
		}
	}
	// 复位判定同样不得误触发(armed=false 时无需复位)
	if shouldResetArmed(false, denomPeak, arm) {
		t.Fatal("armed=false 不应判定为需要复位")
	}
}

// TestTrailArm_边界 恰好到线必须武装, 差一个微小量不得武装。
func TestTrailArm_边界(t *testing.T) {
	const entry = 100.0
	// 恰好在线上: best=90 -> 峰值 10%
	if _, armed, _, _ := trailDecide("sell", entry, 90.0, false, 90.0, 10.0, 10); !armed {
		t.Fatal("峰值恰为 10% 必须武装")
	}
	// 差 0.001pp: best 略高于 90
	if _, armed, _, _ := trailDecide("sell", entry, 90.001, false, 90.001, 10.0, 10); armed {
		t.Fatal("峰值 9.999% 不得武装")
	}
	// 多头镜像
	if _, armed, _, _ := trailDecide("buy", entry, 110.0, false, 110.0, 10.0, 10); !armed {
		t.Fatal("多头峰值恰为 10% 必须武装")
	}
}

// TestTrailArm_旧口径等效点 记录"改口径会让实际武装点后移"这一事实, 防止将来误以为等价。
//
//	arm=10 在新口径 = 浮盈 10.00%; 旧口径 = 浮盈 9.0909%(更早武装 0.909pp)
//
// 1m 重放(armcmp2_1128.py)与 5m 重放(replay_full.py)都用新口径 ⇒ 改后生产与回测一致。
func TestTrailArm_旧口径等效点(t *testing.T) {
	const entry = 100.0
	if _, armed, _, _ := trailDecide("sell", entry, 91.0, false, 91.0, 10.0, 10); armed {
		t.Fatal("浮盈 9.0% 不得武装(旧比值口径会武装, 因为 100/91-1=9.89% 仍<10... 该点应两边都不武装)")
	}
	if _, armed, _, _ := trailDecide("sell", entry, 90.95, false, 90.95, 10.0, 10); armed {
		t.Fatal("浮盈 9.05% 不得武装")
	}
	// 旧口径的武装起点 90.909...: 新口径必须仍未武装
	if _, armed, _, _ := trailDecide("sell", entry, 90.91, false, 90.91, 10.0, 10); armed {
		t.Fatalf("浮盈 9.09%% 不得武装(旧口径此处 ratio=%.4f%% 已过线)", (entry/90.91-1)*100)
	}
}
