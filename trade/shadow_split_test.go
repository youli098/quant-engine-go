package trade

import (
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
