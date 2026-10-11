package okx

import "testing"

// TestSelectMMR_分层与保守方向 [2026-10-11 P0] 三个语义钉死:
//   ① 按张数取对应档 ② 未知张数取最高档(旧bug: 取 tiers[0]=最小档 → 强平距高估40%)
//   ③ 空表兜底 0.06(保守), 严禁 0.02(激进方向, 低于真实维持率2-6%)
func TestSelectMMR_分层与保守方向(t *testing.T) {
	tiers := []mmrTier{
		{MinSz: 0, MaxSz: 100, MMR: 0.02},
		{MinSz: 100, MaxSz: 2000, MMR: 0.04},
		{MinSz: 2000, MaxSz: 0, MMR: 0.06},
	}
	if got := selectMMR(tiers, 50); got != 0.02 {
		t.Fatalf("小张数应第1档: got=%v", got)
	}
	if got := selectMMR(tiers, 1500); got != 0.04 {
		t.Fatalf("中张数应第2档: got=%v", got)
	}
	if got := selectMMR(tiers, 5000); got != 0.06 {
		t.Fatalf("大张数应第3档: got=%v", got)
	}
	// 未知张数(sz<=0): 必须最高档 = 最短强平距 = 最保守
	if got := selectMMR(tiers, 0); got != 0.06 {
		t.Fatalf("未知张数必须取最高档保守值: got=%v (旧bug返回0.02)", got)
	}
	// 空表: 0.06 保守兜底
	if got := selectMMR(nil, 100); got != 0.06 {
		t.Fatalf("空表兜底应0.06: got=%v", got)
	}
}
