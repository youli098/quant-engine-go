package trade

import "testing"

// [2026-11-29 P3-3] TrackExtremes 首值起算: 全程浮亏的单「最高」不再恒 0.00%。
//
//	旧实现 HighestPnl 初值 0 → 一笔从头亏到尾的单面板/日志显示「最高 0.00%」,
//	被误读成「曾经打平过」。现在首个观测值即真峰值, 会如实显示负值。
func TestTrackExtremes_NeverPositiveKeepsRealPeak(t *testing.T) {
	p := &Position{}
	TrackExtremes(p, -3.0)
	if p.HighestPnl != -3.0 {
		t.Fatalf("全程浮亏的单最高峰值必须是 -3.0(而不是 0), got %v", p.HighestPnl)
	}
	TrackExtremes(p, -5.0)
	if p.HighestPnl != -3.0 {
		t.Fatalf("峰值不许回退, got %v", p.HighestPnl)
	}
	TrackExtremes(p, -1.2)
	if p.HighestPnl != -1.2 {
		t.Fatalf("反弹到 -1.2 应成为新峰值, got %v", p.HighestPnl)
	}
	// 0 语义保持: 从没浮亏过的单 LowestPnl 恒 0
	if p.LowestPnl != -5.0 {
		t.Fatalf("最大浮亏应为 -5.0, got %v", p.LowestPnl)
	}
}

// [2026-11-29 P3-3] 恢复仓/手动仓的 HighestPnl 由 LoadHighestPnl 从 pos_stops 读回,
// 首个 TrackExtremes 不许覆盖它 —— 覆盖会让重启丢峰值, 进而让 TRAIL 峰值交叉校验误报。
func TestTrackExtremes_RestoredHighestNotOverwritten(t *testing.T) {
	p := &Position{HighestPnl: 7.5, ExtremesInit: false} // 模拟从 pos_stops 恢复
	TrackExtremes(p, 1.0)
	if p.HighestPnl != 7.5 {
		t.Fatalf("恢复来的峰值 7.5 不许被首个观测值覆盖, got %v", p.HighestPnl)
	}
	if !p.ExtremesInit {
		t.Fatal("首调用后 ExtremesInit 必须置位")
	}
	TrackExtremes(p, 8.1)
	if p.HighestPnl != 8.1 {
		t.Fatalf("真创新高必须更新, got %v", p.HighestPnl)
	}
}

// [2026-11-29 P3-2] 峰值的两份记录必须同口径: trailPeakPct 反推值 与
// TrackExtremes 逐 tick 记录的 HighestPnl, 都是「开仓价口径的峰值浮盈%」。
// 这条断言是 engine/trail.go 里 P3-2 交叉校验的前置条件 —— 口径一旦分叉,
// 交叉校验会每 tick 误报, 或者反过来永远报不出来。
func TestPeakRecordsSameRuler(t *testing.T) {
	const entry = 0.63160
	const best = 0.61000 // 空单最优价(最低)
	want := (entry - best) / entry * 100
	p := &Position{Side: "sell", EntryPrice: entry}
	TrackExtremes(p, (1-best/entry)*100)
	if diff := p.HighestPnl - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("两份峰值记录口径不一致: TrackExtremes=%.6f vs trailPeakPct 公式=%.6f", p.HighestPnl, want)
	}
}
