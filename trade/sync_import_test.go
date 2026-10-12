package trade

import (
	"math"
	"testing"
	"time"
)

// sync_import_test.go — [2026-10-11] SyncFromOKX 恢复仓导入路径的行为级测试:
//   ⑥ 兜底几何必须是策略上限 SL=8%/TP=24%, 绝不落 config 默认 2%/3% 假几何;
//   ⑦ 强平钳块废止: 强平距放不下(liqDist<=0)也不得把止损收窄成 0.5% 贴身止损,
//      止损照挂目标值(宽止损由 OCO 落地后的 EnsureStopMargin 加保证金/降杠杆保障);
//   ① 孤儿保护单(张数对不上)不得被认领成"已反查到真实 SL/TP"。

const syncTestSym = "SYNCTEST-USDT-SWAP"

// syncImportRow 一行 OKX 持仓(多单 100 张 @0.63)。liqPx 缺失=不可用(防线②跳过)。
func syncImportRow(lever string) map[string]interface{} {
	return map[string]interface{}{
		"instId": syncTestSym, "posSide": "", "pos": "100", "availPos": "100",
		"avgPx": "0.63", "lever": lever, "markPx": "0.63", "mgnRatio": "0.06",
	}
}

func almostEq(a, b float64) bool { return math.Abs(a-b) <= 1e-9 }

// TestSyncFromOKX_恢复仓止损不收窄_强平距负 [⑦] 50x + mmr6% → 理论强平距为负:
// 旧代码塞 0.5% 贴身止损(TIA假止损同类), 现必须保留 8% 目标几何 + 告警。
// 同时钉死 [⑥]: 恢复仓 SL/TP 不得用 config 默认 2%/3%(构造器故意传 2/3)。
func TestSyncFromOKX_恢复仓止损不收窄_强平距负(t *testing.T) {
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{syncImportRow("50")}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5) // defaultSL=2% defaultTP=3%: 不得被用上

	if err := e.SyncFromOKX(); err != nil {
		t.Fatalf("SyncFromOKX: %v", err)
	}
	time.Sleep(500 * time.Millisecond) // 等 OCO goroutine 打完收尾日志再关服务器

	p := e.positions[syncTestSym]
	if p == nil {
		t.Fatal("恢复仓未导入")
	}
	// 兜底几何: SL=8% → 0.63*0.92=0.5796; TP=24% → 0.63*1.24=0.7812
	if !almostEq(p.StopLoss, 0.5796) {
		t.Errorf("强平距为负不得收窄止损: StopLoss=%.6f, want 0.5796 (0.5%%贴身=%.6f, 默认2%%=%.6f)",
			p.StopLoss, 0.63*0.995, 0.63*0.98)
	}
	if !almostEq(p.TakeProfit, 0.7812) {
		t.Errorf("TP 必须是 24%% 兜底几何: TakeProfit=%.6f, want 0.7812 (默认3%%=%.6f)",
			p.TakeProfit, 0.63*1.03)
	}
}

// TestSyncFromOKX_孤儿保护单不认领 [①] 交易所保护单张数与仓位差 50%:
// 不得按它的触发价反算 SL(旧逻辑会认领成 ~1.1% 假止损), 必须走 8% 兜底几何。
func TestSyncFromOKX_孤儿保护单不认领(t *testing.T) {
	m := &mockOKX{cancelOK: true}
	m.posRows = []map[string]interface{}{syncImportRow("5")} // 5x: 强平距 14%>8%, 不触发钳
	m.algoRows = []map[string]interface{}{{
		"algoId": "orphan-1", "instId": syncTestSym,
		"side": "sell", "sz": "150", // 仓位 100 → 超整仓50% = 旧仓大单孤儿(新语义: 部分单合法, 超大单才是孤儿)
		"slTriggerPx": "0.6231", "cTime": "1728600000000",
	}}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)

	if err := e.SyncFromOKX(); err != nil {
		t.Fatalf("SyncFromOKX: %v", err)
	}
	time.Sleep(500 * time.Millisecond)

	p := e.positions[syncTestSym]
	if p == nil {
		t.Fatal("恢复仓未导入")
	}
	if !almostEq(p.StopLoss, 0.5796) {
		t.Errorf("孤儿单不得被反查认领: StopLoss=%.6f, want 0.5796 (孤儿触发价反算=%.6f)",
			p.StopLoss, 0.6231)
	}
	if !almostEq(p.TakeProfit, 0.7812) {
		t.Errorf("孤儿单缺失TP腿时走 24%% 兜底: TakeProfit=%.6f, want 0.7812", p.TakeProfit)
	}
}

// TestImportFallbackStopsPct_策略上限几何 [⑥] 兜底几何生产函数钉死:
// SL=8%(=min(12×ATR,8%)的上限值)/ TP=24%(TP/SL≈3)。禁止回落 2%/3% 假几何。
func TestImportFallbackStopsPct_策略上限几何(t *testing.T) {
	sl, tp := importFallbackStopsPct()
	if sl != 8.0 || tp != 24.0 {
		t.Fatalf("恢复仓兜底几何 = SL 8%%/TP 24%%, got SL=%.1f TP=%.1f", sl, tp)
	}
	if sl <= 2.0 && tp <= 3.0 {
		t.Fatal("兜底几何退化成 2%/3% 假几何(TIA假止损/MAGIC假止盈事故根因)")
	}
}
