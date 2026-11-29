package trade

import (
	"path/filepath"
	"testing"
	"time"
)

// [2026-11-29 P3-2 根因] 未武装仓的 best 也必须落盘。
//
//	旧实现 SaveTrailState 只在 armed 时写 best, 于是 pos_stops 里永远没有 trail_best
//	(实测 2026-11-29 ARX/PROS/ROBO 三仓全部缺该字段) —— 每次重启 TrailBest 退化成
//	"重启后的最低价", 与已落盘的 highest_pnl 差 2.55pp, 峰值交叉校验每 tick 告警。
func TestSaveTrailState_UnarmedBestPersisted(t *testing.T) {
	dir := t.TempDir()
	db, err := NewTradeDB(filepath.Join(dir, "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := NewExecutor(nil, 4, 0.001, 12, 72, 360, 360, 0)
	e.db = db

	e.SavePosStops("TEST-USDT-SWAP", 1.1, 0.9)          // 先建 SL/TP 记录
	e.SaveTrailState("TEST-USDT-SWAP", 0.59, false, 10) // 未武装也要落 best

	best, armed, armPct, ok := e.LoadTrailState("TEST-USDT-SWAP", time.Time{})
	if !ok {
		t.Fatal("必须能读回")
	}
	if best != 0.59 {
		t.Fatalf("未武装仓的 best 必须落盘, got %v want 0.59", best)
	}
	if armed {
		t.Fatal("未武装不许写 armed=true (ClearTrailArmed 契约不变)")
	}
	if armPct != 10 {
		t.Fatalf("档位必须落盘, got %v", armPct)
	}

	// 武装后 armed 标志才置位, best 继续推进
	e.SaveTrailState("TEST-USDT-SWAP", 0.55, true, 10)
	best, armed, _, ok = e.LoadTrailState("TEST-USDT-SWAP", time.Time{})
	if !ok || best != 0.55 || !armed {
		t.Fatalf("武装后应为 best=0.55 armed=true, got ok=%v best=%v armed=%v", ok, best, armed)
	}

	// best 单调由 trailStep 的 P1-7 单调守卫负责(它才知道 side), 本层不知道方向
	// 故不重复设防; 这里只钉「写入与读回一致」。
	e.SaveTrailState("TEST-USDT-SWAP", 0.61, true, 10)
	best, _, _, _ = e.LoadTrailState("TEST-USDT-SWAP", time.Time{})
	if best != 0.61 {
		t.Fatalf("落盘/读回必须一致, got %v want 0.61", best)
	}
}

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
