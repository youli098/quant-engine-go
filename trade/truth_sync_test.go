// trade/truth_sync_test.go — [P0-2/P1-6/P1-7/P2 2026-09-30] 真账同步六项修复回归。
// 覆盖: 重复行风暴去重 / fee 量纲 / exit_price 补修 / 补录行 provenance + pnl_pct 同步 /
//       账户隔离配对 / 贪心配对防错配。
package trade

import (
	"path/filepath"
	"testing"
	"time"
)

// [P0-2 重复行风暴] 显式 exitTime 落库为真平仓时刻, 唯一指纹(symbol,entry_time,exit_time,account)
// 命中的重复插入必须被 INSERT OR IGNORE 吞掉 —— 同步重跑幂等的根基。
func TestInsertTrade_唯一指纹去重与显式ExitTime(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	entry := time.Date(2026, 9, 28, 11, 55, 3, 0, time.Local)
	exit := entry.Add(2 * time.Hour) // 显式真平仓时刻, 不是写入时刻
	ins := func(account string) error {
		return db.InsertTrade("AAA-USDT-SWAP", "buy", 1, 2, 1, 2, 2, "okx_sync", 0, 0.1,
			entry, "okx_sync", account, "h", exit)
	}
	if err := ins("live"); err != nil {
		t.Fatal(err)
	}
	if err := ins("live"); err != nil { // 指纹相同 → 静默忽略, 不报错
		t.Fatal(err)
	}
	rows, err := db.LoadTradesForReconcile(time.Time{}, "live")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("重复指纹应只落 1 行, 实际 %d", len(rows))
	}
	if absDur(rows[0].ExitTime.Sub(exit)) > time.Second {
		t.Fatalf("exit_time=%s 应为显式传入的真平仓时刻 %s", rows[0].ExitTime, exit)
	}
	// account 不同 = 不同指纹, 不得误杀
	if err := ins("demo"); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.LoadTradesForReconcile(time.Time{}); len(n) != 2 {
		t.Fatalf("跨 account 不同指纹应各落一行, 实际 %d", len(n))
	}
}

// [P0-2] 合成 exit_time(=写入时刻)不具指纹权威: 同 tick 两笔不同成交不得被吞
// (09-28 同分钟同盈亏不同成交整笔丢账实证)。显式 exitTime 路径才严格去重。
func TestInsertTrade_合成ExitTime同tick不同成交都落库(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	entry := time.Date(2026, 9, 28, 22, 38, 10, 0, time.Local)
	for _, px := range []float64{0.989, 1.00878} {
		if err := db.InsertTrade("BX-USDT-SWAP", "buy", 1, px, 1, -0.011, -1.1, "微止损", 10, 0.0005,
			entry, "v1", "live", "h"); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.LoadTradesForReconcile(time.Time{}, "live")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("两笔不同成交都必须落库, 实际 %d 行", len(rows))
	}
}

// [P1-7 + P2] UpdateTradeTruth 必须补修 exit_price、同步 pnl_pct;
// exitPrice<=0 表示未知, 不得把已知价抹成 0。
func TestUpdateTradeTruth_修exitPrice与pnlPct(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	entry := time.Date(2026, 9, 28, 10, 0, 0, 0, time.Local)
	// PENDING 风格行: exit_price=0, pnl/pnl_pct 全是占位 0
	if err := db.InsertTrade("CCC-USDT-SWAP", "buy", 100, 0, 1, 0, 0, "PENDING_RECONCILE", 5, 0,
		entry, "v1", "live", "h"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.LoadTradesForReconcile(time.Time{}, "live")
	if err != nil || len(rows) != 1 {
		t.Fatalf("setup: %v rows=%d", err, len(rows))
	}
	id := rows[0].ID
	base := time.Date(2026, 9, 28, 12, 0, 0, 0, time.Local)
	if err := db.UpdateTradeTruth(id, entry, base, -1.5, -0.05, 90, -10); err != nil {
		t.Fatal(err)
	}
	rows, _ = db.LoadTradesForReconcile(time.Time{}, "live")
	got := rows[0]
	if got.ExitPrice != 90 {
		t.Fatalf("exit_price=%.2f want 90 ([P1-7] 配对后必须补修价格)", got.ExitPrice)
	}
	if got.PnlPct != -10 {
		t.Fatalf("pnl_pct=%.2f want -10 ([P2] pct 必须与真账同步)", got.PnlPct)
	}
	if got.PnL != -1.5 || got.Fee != -0.05 {
		t.Fatalf("pnl/fee 错: %+v", got)
	}
	// OKX 未给平仓价 → 保留原价, 不抹 0
	if err := db.UpdateTradeTruth(id, entry, base, -1.5, -0.05, 0, -10); err != nil {
		t.Fatal(err)
	}
	rows, _ = db.LoadTradesForReconcile(time.Time{}, "live")
	if rows[0].ExitPrice != 90 {
		t.Fatalf("exit_price=%.2f 不应被未知价(0)覆盖", rows[0].ExitPrice)
	}
}

// [P0-2 + P2] 补录行: exit_time=okx.UTime(真平仓时刻)、provenance 补全、fee=USDT 金额、
// pnl_pct 同步; 且同步重跑幂等(重复行风暴回归)。
func TestSyncTradesFromOKX_补录真值与重跑幂等(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := time.Date(2026, 9, 28, 11, 55, 3, 0, time.Local)
	okx := []OKXPosition{{
		InstID: "AAA-USDT-SWAP", Direction: "short", Type: "2",
		CTime: base, UTime: base.Add(3 * time.Hour),
		RealizedPnl: -0.63, Fee: -0.02, OpenPx: 10, ClosePx: 9.5,
	}}
	since := base.Add(-time.Hour)
	res1, err := SyncTradesFromOKX(db, okx, since, DefaultReconcileOptions(), "live")
	if err != nil {
		t.Fatal(err)
	}
	if res1.Inserted != 1 {
		t.Fatalf("补录=%d want 1", res1.Inserted)
	}
	// 重跑: 指纹稳定 + 配对命中 → 不得再补录(重复行风暴回归)
	res2, err := SyncTradesFromOKX(db, okx, since, DefaultReconcileOptions(), "live")
	if err != nil {
		t.Fatal(err)
	}
	if res2.Inserted != 0 {
		t.Fatalf("重跑补录=%d want 0 (幂等)", res2.Inserted)
	}
	rows, err := db.LoadTradesForReconcile(since, "live")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("行数=%d want 1 (重复行风暴回归)", len(rows))
	}
	r := rows[0]
	if absDur(r.ExitTime.Sub(okx[0].UTime)) > time.Second {
		t.Fatalf("exit_time=%s want okx.uTime %s (P0-2: 不许落写入时刻)", r.ExitTime, okx[0].UTime)
	}
	wantPct := -(9.5 - 10) / 10 * 100 // short: (close-open)/open 反号 = +5
	if abs(r.PnlPct-wantPct) > 1e-9 {
		t.Fatalf("pnl_pct=%.4f want %.4f", r.PnlPct, wantPct)
	}
	if r.Fee != -0.02 {
		t.Fatalf("fee=%.4f want -0.02 (USDT 金额)", r.Fee)
	}
	// provenance 补全: 直接查库核对 version/cfg_hash/is_system/fee_rate
	var version, cfgHash string
	var isSystem int
	var feeRateNull interface{}
	if err := db.db.QueryRow(`SELECT version, cfg_hash, is_system, fee_rate FROM trades WHERE id=?`, r.ID).
		Scan(&version, &cfgHash, &isSystem, &feeRateNull); err != nil {
		t.Fatal(err)
	}
	if version != "okx_sync" || cfgHash != "okx_sync" || isSystem != 0 {
		t.Fatalf("provenance 不完整: version=%q cfg_hash=%q is_system=%d", version, cfgHash, isSystem)
	}
	if feeRateNull != nil {
		t.Fatalf("补录行 fee_rate 应为 NULL(费率未知), 实际 %v", feeRateNull)
	}
}

// [P1-6] 配对查询 WHERE account=?: live 台账不得配到 demo 行(跨账户错配=真账写坏别的盘)。
func TestSyncTradesFromOKX_配对按账户隔离(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := time.Date(2026, 9, 28, 12, 0, 0, 0, time.Local)
	exit := base.Add(time.Hour)
	// demo 盘的行(时间/价格都与 OKX 对得上 —— 若不做账户隔离会被误配)
	if err := db.InsertTrade("AAA-USDT-SWAP", "buy", 10, 9.5, 1, -1, -5, "tp", 5, 0.0004,
		base, "v1", "demo", "h", exit); err != nil {
		t.Fatal(err)
	}
	okx := []OKXPosition{{
		InstID: "AAA-USDT-SWAP", Direction: "long", Type: "2",
		CTime: base, UTime: exit, RealizedPnl: -0.63, Fee: -0.02, OpenPx: 10, ClosePx: 9.5,
	}}
	res, err := SyncTradesFromOKX(db, okx, base.Add(-time.Hour), DefaultReconcileOptions(), "live")
	if err != nil {
		t.Fatal(err)
	}
	if res.Matched != 0 || res.Inserted != 1 {
		t.Fatalf("live 同步不应配到 demo 行: %+v", res)
	}
	rows, _ := db.LoadTradesForReconcile(base.Add(-time.Hour), "demo")
	if len(rows) != 1 || rows[0].PnL != -1 {
		t.Fatalf("demo 行不得被动: %+v", rows)
	}
}

// [P2 贪心配对防错配] 同币多笔同窗口: DB 行的时间戳与 OKX 交叉漂移,
// 纯最近邻会拿错行并用真账覆盖(记账损坏); 必须按价格/盈亏指纹配对。
func TestMatchOKXDB_同币多笔优先指纹防错配(t *testing.T) {
	base := time.Date(2026, 9, 28, 12, 0, 0, 0, time.Local)
	opt := DefaultReconcileOptions()
	okxTrades := []OKXPosition{
		{InstID: "AAA-USDT-SWAP", CTime: base, UTime: base.Add(10 * time.Minute), RealizedPnl: 1.0, OpenPx: 10, ClosePx: 11, Direction: "long"},
		{InstID: "AAA-USDT-SWAP", CTime: base.Add(time.Hour), UTime: base.Add(70 * time.Minute), RealizedPnl: 2.0, OpenPx: 20, ClosePx: 22, Direction: "long"},
	}
	// DB 两行时间戳交叉漂移: 行0 时间上贴 okx0, 但指纹(价/pnl)属于 okx1
	dbTrades := []DBTrade{
		{ID: 1, Symbol: "AAA-USDT-SWAP", PnL: 2.0, EntryPrice: 20, ExitPrice: 22, EntryTime: base.Add(time.Hour), ExitTime: base.Add(10 * time.Minute)},
		{ID: 2, Symbol: "AAA-USDT-SWAP", PnL: 1.0, EntryPrice: 10, ExitPrice: 11, EntryTime: base, ExitTime: base.Add(70 * time.Minute)},
	}
	m := matchOKXDB(okxTrades, dbTrades, opt)
	if m[0] != 1 || m[1] != 0 {
		t.Fatalf("应按指纹配对 okx0↔db1, okx1↔db0, 实际 %v", m)
	}
	rep := Reconcile(okxTrades, dbTrades, opt)
	if !rep.Clean() || rep.MatchedCount != 2 {
		t.Fatalf("指纹配对后应零差异: %v\n%s", rep.Summary(), rep.Format())
	}
}

// [P1-6 fee 量纲] fee 列只存 USDT 金额, 费率进 fee_rate 列; 真账回写金额不得动费率列。
func TestFee量纲_费率与金额分列(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := time.Date(2026, 9, 28, 12, 0, 0, 0, time.Local)
	// 引擎路径: fee 入参=config 费率 0.0004
	if err := db.InsertTrade("AAA-USDT-SWAP", "buy", 100, 101, 1, 1, 1, "tp", 5, 0.0004,
		base, "v1", "live", "h"); err != nil {
		t.Fatal(err)
	}
	rows, _ := db.LoadTradesForReconcile(time.Time{}, "live")
	id := rows[0].ID
	if rows[0].Fee != 0 {
		t.Fatalf("fee=%.6f want 0 (引擎路径金额未知, 不许把费率当金额)", rows[0].Fee)
	}
	var feeRate float64
	if err := db.db.QueryRow(`SELECT fee_rate FROM trades WHERE id=?`, id).Scan(&feeRate); err != nil {
		t.Fatal(err)
	}
	if feeRate != 0.0004 {
		t.Fatalf("fee_rate=%.6f want 0.0004", feeRate)
	}
	// 真账回写: fee=OKX USDT 金额; 费率列不动
	if err := db.UpdateTradeTruth(id, base, base.Add(time.Hour), 1, -0.05, 101, 1); err != nil {
		t.Fatal(err)
	}
	rows, _ = db.LoadTradesForReconcile(time.Time{}, "live")
	if rows[0].Fee != -0.05 {
		t.Fatalf("fee=%.4f want -0.05 (USDT 金额)", rows[0].Fee)
	}
	if err := db.db.QueryRow(`SELECT fee_rate FROM trades WHERE id=?`, id).Scan(&feeRate); err != nil {
		t.Fatal(err)
	}
	if feeRate != 0.0004 {
		t.Fatalf("回写后 fee_rate=%.6f 不应被改", feeRate)
	}
}
