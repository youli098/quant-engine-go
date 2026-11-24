package trade

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLiveMaintenanceIgnoresShadow [2026-11-24 影子分表] 实盘维护循环绝不能看见影子仓。
//
// 背景: 并行影子(实盘+影子同时跑)最初的设计是两者共用 e.positions, 靠 p.Shadow 字段区分。
// 那条路有一个致命隐患 —— 实盘侧的裸奔看门狗 nakedSuspects 只判 AlgoID=="" && Filled==true,
// 影子仓恰好两条都满足 → 会被判"裸奔" → forceCloseNaked → ClosePosition → **在交易所发真单**。
// 同类隐患还有 CheckProtectCoverage(会给影子挂真 OCO) 与 checkPinProtection(会暂停影子出场)。
//
// 所以改成彻底分表: e.positions 只装实盘仓, 影子进 e.shadowPos。这条测试钉住四个断言:
//
//	① 裸奔看门狗不把影子仓当嫌疑
//	② GetPositions()(实盘视图)不含影子仓
//	③ GetShadowPositions()(影子视图)能拿到它
//	④ 影子仓"看起来"就是会被判裸奔的形状(否则本测试没意义)
func TestLiveMaintenanceIgnoresShadow(t *testing.T) {
	e := NewExecutor(nil, 4, 0.0005, 12, 72, 360, 360, 1.5)

	sp := &Position{
		Symbol: "N-USDT-SWAP", Side: "sell",
		EntryPrice: 100, Size: 1, CtVal: 1,
		AlgoID:   "",   // ← 影子仓没有 OCO
		Filled:   true, // ← 已成交
		FilledAt: time.Now().Add(-10 * time.Minute),
		Shadow:   true,
	}
	// ④ 前置断言: 这个形状若放进 e.positions, 一定会被 nakedSuspects 抓
	e.mu.Lock()
	e.positions[sp.Symbol] = sp
	e.mu.Unlock()
	if sus := e.nakedSuspects(time.Now(), 30*time.Second); len(sus) == 0 {
		t.Fatalf("前置条件不成立: 该形状放进实盘表应被判裸奔, 实际没被抓 —— 测试失去意义")
	}
	// 还原成"分表后的真实状态"
	e.mu.Lock()
	delete(e.positions, sp.Symbol)
	e.shadowPos[sp.Symbol] = sp
	e.mu.Unlock()

	// ① 裸奔看门狗看不见影子仓
	if sus := e.nakedSuspects(time.Now(), 30*time.Second); len(sus) != 0 {
		t.Fatalf("裸奔看门狗把影子仓当嫌疑了(%d 个) —— 会 forceCloseNaked 发真单", len(sus))
	}
	// ② 实盘视图不含影子
	if _, ok := e.GetPositions()[sp.Symbol]; ok {
		t.Fatalf("GetPositions()(实盘视图)里出现了影子仓 —— 会占实盘床位/被实盘逻辑处理")
	}
	// ③ 影子视图能拿到
	if p, ok := e.GetShadowPositions()[sp.Symbol]; !ok || p == nil || p.EntryPrice != 100 {
		t.Fatalf("GetShadowPositions() 拿不到影子仓 —— 面板/统计会瞎")
	}
}

// TestShadowNotCountedInLiveExposure [2026-11-24] 影子保证金不得计入实盘敞口。
//
// GetTotalMarginUsed 喂给总杠杆刹车; 若把影子保证金算进去, 实盘会因为"影子占用"而自我限仓。
func TestShadowNotCountedInLiveExposure(t *testing.T) {
	e := NewExecutor(nil, 4, 0.0005, 12, 72, 360, 360, 1.5)
	e.mu.Lock()
	e.positions["L-USDT-SWAP"] = &Position{Symbol: "L-USDT-SWAP", Side: "sell", EntryPrice: 100, Size: 10, CtVal: 1, Leverage: 10, Filled: true}
	e.shadowPos["S-USDT-SWAP"] = &Position{Symbol: "S-USDT-SWAP", Side: "sell", EntryPrice: 100, Size: 10, CtVal: 1, Leverage: 10, Filled: true, Shadow: true, ShadowMargin: 999}
	e.mu.Unlock()

	used := e.GetTotalMarginUsed()
	// 实盘仓: 10×100×1/10 = 100U。影子若被计入会多出 ~100U 或 999U。
	if used > 150 {
		t.Fatalf("实盘敞口被影子污染: used=%.1f, 期望≈100(只算实盘仓)", used)
	}
}

// TestShadowRestoreInParallelMode [2026-11-24] 并行影子模式下影子仓必须跨重启恢复。
//
// 实测事故: 15:13 重启后影子持仓从 1 变 0 —— 恢复条件原本是 `observeOnly.Load()`,
// 实盘模式永远不恢复。后果是每次部署都把影子样本清零, 对照实验永远攒不到 30 笔。
// 分表后恢复只写 e.shadowPos(不会塞进实盘表), 所以放宽条件是安全的。
func TestShadowRestoreInParallelMode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHADOW_STATE_DIR", dir)
	t.Setenv("SHADOW_PARALLEL", "1")
	SetObserveOnly(false) // 实盘模式
	defer SetObserveOnly(false)

	// 造一个带 1 个影子仓的状态文件
	st := `{"startEquity":1000,"equity":1000,"peak":1000,"marginUsed":50,"closed":0,"pnlSum":0,"wins":0,"winGross":0,"lossGross":0,
	"positions":[{"symbol":"P-USDT-SWAP","side":"sell","entry":100,"size":1,"ctVal":1,"sl":112,"tp":76,"margin":50,"lev":4,"holdMin":360,"filledAt":1700000000}]}`
	if err := os.WriteFile(filepath.Join(dir, "shadow_state.live.json"), []byte(st), 0o644); err != nil {
		t.Fatal(err)
	}
	e := NewExecutor(nil, 4, 0.0005, 12, 72, 360, 360, 1.5)
	e.mu.Lock()
	e.shadowAcctLocked() // 触发懒加载恢复
	n := len(e.shadowPos)
	_, liveN := len(e.positions), len(e.positions)
	e.mu.Unlock()

	if n != 1 {
		t.Fatalf("并行影子模式下应恢复 1 个影子仓, 实际 %d —— 重启会把样本清零", n)
	}
	if liveN != 0 {
		t.Fatalf("影子仓不得出现在实盘表, 实际 %d", liveN)
	}

	// 关掉开关时必须仍然不恢复(保留 11-19 的原语义)
	t.Setenv("SHADOW_PARALLEL", "0")
	e2 := NewExecutor(nil, 4, 0.0005, 12, 72, 360, 360, 1.5)
	e2.mu.Lock()
	e2.shadowAcctLocked()
	n2 := len(e2.shadowPos)
	e2.mu.Unlock()
	if n2 != 0 {
		t.Fatalf("未开并行影子时不应恢复(实盘模式原语义), 实际 %d", n2)
	}
}
