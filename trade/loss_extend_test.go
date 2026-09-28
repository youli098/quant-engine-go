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
