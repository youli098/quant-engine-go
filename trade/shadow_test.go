package trade

import (
	"os"
	"testing"
	"time"

	"quant-engine/okx"
)

// [2026-10-26 纯影子·占床] 行为级回归: 影子仓必须占床、按触发价结算、复用生产冷却/连亏状态机。
func newShadowExec(maxPos int) *Executor {
	e := NewExecutor(&okx.Client{}, maxPos, 0.0005, 2, 4, 180, 360, 1.5)
	SetObserveOnly(true)
	return e
}

// 1) 影子仓真的占床: 4 张床占满后第 5 个必须被拒(这是"和实盘一模一样"的核心)
func TestShadowOccupiesBeds(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	syms := []string{"A-USDT-SWAP", "B-USDT-SWAP", "C-USDT-SWAP", "D-USDT-SWAP"}
	for _, s := range syms {
		if err := e.OpenShadowPosition(s, "sell", 10, 100, 12, 24, 10, 360); err != nil {
			t.Fatalf("开影子仓 %s 失败: %v", s, err)
		}
	}
	if n := len(e.GetPositions()); n != 4 {
		t.Fatalf("影子仓应占满 4 床, 实际 %d", n)
	}
	if err := e.OpenShadowPosition("E-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360); err == nil {
		t.Fatal("满仓后第 5 个影子仓必须被拒(否则影子单量会多于实盘)")
	}
	// 一币一仓
	if err := e.OpenShadowPosition(syms[0], "sell", 10, 100, 12, 24, 10, 360); err == nil {
		t.Fatal("同币重复开影子仓必须被拒")
	}
}

// 2) 止损按触发价 + 0.3pp 穿仓结算, 且平仓后释放床位
func TestShadowStopLossSettlement(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("X-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360); err != nil {
		t.Fatal(err)
	}
	p := e.positions["X-USDT-SWAP"]
	if p == nil || !p.Shadow {
		t.Fatal("影子仓未写入 positions 表")
	}
	wantSL := 100 * 1.12
	if diff := p.StopLoss - wantSL; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("空单止损价应为 112, 实际 %v", p.StopLoss)
	}
	mv := p.StopLoss/p.EntryPrice - 1
	e.shadowClose(p, "影子OCO止损", p.EntryPrice*(1+mv+0.003))
	if n := len(e.GetPositions()); n != 0 {
		t.Fatalf("平仓后床位数应为 0, 实际 %d", n)
	}
	n, sum, pf, wr := e.ShadowStats()
	// 期望: -(12% + 0.3pp 穿仓) - 0.1% 费 = -12.40%
	if n != 1 || sum > -12.2 || sum < -12.6 {
		t.Fatalf("止损结算异常: n=%d sum=%.3f%% (期望≈-12.40%%)", n, sum)
	}
	if pf != 0 || wr != 0 {
		t.Fatalf("亏损单应使 PF=0 胜率=0, 实际 pf=%.2f wr=%.2f", pf, wr)
	}
}

// 3) 止盈按 TP 价结算; 盈利单要计入 PF/胜率
func TestShadowTakeProfitSettlement(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("Y-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360); err != nil {
		t.Fatal(err)
	}
	p := e.positions["Y-USDT-SWAP"]
	if tp := p.TakeProfit; tp > 100*0.77 || tp < 100*0.75 {
		t.Fatalf("空单止盈价应≈76, 实际 %v", tp)
	}
	e.shadowClose(p, "影子OCO止盈", p.TakeProfit)
	n, sum, pf, wr := e.ShadowStats()
	if n != 1 || sum < 23.8 || sum > 24.0 {
		t.Fatalf("止盈结算异常: n=%d sum=%.3f%% (期望≈23.9%%)", n, sum)
	}
	if wr != 1 || pf < 50 {
		t.Fatalf("盈利单应胜率100%%/PF=99, 实际 wr=%.2f pf=%.2f", wr, pf)
	}
}

// 4) 平仓后必须写生产冷却(亏 15min), 且连亏 2 笔 -> 该币 24h 冷却(与实盘同一状态机)
func TestShadowCloseFeedsProductionCooldown(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	for i := 0; i < 2; i++ {
		if err := e.OpenShadowPosition("Z-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360); err != nil {
			t.Fatal(err)
		}
		p := e.positions["Z-USDT-SWAP"]
		e.shadowClose(p, "影子OCO止损", 112.5)
	}
	e.mu.RLock()
	until := e.cooldowns["Z-USDT-SWAP"]
	streak := e.lossStreak["Z-USDT-SWAP"]
	e.mu.RUnlock()
	if streak != 0 {
		t.Fatalf("连亏 2 笔后计数应清零(已进冷却), 实际 %d", streak)
	}
	if d := time.Until(until); d < 23*time.Hour {
		t.Fatalf("连亏 2 笔应触发 24h 冷却, 实际剩余 %v", d)
	}
}

// 5) 非观察模式时 CheckShadowPositions 必须完全不动作(不能给真仓乱结算)
func TestCheckShadowPositionsNoopWhenLive(t *testing.T) {
	e := newShadowExec(4)
	SetObserveOnly(false)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("W-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360); err != nil {
		t.Fatal(err)
	}
	e.CheckShadowPositions() // 非影子模式: 直接返回, 不会调 ticker/null client
	if n := len(e.GetPositions()); n != 1 {
		t.Fatalf("非观察模式下不应结算影子仓, 实际持仓 %d", n)
	}
}
// 6) 影子账户: 虚拟启动资金(默认100U) — 不读真实权益, 盈亏滚进影子权益, 平仓释放保证金
func TestShadowVirtualAccount(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	SetShadowStartEquity(100)
	e.shadowInited = false // 强制按虚拟资金新开(避免读到磁盘上的历史影子账)

	eq, used := e.ShadowAccount()
	if eq != 100 || used != 0 {
		t.Fatalf("影子账户应以虚拟 100U 起账, 实际 eq=%.2f used=%.2f", eq, used)
	}
	// 手工塞一个影子仓: 名义 100U(10张 × 价10 × ctVal1), 已占保证金 25U
	e.mu.Lock()
	e.shadowMarginUsed = 25
	e.positions["V-USDT-SWAP"] = &Position{
		Symbol: "V-USDT-SWAP", Side: "sell", EntryPrice: 10, Size: 10, CtVal: 1,
		StopLoss: 11.2, TakeProfit: 7.6, Filled: true, FilledAt: time.Now(),
		HoldMaxMin: 360, Shadow: true, ShadowMargin: 25, AlgoID: "SHADOW",
	}
	e.mu.Unlock()

	e.shadowClose(e.positions["V-USDT-SWAP"], "影子OCO止盈", 9.5) // 空单 +4.9% 净
	eq2, used2 := e.ShadowAccount()
	if eq2 < 104.8 || eq2 > 105.0 {
		t.Fatalf("影子权益应滚到≈104.9, 实际 %.3f", eq2)
	}
	if used2 != 0 {
		t.Fatalf("平仓后应释放全部保证金, 实际 used=%.2f", used2)
	}
}

// 7) 回撤刹车取值源: 观察模式必须用影子峰值(不能拿真账户峰值压影子, 否则永远在刹车)
func TestShadowPeakIsolatedFromReal(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	SetShadowStartEquity(100)
	e.shadowInited = false
	if p := e.ShadowPeakOr(300); p != 100 {
		t.Fatalf("观察模式应返回影子峰值100, 实际 %v", p)
	}
	// 一笔 +4.9% 盈利 → 影子权益/峰值 104.9
	e.mu.Lock()
	e.positions["P-USDT-SWAP"] = &Position{
		Symbol: "P-USDT-SWAP", Side: "sell", EntryPrice: 10, Size: 10, CtVal: 1,
		StopLoss: 11.2, TakeProfit: 7.6, Filled: true, FilledAt: time.Now(),
		HoldMaxMin: 360, Shadow: true, ShadowMargin: 20, AlgoID: "SHADOW",
	}
	e.mu.Unlock()
	e.shadowClose(e.positions["P-USDT-SWAP"], "影子OCO止盈", 9.5)
	if p := e.ShadowPeakOr(300); p < 104.8 || p > 105.0 {
		t.Fatalf("影子峰值应≈104.9, 实际 %v", p)
	}
	// 非观察模式: 用真实峰值
	SetObserveOnly(false)
	if p := e.ShadowPeakOr(300); p != 300 {
		t.Fatalf("非观察模式应返回真实峰值300, 实际 %v", p)
	}
}
