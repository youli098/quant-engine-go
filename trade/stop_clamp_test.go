package trade

import "testing"

// [2026-10-21 IRYS事故] 高ATR币 TP>100% → TP价≤0 → 单腿trigger(OKX拒51205) → 裸奔被看门狗强平。
// 回归钉: 空单TP价必须可挂单(>0 且 ≥1%入场价); 正常几何与999标记不受影响。
func TestCalcStopsRef_TP价可挂单(t *testing.T) {
	// IRYS 实况: 价0.01544 空 SL8% TP127.06% (ATR=3.53%×36)
	sl, tp := calcStopsRef(0.01544, 0, "sell", 8, 127.06)
	if tp <= 0 {
		t.Fatalf("空单TP价必须>0, got %v", tp)
	}
	if tp < 0.01544*0.01 {
		t.Fatalf("空单TP价应钳到≥1%%入场价, got %v", tp)
	}
	if sl <= 0.01544 {
		t.Fatalf("空单SL应在上方, got %v", sl)
	}
	// 正常几何不受影响(DOOD 案例 TP=63.78%)
	_, tp2 := calcStopsRef(0.002336, 0, "sell", 8, 63.78)
	want := 0.002336 - 0.002336*63.78/100
	if diff := tp2/want - 1; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("正常TP几何被改动: got %v want %v", tp2, want)
	}
	// 999 显式"不挂止盈"标记保留
	_, tp3 := calcStopsRef(1.0, 0, "sell", 8, 999)
	if tp3 != 0 {
		t.Fatalf("999 应返回0(不挂止盈标记), got %v", tp3)
	}
	// 多单几何不变
	sl4, tp4 := calcStopsRef(100.0, 0, "buy", 8, 24)
	if sl4 != 92.0 || tp4 != 124.0 {
		t.Fatalf("多单几何被改动: sl=%v tp=%v", sl4, tp4)
	}
	// 多单 tpPct>100 不再吐0(原会走trigger死路): 照常算价
	_, tp5 := calcStopsRef(100.0, 0, "buy", 8, 127.06)
	if tp5 <= 100.0 {
		t.Fatalf("多单大TP应在上方, got %v", tp5)
	}
}

// placeholderTP 极远占位TP: 空=1%价 / 多=2×价 (语义=不挂止盈, 出场由SL/超时接管)。
func TestPlaceholderTP(t *testing.T) {
	if got := placeholderTP("sell", 0.01544); got != 0.01544*0.01 {
		t.Fatalf("空占位TP应=1%%价, got %v", got)
	}
	if got := placeholderTP("buy", 100.0); got != 199.0 {
		t.Fatalf("多占位TP应=1.99×价, got %v", got)
	}
}
