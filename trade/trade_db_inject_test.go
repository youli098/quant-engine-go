package trade

import (
	"path/filepath"
	"testing"
	"time"
)

// TestStatsFilterSQLInjection [审计#6] account 过滤必须参数化:
//  1. 注入串不能改变结果集 / 不能造成语法错
//  2. 合法 account 过滤正确
func TestStatsFilterSQLInjection(t *testing.T) {
	dir := t.TempDir()
	db, err := NewTradeDB(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	must := func(e error) {
		if e != nil {
			t.Fatal(e)
		}
	}
	must(db.InsertTrade("A", "buy", 1, 1.02, 1, 2, 2, "x", 5, 0, now, "v1", "live", "h1"))
	must(db.InsertTrade("B", "buy", 1, 1.01, 1, 1, 1, "x", 5, 0, now, "v1", "live", "h1"))
	must(db.InsertTrade("C", "sell", 1, 1.01, 1, -1, -1, "x", 5, 0, now, "v1", "demo", "h1"))
	// pending: exit_price=0 应被过滤
	must(db.InsertTrade("E", "buy", 1, 0, 1, 0, 0, "PENDING_RECONCILE", 5, 0, now, "v1", "live", "h1"))

	// 注入串: 若字符串拼接会变成 account = 'x' OR '1'='1' → 全表放行
	inj := "x' OR '1'='1"
	total, _, _, _, err := db.GetTradeStats(inj)
	if err != nil {
		t.Fatalf("injection account must not cause SQL error: %v", err)
	}
	if total != 0 {
		t.Fatalf("injection account returned %d rows, want 0 (parameterized)", total)
	}

	adv, err := db.GetAdvancedStats(inj)
	if err != nil {
		t.Fatalf("GetAdvancedStats injection: %v", err)
	}
	if adv["total"].(int) != 0 {
		t.Fatalf("adv injection total=%v want 0", adv["total"])
	}

	trades, err := db.GetRecentTrades(10, inj)
	if err != nil {
		t.Fatalf("GetRecentTrades injection: %v", err)
	}
	if len(trades) != 0 {
		t.Fatalf("GetRecentTrades injection got %d rows, want 0", len(trades))
	}

	// 合法过滤: live 已平仓 A(+2) B(+1) → 2/2/0; C 在 demo; E exit_price=0 被滤
	totalLive, wins, losses, _, err := db.GetTradeStats("live")
	if err != nil {
		t.Fatal(err)
	}
	if totalLive != 2 || wins != 2 || losses != 0 {
		t.Fatalf("live stats=%d/%d/%d want 2/2/0", totalLive, wins, losses)
	}
	totalDemo, _, _, _, err := db.GetTradeStats("demo")
	if err != nil {
		t.Fatal(err)
	}
	if totalDemo != 1 {
		t.Fatalf("demo total=%d want 1", totalDemo)
	}

	// GetRecentTrades 带 LIMIT 参数与 account 参数共存
	rt, err := db.GetRecentTrades(1, "live")
	if err != nil {
		t.Fatal(err)
	}
	if len(rt) != 1 {
		t.Fatalf("recent live limit=1 got %d", len(rt))
	}
}

// TestInsertTradeColumnOrder [审计附带] is_system 与 cfg_hash 列序不可错位:
// VALUES 最后两列是 (is_system, cfg_hash)，传参曾写成 (cfgHash, 1) 导致串列。
func TestInsertTradeColumnOrder(t *testing.T) {
	dir := t.TempDir()
	db, err := NewTradeDB(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	if err := db.InsertTrade("A", "buy", 1, 1.02, 1, 2, 2, "x", 5, 0, now, "v1", "live", "HASH123"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.db.Query(`SELECT is_system, cfg_hash FROM trades WHERE symbol='A'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("no row")
	}
	var isSystem int
	var cfgHash string
	if err := rows.Scan(&isSystem, &cfgHash); err != nil {
		t.Fatal(err)
	}
	if isSystem != 1 {
		t.Fatalf("is_system=%v want 1", isSystem)
	}
	if cfgHash != "HASH123" {
		t.Fatalf("cfg_hash=%q want HASH123", cfgHash)
	}
}
