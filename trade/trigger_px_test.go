package trade

import "testing"

// P0-2: 保护触发价必须远离市价，且距离 ≥ max(3*tickSz, px*0.05%)。
// 市价 73.68 tick 0.1 → minDist = max(0.3, 0.0368) = 0.3

func TestAlignTriggerAway_空单SL在上必须Ceil且过minDist(t *testing.T) {
	got := alignTriggerAway(73.70, 73.68, 0.1, true)
	if got <= 73.68 {
		t.Fatalf("空单SL %v 必须 > 市价 73.68", got)
	}
	if got-73.68 < 0.3-1e-9 {
		t.Fatalf("距离 %.4f < minDist 0.3, got=%v", got-73.68, got)
	}
	// Ceil(73.70)=73.70 不足 minDist → 抬到 Ceil(73.98)=74.0
	if got != 74.0 {
		t.Fatalf("期望 74.0, 得 %v", got)
	}
}

func TestAlignTriggerAway_多单SL在下必须Floor且过minDist(t *testing.T) {
	got := alignTriggerAway(73.60, 73.68, 0.1, false)
	if got >= 73.68 {
		t.Fatalf("多单SL %v 必须 < 市价 73.68", got)
	}
	if 73.68-got < 0.3-1e-9 {
		t.Fatalf("距离 %.4f < minDist 0.3", 73.68-got)
	}
	if got != 73.3 {
		t.Fatalf("期望 73.3, 得 %v", got)
	}
}

func TestAlignTriggerAway_已足够远则只对齐tick(t *testing.T) {
	// 目标 72.0，Floor 到 tick=0.1 → 72.0，距市价 1.68 > 0.3，不抬
	got := alignTriggerAway(72.0, 73.68, 0.1, false)
	if got != 72.0 {
		t.Fatalf("期望 72.0, 得 %v", got)
	}
	// 目标 75.0 Ceil → 75.0
	got = alignTriggerAway(75.0, 73.68, 0.1, true)
	if got != 75.0 {
		t.Fatalf("期望 75.0, 得 %v", got)
	}
}

func TestAlignTriggerAway_极小tick用百分比minDist(t *testing.T) {
	px := 0.005
	got := alignTriggerAway(px+1e-9, px, 0.00001, true)
	if got-px < px*0.0005-1e-12 {
		t.Fatalf("minDist 应为 px*0.05%%, gap=%v", got-px)
	}
}
