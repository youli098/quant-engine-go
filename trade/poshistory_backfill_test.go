package trade

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"quant-engine/okx"
)

// [2026-11-21 P0] PENDING_RECONCILE 补价链路测试。
// 事故原型：11-21 AT/DATA/SAPIEN 三笔平仓后 1-2 秒查 fills 为空 → exit_price=0 落库，
// 当日统计少算 9.17U（28%）。修复=positions-history 按 openAvgPx 锚定补价。

func mkHist(inst string, openPx, closePx, pnl float64, uTime time.Time) okx.PosHistory {
	return okx.PosHistory{
		InstID: inst, Direction: "short", OpenAvgPx: openPx, CloseAvgPx: closePx,
		RealizedPnl: pnl, UTimeMs: uTime.UnixMilli(),
	}
}

// TestPickPosHistoryMatch_按开仓价锚定 同一币多个仓, 用 openAvgPx 切开（SAPIEN 当日两仓）。
func TestPickPosHistoryMatch_按开仓价锚定(t *testing.T) {
	base := time.Date(2026, 11, 21, 12, 0, 0, 0, time.Local)
	hist := []okx.PosHistory{
		mkHist("SAPIEN-USDT-SWAP", 0.0427765, 0.0424112, 2.53, base.Add(-62*time.Minute)),
		mkHist("SAPIEN-USDT-SWAP", 0.04224, 0.0418035, 3.375, base.Add(8*time.Minute)),
	}
	pos := &Position{Symbol: "SAPIEN-USDT-SWAP", Side: "sell", EntryPrice: 0.04224,
		EntryTime: base.Add(5 * time.Minute)}

	h, ok := pickPosHistoryMatch(hist, pos)
	if !ok {
		t.Fatal("应命中 0.04224 那个仓")
	}
	if math.Abs(h.OpenAvgPx-0.04224) > 1e-9 {
		t.Fatalf("锚错仓: 命中 openAvgPx=%.8f", h.OpenAvgPx)
	}
	if math.Abs(h.CloseAvgPx-0.0418035) > 1e-9 {
		t.Fatalf("平仓价错: %.8f", h.CloseAvgPx)
	}
}

// TestPickPosHistoryMatch_容差外拒绝 开仓价差 5% 的别币/别仓不得冒领。
func TestPickPosHistoryMatch_容差外拒绝(t *testing.T) {
	base := time.Now()
	hist := []okx.PosHistory{mkHist("PROS-USDT-SWAP", 0.60, 0.59, 1, base)}
	pos := &Position{Symbol: "PROS-USDT-SWAP", EntryPrice: 0.5788, EntryTime: base.Add(-time.Hour)}
	if _, ok := pickPosHistoryMatch(hist, pos); ok {
		t.Fatalf("开仓价差 %.1f%% 超出 1.5%% 容差, 不得匹配", 100*(0.60-0.5788)/0.5788)
	}
}

// TestPickPosHistoryMatch_平仓早于开仓拒绝 上一轮平仓不能被当成本仓出价。
func TestPickPosHistoryMatch_平仓早于开仓拒绝(t *testing.T) {
	now := time.Now()
	hist := []okx.PosHistory{mkHist("AT-USDT-SWAP", 0.0773, 0.0765, 2.9, now.Add(-2*time.Hour))}
	pos := &Position{Symbol: "AT-USDT-SWAP", EntryPrice: 0.0773097, EntryTime: now.Add(-time.Hour)}
	if _, ok := pickPosHistoryMatch(hist, pos); ok {
		t.Fatal("平仓时刻早于开仓时刻 → 属上一轮, 不得匹配")
	}
}

// TestPickPosHistoryMatch_无入场价不猜 恢复仓 EntryPrice=0 时 fail-closed。
func TestPickPosHistoryMatch_无入场价不猜(t *testing.T) {
	hist := []okx.PosHistory{mkHist("X-USDT-SWAP", 1, 0.9, 1, time.Now())}
	if _, ok := pickPosHistoryMatch(hist, &Position{Symbol: "X-USDT-SWAP"}); ok {
		t.Fatal("无入场价必须拒绝匹配（宁可 PENDING 也不猜）")
	}
	if _, ok := pickPosHistoryMatch(hist, nil); ok {
		t.Fatal("nil pos 必须拒绝")
	}
}

// TestBackfillPendingTrades_端到端 造 PENDING 行 → 用真账回填 → 行不再 PENDING。
func TestBackfillPendingTrades_端到端(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("建库: %v", err)
	}
	defer db.Close()
	// [2026-11-23 修时间炸弹] 原用固定日期(2026-11-21)+time.Now()-48h 窗口, 11-23 11:05 后
	// 脏行落出窗口 → PENDING 计数恒 0 用例恒败。改相对时刻, 语义不变(脏行 exit 仍早于 entry)。
	entry := time.Now().Add(-55 * time.Minute).Truncate(time.Second)
	// 引擎实际写出的脏行: 出价 0 / 盈亏 0 / exit_time 被写成上一笔(早于 entry 60 分钟)
	if err := db.InsertTrade("SAPIEN-USDT-SWAP", "sell", 0.04224, 0, 829, 0, 0,
		"PENDING_RECONCILE", 4, 0.0005, entry, "test", "live", "cfg",
		entry.Add(-60*time.Minute)); err != nil {
		t.Fatalf("插 PENDING: %v", err)
	}
	n, err := db.CountPendingTrades(time.Now().Add(-48 * time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("PENDING 计数=%d err=%v", n, err)
	}

	hist := []OKXPosition{{
		InstID: "SAPIEN-USDT-SWAP", Direction: "short", Type: "2",
		OpenPx: 0.04224, ClosePx: 0.0418035, RealizedPnl: 3.375,
		CTime: entry, UTime: entry.Add(3 * time.Minute),
	}}
	fixed, unmatched, detail := BackfillPendingTrades(db, hist, time.Now().Add(-48*time.Hour))
	if fixed != 1 || unmatched != 0 {
		t.Fatalf("回填 fixed=%d unmatched=%d detail=%v", fixed, unmatched, detail)
	}

	left, _ := db.CountPendingTrades(time.Now().Add(-48 * time.Hour))
	if left != 0 {
		t.Fatalf("回填后仍有 %d 行 PENDING", left)
	}
	rows, err := db.LoadTradesForReconcile(time.Now().Add(-48*time.Hour), "live")
	if err != nil || len(rows) != 1 {
		t.Fatalf("读回 rows=%d err=%v", len(rows), err)
	}
	r := rows[0]
	if math.Abs(r.ExitPrice-0.0418035) > 1e-9 {
		t.Fatalf("exit_price 未回填: %.8f", r.ExitPrice)
	}
	if math.Abs(r.PnL-3.375) > 1e-6 {
		t.Fatalf("pnl 未回填: %.6f", r.PnL)
	}
	if r.CloseReason != "backfill(pos-history)" {
		t.Fatalf("close_reason 未改: %q", r.CloseReason)
	}
	// pnl_pct 按开/平价重推（做空=跌了才算赚）
	wantPct := (0.04224 - 0.0418035) / 0.04224 * 100
	if math.Abs(r.PnlPct-wantPct) > 1e-6 {
		t.Fatalf("pnl_pct=%.6f 期望 %.6f", r.PnlPct, wantPct)
	}
}

// TestBackfillPendingTrades_不重复分配 一条真账不能同时补两行（否则第二行拿到假价）。
func TestBackfillPendingTrades_不重复分配(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("建库: %v", err)
	}
	defer db.Close()
	entry := time.Now().Add(-2 * time.Hour).Truncate(time.Second) // [2026-11-23] 同上, 固定日期会随 48h 窗口失效
	for i := 0; i < 2; i++ {
		// 唯一指纹含 entry_time → 两行必须错开, 否则第二条会被 INSERT OR IGNORE 吞掉
		_ = db.InsertTrade("DATA-USDT-SWAP", "sell", 0.0795781, 0, 444, 0, 0,
			"PENDING_RECONCILE", 4, 0.0005, entry.Add(time.Duration(i)*time.Minute), "test", "live", "cfg",
			entry.Add(time.Hour+time.Duration(i)*time.Minute))
	}
	hist := []OKXPosition{{
		InstID: "DATA-USDT-SWAP", Direction: "short", OpenPx: 0.0795781, ClosePx: 0.0788582,
		RealizedPnl: 2.8448, CTime: entry, UTime: entry.Add(time.Hour),
	}}
	fixed, unmatched, _ := BackfillPendingTrades(db, hist, time.Now().Add(-48*time.Hour))
	if fixed != 1 || unmatched != 1 {
		t.Fatalf("应只回填 1 行、另 1 行未匹配: fixed=%d unmatched=%d", fixed, unmatched)
	}
}
// TestNormalizePos_OKX原始字段 回归 2026-11-21 漏账根因:
// OKX /account/positions-history 的平仓均价字段叫 closeAvgPx, 旧实现只认 closePx/close_px
// → ClosePx 恒 0 → 24h 对账永远修不好 PENDING 行的 exit_price, 且配对全算"多单"。
func TestNormalizePos_OKX原始字段(t *testing.T) {
	now := time.Now()
	m := map[string]interface{}{
		"instId":      "SAPIEN-USDT-SWAP",
		"posSide":     "short",
		"type":        "2",
		"openAvgPx":   "0.04224",
		"closeAvgPx":  "0.0418035",
		"realizedPnl": "3.375",
		"fee":         "-0.2433",
		"cTime":       float64(now.Add(-3 * time.Minute).UnixMilli()),
		"uTime":       float64(now.UnixMilli()),
	}
	p, ok := normalizePos(m)
	if !ok {
		t.Fatal("解析失败")
	}
	if p.OpenPx <= 0 {
		t.Fatalf("OpenPx=0 —— openAvgPx 未解析")
	}
	if p.ClosePx <= 0 {
		t.Fatalf("ClosePx=0 —— closeAvgPx 未解析（这正是 11-21 三笔漏账的根因）")
	}
	if math.Abs(p.ClosePx-0.0418035) > 1e-9 {
		t.Fatalf("ClosePx=%.8f 期望 0.0418035", p.ClosePx)
	}
	if p.Direction != "short" {
		t.Fatalf("Direction=%q 期望 short（posSide 兜底）", p.Direction)
	}
	if math.Abs(p.RealizedPnl-3.375) > 1e-9 {
		t.Fatalf("RealizedPnl=%.6f", p.RealizedPnl)
	}
}
