package trade

import (
	"testing"
	"time"
)

// TestSyncTradesFromOKX 覆盖三类失真的修复: 漏单补录 / entry_time 回写 / pnl 含费回写。
// 配对口径与 Reconcile 一致(symbol + 平仓时刻最近邻), 永不删除。
func TestSyncTradesFromOKX(t *testing.T) {
	db, err := NewTradeDB(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := time.Date(2026, 9, 29, 12, 0, 0, 0, time.Local)
	// DB 已有两行: ①entry_time 失真+pnl 少记 ②完好行(不应被动)
	if err := db.InsertTrade("AAA-USDT-SWAP", "sell", 1, 2, 1, 1.0, 0.5, "tp", 10, 0.1,
		base.Add(2*time.Hour), "v", "live", "h"); err != nil { // 失真 entry(记成同步时间)
		t.Fatal(err)
	}
	if err := db.InsertTrade("BBB-USDT-SWAP", "buy", 1, 2, 1, 3.0, 0.5, "tp", 10, 0.1,
		base, "v", "live", "h"); err != nil {
		t.Fatal(err)
	}
	now := time.Now() // DB exit_time=写入时刻(现在), OKX uTime 必须落在 MatchTolerance 内才能配对
	okx := []OKXPosition{
		{ // 与①配对: 真 entry=base, 净盈亏 2.2(含费) → 应回写
			InstID: "AAA-USDT-SWAP", Direction: "short", CTime: base, UTime: now,
			RealizedPnl: 2.2, Fee: 0.2, OpenPx: 1, ClosePx: 2, Type: "2",
		},
		{ // 与②配对: 全字段一致 → 不应动
			InstID: "BBB-USDT-SWAP", Direction: "long", CTime: base, UTime: now,
			RealizedPnl: 3.0, Fee: 0.1, OpenPx: 1, ClosePx: 2, Type: "2",
		},
		{ // 漏单: DB 无 → 应补录
			InstID: "CCC-USDT-SWAP", Direction: "short", CTime: base, UTime: now,
			RealizedPnl: -1.5, Fee: 0.3, OpenPx: 5, ClosePx: 6, Type: "3",
		},
	}
	res, err := SyncTradesFromOKX(db, okx, base.Add(-time.Hour), DefaultReconcileOptions(), "live")
	if err != nil {
		t.Fatal(err)
	}
	if res.Inserted != 1 {
		t.Fatalf("补录=%d want 1", res.Inserted)
	}
	if res.Updated != 1 {
		t.Fatalf("回写=%d want 1 (仅失真的①)", res.Updated)
	}
	rows, err := db.LoadTradesForReconcile(base.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("行数=%d want 3 (只增不删)", len(rows))
	}
	for _, r := range rows {
		switch r.Symbol {
		case "AAA-USDT-SWAP":
			if r.PnL != 2.2 {
				t.Fatalf("AAA pnl=%.2f want 2.2 (含费真账)", r.PnL)
			}
			if absDur(r.EntryTime.Sub(base)) > time.Second {
				t.Fatalf("AAA entry=%s want 真实开仓 %s", r.EntryTime, base)
			}
		case "BBB-USDT-SWAP":
			if r.PnL != 3.0 || absDur(r.EntryTime.Sub(base)) > time.Second {
				t.Fatalf("BBB 完好行被误改: pnl=%.2f entry=%s", r.PnL, r.EntryTime)
			}
		case "CCC-USDT-SWAP":
			if r.PnL != -1.5 || r.CloseReason != "okx_sync(强平)" {
				t.Fatalf("CCC 补录错: pnl=%.2f reason=%s", r.PnL, r.CloseReason)
			}
		default:
			t.Fatalf("未知行 %s", r.Symbol)
		}
	}
}
