package trade

import (
	"path/filepath"
	"testing"
	"time"

	"quant-engine/okx"
)

// [2026-09-28 entry_time 修复回归] SyncFromOKX 恢复的仓位 EntryTime 曾被记成同步时刻,
// trades.db 的 entry_time 因此是重启/同步时间 (KIOXIA/ONE/GRAM/GRT 实测差 3~6.5 小时)。
func TestPickEntryFillTime_同步恢复取同步前最晚入场成交(t *testing.T) {
	anchor := time.Date(2026, 9, 28, 22, 38, 0, 0, time.Local)
	fills := []okx.Fill{
		{Symbol: "X-USDT-SWAP", Side: "buy", Price: 1.0, Timestamp: anchor.Add(-6 * time.Hour).UnixMilli()},   // 上一轮开仓
		{Symbol: "X-USDT-SWAP", Side: "buy", Price: 1.0, Timestamp: anchor.Add(-10 * time.Minute).UnixMilli()}, // 本仓首笔
		{Symbol: "X-USDT-SWAP", Side: "buy", Price: 1.0, Timestamp: anchor.Add(-9 * time.Minute).UnixMilli()},  // 本仓部分成交末笔
		{Symbol: "X-USDT-SWAP", Side: "sell", Price: 1.1, Timestamp: anchor.Add(-5 * time.Minute).UnixMilli()}, // 平仓成交 ≠ 入场
	}
	got, ok := pickEntryFillTime(fills, "X-USDT-SWAP", "buy", 1.0, anchor, true)
	if !ok {
		t.Fatal("应能从 fills 反推出开仓时刻")
	}
	want := anchor.Add(-9 * time.Minute)
	if !got.Equal(want) {
		t.Fatalf("approx 模式应取同步前最晚一笔入场成交: want %s got %s", want, got)
	}
}

func TestPickEntryFillTime_挂单模式取挂单后最早入场成交(t *testing.T) {
	anchor := time.Date(2026, 9, 28, 16, 19, 0, 0, time.Local) // [开仓] 日志=挂单时刻
	fills := []okx.Fill{
		{Symbol: "Y-USDT-SWAP", Side: "buy", Price: 1.0, Timestamp: anchor.Add(-2 * time.Hour).UnixMilli()}, // 上一轮
		{Symbol: "Y-USDT-SWAP", Side: "buy", Price: 1.0, Timestamp: anchor.Add(80 * time.Second).UnixMilli()},
		{Symbol: "Y-USDT-SWAP", Side: "buy", Price: 1.0, Timestamp: anchor.Add(90 * time.Second).UnixMilli()},
	}
	got, ok := pickEntryFillTime(fills, "Y-USDT-SWAP", "buy", 1.0, anchor, false)
	if !ok {
		t.Fatal("应能从 fills 反推出开仓时刻")
	}
	want := anchor.Add(80 * time.Second)
	if !got.Equal(want) {
		t.Fatalf("挂单模式应取挂单后最早一笔入场成交: want %s got %s", want, got)
	}
}

func TestPickEntryFillTime_价格偏离过滤上一轮成交(t *testing.T) {
	anchor := time.Now()
	fills := []okx.Fill{
		// 入场均价 1.0, 但这笔成交价 0.5(上一轮同向开仓) → 必须被过滤
		{Symbol: "Z-USDT-SWAP", Side: "buy", Price: 0.5, Timestamp: anchor.Add(-30 * time.Minute).UnixMilli()},
	}
	if _, ok := pickEntryFillTime(fills, "Z-USDT-SWAP", "buy", 1.0, anchor, true); ok {
		t.Fatal("偏离入场均价>5% 的成交不应被当作本仓入场")
	}
}

// [2026-09-28 记账漏洞回归] 去重指纹不含入价/出价: entry_time 错记为同步时刻后,
// 同一分钟的多笔微止损单(同币同 pnl)指纹完全相同 → 后到的合法成交被当重复跳过,
// trades.db 整笔丢失 (09-28 APP×4/BX×5 实测)。修后不同成交必须都落库。
func TestRecordTrade_同分钟同盈亏不同成交不被去重吞掉(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	e.SetDB(db)
	base := time.Date(2026, 9, 28, 22, 38, 10, 0, time.Local)
	mk := func(entryPx, exitPx float64) *Position {
		return &Position{Symbol: "BX-USDT-SWAP", Side: "buy", EntryPrice: entryPx, Size: 1,
			EntryTime: base, Leverage: 10, CtVal: 1}
	}
	// 两笔真实成交: 同币/同方向/同一分钟/同盈亏, 但入价出价不同
	e.recordTrade(mk(1.00, 0.989), 0.989, -0.011, "微止损")
	e.recordTrade(mk(1.02, 1.00878), 1.00878, -0.011, "微止损")
	total, _, _, _, err := db.GetTradeStats("")
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("两笔不同成交都必须落库, 实际 %d 行", total)
	}
	// 同一笔成交重复记账(双路径竞态)仍要被去重
	e.recordTrade(mk(1.00, 0.989), 0.989, -0.011, "微止损(重复路径)")
	total, _, _, _, err = db.GetTradeStats("")
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("同笔成交重复记账应被去重, 实际 %d 行", total)
	}
}

// [2026-09-28 记账漏洞回归] 成交价未知的平仓必须写 PENDING_RECONCILE 占位行(exit_price=0),
// 不许零写库; 且占位行不进统计(exit_price>0 过滤)。
func TestRecordPending_成交价未知留占位行不进统计(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	e.SetDB(db)
	pos := &Position{Symbol: "GRT-USDT-SWAP", Side: "sell", EntryPrice: 0.03554, Size: 1,
		EntryTime: time.Now(), Leverage: 10, CtVal: 1}
	e.recordPending(pos, "OCO/强平(51023,成交价未知)")
	total, _, _, _, err := db.GetTradeStats("")
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 {
		t.Fatalf("PENDING 占位行不应进统计, 实际 %d 行", total)
	}
	rows, err := db.GetRecentTrades(10, "")
	if err != nil {
		t.Fatal(err)
	}
	// GetRecentTrades 也走 exit_price>0 过滤 → 0 行; 直接查库确认占位行存在
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM trades WHERE close_reason='PENDING_RECONCILE'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("应有 1 条 PENDING_RECONCILE 占位行, 实际 %d (rows=%d)", n, len(rows))
	}
}
