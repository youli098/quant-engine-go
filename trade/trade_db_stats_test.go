package trade

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestTradeDBAccountFilterAndPF [2026-09-16] 验收本次修复:
//  1. account 过滤: live/demo 不再混算
//  2. profit_factor = SUM(win)/-SUM(loss) (标准 PF), 非 payoff ratio
func TestTradeDBAccountFilterAndPF(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "t.db")
	db, err := NewTradeDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	// live: 2 win (+2, +1) 1 loss (-1) → PF = 3/1 = 3.0, payoff = 1.5/1 = 1.5
	must := func(e error) {
		if e != nil {
			t.Fatal(e)
		}
	}
	must(db.InsertTrade("A", "buy", 1, 1.02, 1, 2, 2, "x", 5, 0, now, "v1", "live", "h1"))
	must(db.InsertTrade("B", "buy", 1, 1.01, 1, 1, 1, "x", 5, 0, now, "v1", "live", "h1"))
	must(db.InsertTrade("C", "sell", 1, 1.01, 1, -1, -1, "x", 5, 0, now, "v1", "live", "h1"))
	// demo: 1 loss → 若混算会污染 live PF
	must(db.InsertTrade("D", "buy", 1, 0.9, 1, -10, -10, "x", 5, 0, now, "v1", "demo", "h1"))
	// pending: exit_price=0 应被排除
	must(db.InsertTrade("E", "buy", 1, 0, 1, 0, 0, "PENDING_RECONCILE", 5, 0, now, "v1", "live", "h1"))

	total, wins, losses, pnl, err := db.GetTradeStats("live")
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || wins != 2 || losses != 1 {
		t.Fatalf("live stats total=%d wins=%d losses=%d, want 3/2/1", total, wins, losses)
	}
	if math.Abs(pnl-2.0) > 1e-9 {
		t.Fatalf("live pnl=%v want 2", pnl)
	}

	totalD, _, _, pnlD, _ := db.GetTradeStats("demo")
	if totalD != 1 || math.Abs(pnlD+10) > 1e-9 {
		t.Fatalf("demo stats total=%d pnl=%v, want 1 / -10", totalD, pnlD)
	}

	adv, err := db.GetAdvancedStats("live")
	if err != nil {
		t.Fatal(err)
	}
	pf, ok := adv["profit_factor"].(float64)
	if !ok {
		t.Fatalf("profit_factor type %T", adv["profit_factor"])
	}
	if math.Abs(pf-3.0) > 1e-9 {
		t.Fatalf("live PF=%v want 3.0 (standard sum-win/sum-loss)", pf)
	}
	payoff, _ := adv["payoff_ratio"].(float64)
	if math.Abs(payoff-1.5) > 1e-9 {
		t.Fatalf("payoff=%v want 1.5", payoff)
	}

	advAll, _ := db.GetAdvancedStats("")
	if advAll["total"].(int) != 4 {
		t.Fatalf("all total=%v want 4", advAll["total"])
	}
	_ = os.Remove(dbPath)
}
