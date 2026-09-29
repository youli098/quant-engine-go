// trade/reconcile_test.go — [P0-1] 对账引擎自测
package trade

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 台账摘要样例格式(okx_ledger_0926_0929.json 同构)
const ledgerSampleJSON = `[
 {"entry_cst":"09-26 08:33","exit_cst":"09-26 12:32","sym":"JNJ-USDT-SWAP","dir":"short","lev":10.0,
  "open_px":276.21,"close_px":277.5,"pnl_net":-0.3562,"pnl_ratio_pct":-5.37,"liq_penalty":0.0,
  "type":"2","seg":"白","hold_min":240},
 {"entry_cst":"09-27 10:00","exit_cst":"09-27 11:00","sym":"ONE-USDT-SWAP","dir":"long","lev":5.0,
  "open_px":0.5,"close_px":0.45,"pnl_net":-3.6802,"pnl_ratio_pct":-10.0,"liq_penalty":-1.7301,
  "type":"3","seg":"白","hold_min":60}
]`

// OKX 原始响应格式
const rawOKXJSON = `{"code":"0","msg":"","data":[
 {"instId":"ONE-USDT-SWAP","type":"3","cTime":"1758931200000","uTime":"1758934800000",
  "realizedPnl":"-3.6802","pnl":"-1.9501","fee":"0.0001","liqPenalty":"-1.7301","posSide":"long"},
 {"instId":"JNJ-USDT-SWAP","type":"2","cTime":"1758853980000","uTime":"1758868320000",
  "realizedPnl":"-0.3562","pnl":"-0.356","fee":"-0.0002","posSide":"short"}
]}`

func TestParseOKXPositions_台账摘要格式(t *testing.T) {
	ps, err := ParseOKXPositions([]byte(ledgerSampleJSON))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(ps) != 2 {
		t.Fatalf("应解析 2 条, 实际 %d", len(ps))
	}
	p := ps[0]
	if p.InstID != "JNJ-USDT-SWAP" || p.Type != "2" || p.Direction != "short" {
		t.Errorf("字段错: %+v", p)
	}
	if p.RealizedPnl != -0.3562 || p.OpenPx != 276.21 || p.ClosePx != 277.5 || p.HoldMin != 240 {
		t.Errorf("数值错: %+v", p)
	}
	if p.CTime.Month() != 9 || p.CTime.Day() != 26 || p.CTime.Hour() != 8 || p.CTime.Minute() != 33 {
		t.Errorf("entry_cst 解析错: %v", p.CTime)
	}
	if p.UTime.Day() != 26 || p.UTime.Hour() != 12 || p.UTime.Minute() != 32 {
		t.Errorf("exit_cst 解析错: %v", p.UTime)
	}
	// 强平单
	q := ps[1]
	if !q.IsLiquidation() {
		t.Errorf("type=3 应标记强平: %+v", q)
	}
	if q.RealizedPnl != -3.6802 || q.LiqPenalty != -1.7301 {
		t.Errorf("强平单盈亏/罚款错: %+v", q)
	}
}

func TestParseOKXPositions_原始响应格式(t *testing.T) {
	ps, err := ParseOKXPositions([]byte(rawOKXJSON))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(ps) != 2 {
		t.Fatalf("应解析 2 条, 实际 %d", len(ps))
	}
	p := ps[0]
	if p.InstID != "ONE-USDT-SWAP" || p.Type != "3" || !p.IsLiquidation() {
		t.Errorf("字段错: %+v", p)
	}
	if p.RealizedPnl != -3.6802 || p.LiqPenalty != -1.7301 {
		t.Errorf("数值错: %+v", p)
	}
	// cTime=1758931200000 → 2026-09-27 04:00:00 UTC
	if p.CTime.UnixMilli() != 1758931200000 || p.UTime.UnixMilli() != 1758934800000 {
		t.Errorf("毫秒时间戳解析错: cTime=%v uTime=%v", p.CTime, p.UTime)
	}
	if ps[1].Direction != "short" {
		t.Errorf("posSide→Direction 错: %+v", ps[1])
	}
}

func TestReconcile_五类差异全覆盖(t *testing.T) {
	base := time.Date(2026, 9, 27, 10, 0, 0, 0, time.Local)
	okxTrades := []OKXPosition{
		// 配对正常 + entry_time 偏差(DB 记成同步时间) + 盈亏低估(强平含罚款)
		{InstID: "ONE-USDT-SWAP", Type: "3", CTime: base, UTime: base.Add(time.Hour),
			RealizedPnl: -3.6802, LiqPenalty: -1.7301},
		// 完美配对, 不应有任何差异(强平除外)
		{InstID: "JNJ-USDT-SWAP", Type: "2", CTime: base, UTime: base.Add(2 * time.Hour),
			RealizedPnl: -0.3562},
		// 漏单: DB 无
		{InstID: "GRT-USDT-SWAP", Type: "2", CTime: base, UTime: base.Add(3 * time.Hour),
			RealizedPnl: 1.2},
	}
	dbTrades := []DBTrade{
		{ID: 1, Symbol: "ONE-USDT-SWAP", PnL: -1.84,
			EntryTime: base.Add(4 * time.Hour), ExitTime: base.Add(time.Hour)}, // entry 偏差 4h
		{ID: 2, Symbol: "JNJ-USDT-SWAP", PnL: -0.35,
			EntryTime: base, ExitTime: base.Add(2*time.Hour + 2*time.Minute)},
		// 多单: OKX 无
		{ID: 3, Symbol: "FAKE-USDT-SWAP", PnL: 0.5,
			EntryTime: base, ExitTime: base.Add(4 * time.Hour)},
	}
	rep := Reconcile(okxTrades, dbTrades, DefaultReconcileOptions())
	if rep.MatchedCount != 2 {
		t.Fatalf("应配对 2 笔, 实际 %d", rep.MatchedCount)
	}
	for _, kind := range []string{DiffMissingInDB, DiffMissingInOKX, DiffEntrySkew, DiffPnlMismatch, DiffLiquidation} {
		if rep.Count(kind) == 0 {
			t.Errorf("缺少差异类别 %s (实际: %v)", kind, rep.Summary())
		}
	}
	if rep.Count(DiffMissingInDB) != 1 || rep.Count(DiffMissingInOKX) != 1 {
		t.Errorf("漏单/多单数量错: %v", rep.Summary())
	}
	if rep.Clean() {
		t.Error("有差异时 Clean() 应为 false")
	}
	out := rep.Format()
	for _, want := range []string{"MISSING_IN_DB", "MISSING_IN_OKX", "ENTRY_TIME_SKEW", "PNL_MISMATCH", "LIQUIDATION"} {
		if !strings.Contains(out, want) {
			t.Errorf("报告缺少 %s:\n%s", want, out)
		}
	}
}

func TestReconcile_零差异(t *testing.T) {
	base := time.Date(2026, 9, 27, 10, 0, 0, 0, time.Local)
	okxTrades := []OKXPosition{{InstID: "BTC-USDT-SWAP", Type: "2", CTime: base,
		UTime: base.Add(time.Hour), RealizedPnl: 2.0}}
	dbTrades := []DBTrade{{ID: 1, Symbol: "BTC-USDT-SWAP", PnL: 2.02,
		EntryTime: base.Add(time.Minute), ExitTime: base.Add(time.Hour)}}
	rep := Reconcile(okxTrades, dbTrades, DefaultReconcileOptions())
	if !rep.Clean() || len(rep.Diffs) != 0 {
		t.Errorf("应零差异, 实际: %v\n%s", rep.Summary(), rep.Format())
	}
}

func TestParseDBTime_单调时钟后缀(t *testing.T) {
	got := parseDBTime("2026-09-29 07:30:28.5957043 +0800 CST m=+31943.711667701")
	if got.IsZero() {
		t.Fatal("Go time.String() 格式解析失败")
	}
	if got.Year() != 2026 || got.Month() != 9 || got.Day() != 29 || got.Hour() != 7 {
		t.Errorf("解析值错: %v", got)
	}
	if parseDBTime("2026-09-29 11:30:57").IsZero() {
		t.Error("裸时间格式解析失败")
	}
	if parseDBTime("").IsZero() == false {
		t.Error("空串应返回零值")
	}
}

func TestLoadTradesForReconcile_只读(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := time.Date(2026, 9, 27, 10, 0, 0, 0, time.Local)
	if err := db.InsertTrade("BTC-USDT-SWAP", "buy", 1, 2, 1, 2.0, 1, "测试", 5, 0.01,
		base, "vtest", "live", "h"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.LoadTradesForReconcile(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("应读到 1 行, 实际 %d", len(rows))
	}
	if rows[0].Symbol != "BTC-USDT-SWAP" || rows[0].PnL != 2.0 {
		t.Errorf("读取值错: %+v", rows[0])
	}
	// 窗口过滤: since 在未来(exit_time=写入时刻=now) → 0 行
	rows2, _ := db.LoadTradesForReconcile(time.Now().Add(time.Hour))
	if len(rows2) != 0 {
		t.Errorf("窗口过滤失效: %d 行", len(rows2))
	}
}

func TestWriteReconcileReport(t *testing.T) {
	dir := t.TempDir()
	rep := &ReconcileReport{GeneratedAt: time.Now()}
	path, err := WriteReconcileReport(dir, rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(path), "reconcile_") {
		t.Errorf("文件名错: %s", path)
	}
}
