package engine

import "testing"

// TestRiskCutSizeMAGICCase 2026-10-11 MAGIC 实测单回放:
//   5038张 × 价格0.099 × ctVal1 × SL2.6273% × 穿仓1.5 = 最坏$19.66 > 阈值$14.2
//   → 缩仓后最坏亏损 ≤ $14.2, 保证金≈$32.5(承诺口径)。
func TestRiskCutSizeMAGICCase(t *testing.T) {
	perUnit := 0.099 * 1.0 * 2.6273 / 100 * 1.5
	got := riskCutSize(5038, perUnit, 14.2, 1)
	if got >= 5038 {
		t.Fatalf("应缩仓, got=%v", got)
	}
	worst := got * perUnit
	if worst > 14.2+1e-9 {
		t.Errorf("缩仓后最坏$%.2f 仍超阈值$14.2", worst)
	}
	margin := got * 0.099 / 11
	if margin < 30 || margin > 34 {
		t.Errorf("保证金$%.2f 应≈$32.5", margin)
	}
}

// TestRiskCutSizeOnlyCuts 只砍不加 + 向下对齐 + 阈值不动。
func TestRiskCutSizeOnlyCuts(t *testing.T) {
	// 未超阈值: 原样
	if got := riskCutSize(100, 0.1, 20, 1); got != 100 {
		t.Errorf("未超阈值应原样, got=%v", got)
	}
	// 非法输入: 原样(不放大)
	for _, c := range [][3]float64{{0, 0.1, 20}, {100, 0, 20}, {100, 0.1, 0}, {-5, 0.1, 20}} {
		if got := riskCutSize(c[0], c[1], c[2], 1); got != c[0] {
			t.Errorf("非法输入应原样: %v -> %v", c, got)
		}
	}
	// 超阈值: 向下对齐 lotSz(小数 lotSz=股票类 0.01)
	got := riskCutSize(1234.5678, 0.02, 10, 0.01)
	if got > 1234.5678 {
		t.Errorf("不得放大: %v", got)
	}
	if got*0.02 > 10+1e-9 {
		t.Errorf("对齐后仍超阈值: %v", got)
	}
	// lotSz=1 张数取整必须向下
	got2 := riskCutSize(5038, 0.003902, 14.2, 1)
	if got2 != float64(int(got2)) {
		t.Errorf("张数应为整数: %v", got2)
	}
	if got2*0.003902 > 14.2+1e-9 {
		t.Errorf("整数张最坏仍超: %v", got2)
	}
}
