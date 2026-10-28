package trade

import (
	"testing"
	"time"
)

// TestReentryCooldownAlignedWithBacktest [2026-10-28] 平仓后重开冷却必须与回测同口径。
//
// 回测器(bt_live_1026 / bt_mom_1028b): free_after[ci] = 出场根 + GAP(6 根 5m) = 30 分钟, 不分盈亏。
// 引擎旧实现: 盈利 3 分钟 / 亏损(空) 15 分钟 → 比回测宽 10 倍 / 2 倍。
//
// 后果(实盘 2026-10-27~28 实证): TRAIL 让盈利平仓变多 → 同币反复开仓
// (DOOD 一天 7 次 / APR 6 次), 每笔多付一次往返费, 且 APR 第 6 次撞反向暴走
// -12.52%, 把前 5 次 +7.04% 全吐回。实盘单量结构系统性偏离回测。
func TestReentryCooldownAlignedWithBacktest(t *testing.T) {
	const barMs = 5 * time.Minute
	const backtestGapBars = 6 // bt_*: GAP = 6

	cases := []struct {
		pnl  float64
		side string
		want time.Duration
		why  string
	}{
		{+0.012, "sell", 30 * time.Minute, "盈利·空 → 30 分钟(原 3 分钟, 与回测 6 根对齐)"},
		{+0.005, "buy", 30 * time.Minute, "盈利·多 → 30 分钟(原 3 分钟)"},
		{0, "sell", 30 * time.Minute, "打平算盈利侧 → 30 分钟"},
		{-0.012, "sell", 30 * time.Minute, "亏损·空 → 30 分钟(原 15 分钟)"},
		{-0.012, "buy", 4 * time.Hour, "亏损·多 → 4 小时(10-22 回测: 多单 30分-2h 重开胜率仅 6%)"},
	}
	for _, c := range cases {
		got := reentryCooldownMin(c.pnl, c.side)
		if got != c.want {
			t.Errorf("%s: got %v want %v", c.why, got, c.want)
		}
		if c.pnl >= 0 || c.side == "sell" {
			if got != backtestGapBars*barMs {
				t.Logf("注意: %s = %v, 回测 GAP=%d根×5m=%v",
					c.why, got, backtestGapBars, backtestGapBars*barMs)
			}
		}
	}
}

// TestReentryCooldownEnvOverride env 必须能覆盖(便于将来回测验证新值后再调)。
func TestReentryCooldownEnvOverride(t *testing.T) {
	t.Setenv("WIN_REENTRY_CD_MIN", "45")
	t.Setenv("LOSS_REENTRY_CD_MIN", "90")
	t.Setenv("LONG_REENTRY_CD_H", "8")

	if got := reentryCooldownMin(0.01, "sell"); got != 45*time.Minute {
		t.Errorf("WIN_REENTRY_CD_MIN 覆盖失效: got %v want 45m", got)
	}
	if got := reentryCooldownMin(-0.01, "sell"); got != 90*time.Minute {
		t.Errorf("LOSS_REENTRY_CD_MIN 覆盖失效: got %v want 90m", got)
	}
	if got := reentryCooldownMin(-0.01, "buy"); got != 8*time.Hour {
		t.Errorf("LONG_REENTRY_CD_H 覆盖失效: got %v want 8h", got)
	}
}

// TestReentryCooldownNoMoreFlicker 防止回退到"几分钟就能重开"的闪进闪出行为。
//
//	任何场景下重开冷却都不得短于 10 分钟 —— 实盘 APR 在 3 分钟冷却下
//	一天重开 6 次, 是亏损加剧的直接原因。
func TestReentryCooldownNoMoreFlicker(t *testing.T) {
	const floor = 10 * time.Minute
	for _, pnl := range []float64{0.05, 0.001, 0, -0.001, -0.05} {
		for _, side := range []string{"buy", "sell"} {
			if d := reentryCooldownMin(pnl, side); d < floor {
				t.Errorf("pnl=%.4f side=%s: 冷却 %v 短于 %v(闪进闪出风险)", pnl, side, d, floor)
			}
		}
	}
}
