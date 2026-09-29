package lgb_long_r12

import "testing"

// [2026-09-29] record 必须只记样本不判门, 且实盘/灌门共用同一缓冲.
func TestRecordFillsBuffer(t *testing.T) {
	g := &perCoinGate{}
	for i := 0; i < gateWindowBars-1; i++ {
		g.record(float64(i))
	}
	if len(g.buf) != gateWindowBars-1 {
		t.Fatalf("record 后缓冲=%d, want %d", len(g.buf), gateWindowBars-1)
	}
	g.record(999)
	if len(g.buf) != gateWindowBars {
		t.Fatalf("缓冲未满: %d, want %d", len(g.buf), gateWindowBars)
	}
	// 环形覆盖: 再写一个, 长度不变
	g.record(1000)
	if len(g.buf) != gateWindowBars {
		t.Fatalf("环形覆盖后长度变了: %d", len(g.buf))
	}
}

// 历史不足 gateWindowBars 时 observe 必须返回 false(预热期不开门), 灌满后按分位判.
func TestObserveWarmupThenGate(t *testing.T) {
	g := &perCoinGate{}
	for i := 0; i < gateWindowBars; i++ {
		if g.observe(float64(i)) {
			t.Fatalf("预热期 observe 第%d个样本不应过门", i)
		}
	}
	// 此刻 buf 已满 300 个(0..299, 第300次调用入缓冲时n=299仍走预热分支)
	// observe(p) 用满窗历史判: p=1000 远超历史最大值 → 应过门(99分位)
	if !g.observe(1000) {
		t.Fatalf("满样本后 p=1000 应过 99 分位门")
	}
	// p=0 远低于历史分位 → 不应过门
	if g.observe(0) {
		t.Fatalf("p=0 不应过 99 分位门")
	}
}
