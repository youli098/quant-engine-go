package trade

import (
	"os"
	"testing"
)

// [2026-11-01] 10-27 是影子 bug 期(幽灵删除/止损不触发/账本少记), 那 8 笔已在 10-29 整体剔除。
// 本测试钉住: 起算日之前的记录无论从文件重载还是从接口读, 都必须消失。
func TestShadowLedgerCutoffDrops1027(t *testing.T) {
	dir := t.TempDir()
	os.Setenv("SHADOW_STATE_DIR", dir)
	defer os.Unsetenv("SHADOW_STATE_DIR")

	e := newShadowExec(4)
	defer SetObserveOnly(false)

	e.mu.Lock()
	e.recordShadowTradeLocked(ShadowTrade{Symbol: "OLD-USDT-SWAP", Side: "sell", Entry: 1, Exit: 1, PnlPct: -12.8, ExitMs: shadowLedgerStartMs - 1000})
	e.recordShadowTradeLocked(ShadowTrade{Symbol: "KEEP-USDT-SWAP", Side: "sell", Entry: 1, Exit: 1, PnlPct: 1.0, ExitMs: shadowLedgerStartMs + 1000})
	n := len(e.shadowTrades)
	e.mu.Unlock()
	if n != 2 {
		t.Fatalf("内存应记录 2 笔(记账层不拦截), 实际 %d", n)
	}

	// 接口层必须只吐出起算日之后的
	rows := e.GetRecentShadowTrades(10)
	if len(rows) != 1 || rows[0]["symbol"] != "KEEP-USDT-SWAP" {
		t.Fatalf("接口应只返回起算日之后的 1 笔, 实际 %+v", rows)
	}

	// 重载层也必须截断(bug 期坏账不能借重启回流)
	e2 := newShadowExec(4)
	e2.mu.Lock()
	e2.loadShadowTradesLocked()
	m := len(e2.shadowTrades)
	e2.mu.Unlock()
	if m != 1 || e2.shadowTrades[0].Symbol != "KEEP-USDT-SWAP" {
		t.Fatalf("重载后应只剩 1 笔 KEEP, 实际 %d 笔", m)
	}
}
