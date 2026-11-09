package trade

import (
	"os"
	"testing"
)

// [2026-11-01] 影子成交明细账本: 前端「最近成交」要同时显示实盘 + 影子。
// 钉四件事: ①上限裁剪只留最新 200 笔 ②落盘后重启能恢复 ③API 形状与实盘行逐键对齐
// ④影子平仓路径真的会写进账本(不是只有类型没有接线)。
func TestShadowTradeLedgerCapAndPersist(t *testing.T) {
	// [2026-11-09] 生产上限已提到 2000: 逐笔落盘 2005 次会把单测拖到分钟级,
	// 注入小上限验证同一段裁剪逻辑(判据全用 shadowTradeKeep 相对值, 不写死数字)。
	oldKeep := shadowTradeKeep
	shadowTradeKeep = 30
	defer func() { shadowTradeKeep = oldKeep }()

	dir := t.TempDir()
	os.Setenv("SHADOW_STATE_DIR", dir)
	defer os.Unsetenv("SHADOW_STATE_DIR")

	e := newShadowExec(4)
	defer SetObserveOnly(false)

	for i := 0; i < shadowTradeKeep+5; i++ {
		e.mu.Lock()
		e.recordShadowTradeLocked(ShadowTrade{
			Symbol: "S-USDT-SWAP", Side: "sell", Entry: 100, Exit: 99,
			PnlPct: 1.5, PnlU: 12, ExitMs: shadowLedgerStartMs + int64(i),
		})
		e.mu.Unlock()
	}
	if n := len(e.shadowTrades); n != shadowTradeKeep {
		t.Fatalf("上限应为 %d 笔, 实际 %d", shadowTradeKeep, n)
	}
	if got := e.shadowTrades[len(e.shadowTrades)-1].ExitMs; got != shadowLedgerStartMs+int64(shadowTradeKeep+4) {
		t.Fatalf("最后一条必须是最新的, ExitMs=%d", got)
	}
	if got := e.shadowTrades[0].ExitMs; got != shadowLedgerStartMs+5 {
		t.Fatalf("最早 5 条应被挤出, 保留起点 ExitMs=%d", got)
	}

	// 落盘 → 新实例加载(模拟重启)
	e2 := newShadowExec(4)
	e2.mu.Lock()
	e2.loadShadowTradesLocked()
	n := len(e2.shadowTrades)
	e2.mu.Unlock()
	if n != shadowTradeKeep {
		t.Fatalf("重启后应恢复 %d 笔, 实际 %d", shadowTradeKeep, n)
	}

	rows := e2.GetRecentShadowTrades(3)
	if len(rows) != 3 {
		t.Fatalf("limit=3 应返回 3 行, 实际 %d", len(rows))
	}
	r := rows[2]
	if r["source"] != "shadow" || r["shadow"] != true {
		t.Fatalf("来源标记错误: %v / %v", r["source"], r["shadow"])
	}
	if _, ok := r["pnl"].(string); !ok {
		t.Fatalf("pnl 必须是字符串(与实盘行同形), 实际 %T", r["pnl"])
	}
	if _, ok := r["pnl_pct"].(string); !ok {
		t.Fatalf("pnl_pct 必须是字符串(与实盘行同形), 实际 %T", r["pnl_pct"])
	}
	if r["exit_time"] == "" || r["symbol"] != "S-USDT-SWAP" {
		t.Fatalf("行字段缺失: %+v", r)
	}
}

// 影子平仓路径必须真的写账本: 开仓 → 平仓 → 账本 +1 且字段非零。
func TestShadowCloseRecordsLedgerEntry(t *testing.T) {
	dir := t.TempDir()
	os.Setenv("SHADOW_STATE_DIR", dir)
	defer os.Unsetenv("SHADOW_STATE_DIR")

	e := newShadowExec(4)
	defer SetObserveOnly(false)

	if err := e.OpenShadowPosition("X-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	p := e.positions["X-USDT-SWAP"]
	if p == nil {
		t.Fatal("影子仓未建立")
	}
	// 空单: 价格跌 = 赚 5% (扣双边手续费)
	e.shadowClose(p, "影子TRAIL", 95)

	if len(e.shadowTrades) != 1 {
		t.Fatalf("平仓后账本应有 1 笔, 实际 %d", len(e.shadowTrades))
	}
	tr := e.shadowTrades[0]
	if tr.Symbol != "X-USDT-SWAP" || tr.Side != "sell" || tr.Reason != "影子TRAIL" {
		t.Fatalf("账本字段错误: %+v", tr)
	}
	if tr.Exit != 95 || tr.Entry != 100 {
		t.Fatalf("入/出价错误: %v → %v", tr.Entry, tr.Exit)
	}
	if tr.PnlPct <= 0 || tr.PnlU <= 0 {
		t.Fatalf("盈单盈亏应为正: pct=%v U=%v", tr.PnlPct, tr.PnlU)
	}
	if tr.EntryTime == "" || tr.ExitMs <= 0 {
		t.Fatalf("时间字段缺失: entry=%q exitMs=%d", tr.EntryTime, tr.ExitMs)
	}
	// 落盘存在性: 文件必须真的写出来了
	if _, err := os.Stat(e.shadowTradesPath()); err != nil {
		t.Fatalf("影子成交文件未落盘: %v", err)
	}
}
