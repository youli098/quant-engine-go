package trade

import (
	"testing"
	"time"
)

// ============================== 部分成交分档 ==============================

// TestDecideFillTier_边界
// [2026-11-22 撤单逻辑修复] 三档边界钉死:
//
//	名义 <$10 一律弃单(哪怕比例高); 比例 <5% 弃单; 5%~50% 补单; ≥50% 留仓。
func TestDecideFillTier_边界(t *testing.T) {
	const keepPct, discPct, discMinUsd = 0.50, 0.05, 10.0
	cases := []struct {
		name             string
		fillSize, size   float64
		px, ctVal        float64
		want             fillTier
	}{
		{"零成交", 0, 333, 0.6067, 1, fillTierDiscard},
		{"PROS实盘2/333=名义$1.21", 2, 333, 0.6067, 1, fillTierDiscard},
		{"名义$9.99仍弃单", 1, 100, 0.0999, 1000, fillTierDiscard},
		{"比例4.9%弃单", 4.9, 100, 2.0, 1, fillTierDiscard},
		{"比例5.0%补单(边界含)", 5, 100, 2.0, 1, fillTierTopup},
		{"比例49.9%补单", 49.9, 100, 2.0, 1, fillTierTopup},
		{"比例50%留仓(边界含)", 50, 100, 2.0, 1, fillTierKeep},
		{"GRAM实盘47/217=21.7%补单", 47, 217, 0.959, 1, fillTierTopup},
		{"全成留仓", 333, 333, 0.6067, 1, fillTierKeep},
	}
	for _, c := range cases {
		got := decideFillTier(c.fillSize, c.size, c.px, c.ctVal, keepPct, discPct, discMinUsd)
		if got != c.want {
			t.Fatalf("%s: decideFillTier(%.4g/%.4g px=%.4g ctVal=%.4g)=%v, want %v",
				c.name, c.fillSize, c.size, c.px, c.ctVal, got, c.want)
		}
	}
}

// TestMergeFillVWAP_成交量加权
func TestMergeFillVWAP_成交量加权(t *testing.T) {
	sz, px := mergeFillVWAP(100, 10, 100, 12)
	if sz != 200 || px != 11 {
		t.Fatalf("100@10+100@12 应 200@11, 实际 %.4g@%.6g", sz, px)
	}
	sz, px = mergeFillVWAP(3, 0.6067, 1, 0.6060)
	if sz != 4 {
		t.Fatalf("合量应 4, 实际 %.4g", sz)
	}
	want := (3*0.6067 + 1*0.6060) / 4
	if px != want {
		t.Fatalf("加权均价应 %.8g, 实际 %.8g", want, px)
	}
	// 零侧不改变原成交
	sz, px = mergeFillVWAP(5, 1.5, 0, 0)
	if sz != 5 || px != 1.5 {
		t.Fatalf("零补入应原样返回, 实际 %.4g@%.6g", sz, px)
	}
}

// ============================== 残单弃单中性冷却 ==============================

// TestSetCooldownByPnl_弃单中性
// [2026-11-22] 弃单平仓(执行弃单, 非策略出场):
//
//	连亏计数不动(既不++也不清零) —— 否则"1 笔真亏 + 1 笔弃单"= 连亏 2 笔触发 24h 冷却,
//	把一个盘口深度事故变成误封该币一整天;
//	冷却 30 分钟(盈利平仓同档)防"开→残→弃→马上又开"自转空付手续费;
//	recentCloses 照写(幽灵仓防线不能少)。
func TestSetCooldownByPnl_弃单中性(t *testing.T) {
	e := &Executor{
		positions:    map[string]*Position{},
		cooldowns:    map[string]time.Time{},
		recentCloses: map[string]int64{},
	}
	const sym = "X-USDT-SWAP"

	// 埋一笔真实亏损: 连亏=1
	e.setCooldownByPnl(sym, -0.02, "sell")
	if e.lossStreak[sym] != 1 {
		t.Fatalf("真实亏损应计连亏=1, 实际 %d", e.lossStreak[sym])
	}

	// 弃单(小亏): 连亏必须保持 1(不++)
	e.discardCdOnce = map[string]bool{sym: true}
	before := time.Now()
	e.setCooldownByPnl(sym, -0.001, "sell")
	if e.lossStreak[sym] != 1 {
		t.Fatalf("弃单不得计入连亏(应保持 1), 实际 %d", e.lossStreak[sym])
	}
	if d := e.cooldowns[sym].Sub(before); d < 25*time.Minute || d > 35*time.Minute {
		t.Fatalf("弃单冷却应约 30 分钟(不得触发 24h 连亏冷却), 实际 %v", d)
	}
	if _, ok := e.recentCloses[sym]; !ok {
		t.Fatal("弃单必须照写 recentCloses(幽灵仓防线)")
	}

	// 弃单(微利, PROS 那种 $0.025 赢): 也不得清零连亏计数
	before = time.Now()
	e.setCooldownByPnl(sym, 0.0002, "sell")
	if e.lossStreak[sym] != 1 {
		t.Fatalf("弃单盈利也不得清零连亏(应保持 1), 实际 %d", e.lossStreak[sym])
	}
	if d := e.cooldowns[sym].Sub(before); d < 25*time.Minute || d > 35*time.Minute {
		t.Fatalf("弃单盈利冷却应约 30 分钟, 实际 %v", d)
	}

	// 清标记后恢复真口径: 下一笔真实亏损 = 连亏 2 → 24h 冷却(触发后计数器按设计清零)
	delete(e.discardCdOnce, sym)
	e.setCooldownByPnl(sym, -0.02, "sell")
	if e.lossStreak[sym] != 0 {
		t.Fatalf("连亏 2 笔触发冷却后计数器应清零, 实际 %d", e.lossStreak[sym])
	}
	if d := e.cooldowns[sym].Sub(time.Now()); d < 23*time.Hour {
		t.Fatalf("连亏 2 笔应触发 24h 冷却, 实际 %v", d)
	}
}

// TestClosePositionDiscard_标记一次性
// 一次性标记必须在调用后清掉 —— 泄漏会把后续正常平仓的连亏口径也豁免掉。
func TestClosePositionDiscard_标记一次性(t *testing.T) {
	e := &Executor{
		positions:    map[string]*Position{},
		cooldowns:    map[string]time.Time{},
		recentCloses: map[string]int64{},
	}
	_ = e.ClosePositionDiscard("NOPE-USDT-SWAP") // 无持仓: 立即报错, 但标记必须已清
	if e.discardCdOnce["NOPE-USDT-SWAP"] {
		t.Fatal("discardCdOnce 必须一次性清除")
	}
}
