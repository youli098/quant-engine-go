package trade

import (
	"math"
	"testing"
)

// ---------------------------------------------------------------------------
// 1-4 亏损延长判定：坏数据不能假装盈利
// ---------------------------------------------------------------------------

func TestShouldExtendLoss_正常值(t *testing.T) {
	cases := []struct {
		name    string
		extMult float64
		pnlPct  float64
		want    bool
	}{
		{"功能关闭时不延长", 0, -5.0, false},
		{"浮亏延长", 2, -5.0, true},
		{"浮盈未达3%延长", 2, 2.9, true},
		{"浮盈刚好3%落袋", 2, 3.0, false},
		{"浮盈超3%落袋", 2, 5.0, false},
	}
	for _, c := range cases {
		if got := shouldExtendLoss(c.extMult, c.pnlPct); got != c.want {
			t.Fatalf("%s: 期望 %v，实际 %v", c.name, c.want, got)
		}
	}
}

// TestShouldExtendLoss_NaN与Inf
//
// 入场价为 0 时 pnlPct = px/0 = +Inf（多单）或 -Inf（空单）；
// 更坏的情况是 0/0 得 NaN。这三种都不能被当成"已盈利 ≥3%"。
func TestShouldExtendLoss_NaN与Inf(t *testing.T) {
	if shouldExtendLoss(2, math.NaN()) != true {
		t.Fatal("NaN 必须按'未达落袋线'延长，不能假装已盈利≥3%")
	}
	if shouldExtendLoss(2, math.Inf(-1)) != true {
		t.Fatal("-Inf(空单入场价0) 必须按浮亏延长")
	}
	if shouldExtendLoss(2, math.Inf(1)) != false {
		t.Fatal("+Inf(多单入场价0) 必须按达线落袋")
	}
}

// ---------------------------------------------------------------------------
// [2026-11-03] 超时亏损续期: 默认倍数 + 作用范围(只认 lr_short 资格)
// ---------------------------------------------------------------------------

// TestDefaultLossExtX_Pinned 钉住参数: 改它必须同时改本测试与回测结论。
// X=2 → lr_short hold_max 360min × 3 = 1080min(18h)。
// 回测: 关闭 3403笔/+0.630%/MDD-47.1% → X=2 3237笔/+0.710%/MDD-41.6%(配对 t=3.4, 独立实现 t=4.0)。
// X≥4 时全期 MDD 崩到 -51.8%, 所以上限必须 ≤24h 且本常量不得 >3。
func TestDefaultLossExtX_Pinned(t *testing.T) {
	if defaultLossExtX != 0.0 {
		t.Fatalf("默认续期倍数被改动: 期望 0.0(2026-11-05 关闭), 实际 %v —— 改参数前先重跑回测并更新 defaultLossExtX 的注释", defaultLossExtX)
	}
	if defaultLossExtX > 3.0 {
		t.Fatalf("续期倍数 %v > 3 会把上限推到 24h 以上(X=4 实测全期MDD -51.8%%)", defaultLossExtX)
	}
	if got := int(360 * (1 + defaultLossExtX)); got != 360 {
		t.Fatalf("关闭后续期上限应等于 hold_max 360min, 实际 %d", got)
	}
	if shouldExtendLoss(defaultLossExtX, -10.0) {
		t.Fatal("默认倍数 0 必须彻底关闭续期")
	}
}

// TestShouldExtendLossFor_作用范围
// 未被回测过的腿(extreme_dip_long 780min / funding_short / 恢复仓 / 手动仓)
// 的 LossExtend 恒为 false —— 无论浮亏多少都不得续期, 否则它们的出场行为会被静默改掉。
func TestShouldExtendLossFor_作用范围(t *testing.T) {
	if shouldExtendLossFor(false, 2, -10.0) {
		t.Fatal("无资格仓位(extreme_dip_long/funding_short/恢复仓)不得续期")
	}
	if shouldExtendLossFor(false, 2, 2.9) {
		t.Fatal("无资格仓位即便浮盈<3%也不得续期")
	}
	if !shouldExtendLossFor(true, 2, -10.0) {
		t.Fatal("lr_short 浮亏必须续期")
	}
	if !shouldExtendLossFor(true, 2, 2.9) {
		t.Fatal("lr_short 浮盈<3%必须续期")
	}
	if shouldExtendLossFor(true, 2, 3.0) {
		t.Fatal("浮盈刚好 3% 必须落袋")
	}
	if shouldExtendLossFor(true, 0, -10.0) {
		t.Fatal("LOSS_EXT_X=0 必须彻底关闭续期")
	}
}
