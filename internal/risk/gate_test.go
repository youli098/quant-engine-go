package risk

import (
	"testing"

	"quant-engine/internal/contract"
)

// mctx 带足量平坦K线的上下文: chase门要求>=73根5m数据(数据不足fail-closed禁空),
// 测试夹具必须像生产一样有历史, 否则测的是fail-open而非目标行为。
func mctx() contract.MarketCtx {
	cs := make([]contract.OHLC, 80)
	for i := range cs {
		cs[i] = contract.OHLC{Open: 1, High: 1, Low: 1, Close: 1}
	}
	return contract.MarketCtx{C5m: cs}
}

func TestSideLock(t *testing.T) {
	p := NewPipeline(Default())
	sig, err := contract.NewSignal("lr_short", contract.SideSell, "X", contract.SideSell, 0.2, contract.ExecParams{}, "", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	ok, _ := p.Check(sig, &PortfolioState{}, mctx(), false)
	if !ok {
		t.Fatal("sell should pass")
	}
	// forge buy from lr_short via raw struct (bypass NewSignal) must be blocked
	bad := &contract.Signal{Strategy: "lr_short", Side: contract.SideBuy, Symbol: "X"}
	ok, reason := p.Check(bad, &PortfolioState{}, mctx(), false)
	if ok {
		t.Fatal("forged buy must fail")
	}
	if reason == "" {
		t.Fatal("need reason")
	}
}

func TestChaseShortDefaultOn6h20(t *testing.T) {
	// [2026-10-04 语义换代] 旧A/B(chase_short必须默认关)针对的是 1h/4h>1.5% 旧语义(确为输家)。
	// 新语义=前6h>20%禁空已换代验证(187天对账 914→863笔 连乘1362→4980x), 默认开。
	cfg := Default()
	if !cfg.ChaseShort {
		t.Fatal("chase_short must default on (6h>20% 语义, 2026-10-04 回测 3.66x)")
	}
	if cfg.ChaseShortPct != 20 {
		t.Fatalf("chase_short_pct must be 20, got %v", cfg.ChaseShortPct)
	}
	if cfg.VolGateK != 0 {
		t.Fatal("vol gate default off")
	}
	p := NewPipeline(cfg)
	sig := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "X", Score: 0.2}
	// 温和动量(+5%/6h): 不拦
	cs := make([]contract.OHLC, 80)
	for i := range cs {
		cs[i] = contract.OHLC{Ts: int64(i) * 300000, Close: 100 + 0.07*float64(i)}
	}
	ok, _ := p.Check(sig, &PortfolioState{}, contract.MarketCtx{NowMs: int64(79) * 300000, C5m: cs, Backtest: true}, false)
	if !ok {
		t.Fatal("mild momentum short must pass")
	}
	// 极端拉升(+25%/6h): 拦
	for i := range cs {
		cs[i] = contract.OHLC{Ts: int64(i) * 300000, Close: 100 + 0.35*float64(i)}
	}
	ok2, reason := p.Check(sig, &PortfolioState{}, contract.MarketCtx{NowMs: int64(79) * 300000, C5m: cs, Backtest: true}, false)
	if ok2 {
		t.Fatal("extreme chase short must be blocked")
	}
	if reason == "" {
		t.Fatal("need reason")
	}
}

func TestBtcUpPauseShort(t *testing.T) {
	p := NewPipeline(Default())
	sig := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "X", Score: 0.2}
	st := &PortfolioState{BtcDayOpen: 100, BtcPrice: 103} // +3%
	ok, reason := p.Check(sig, st, mctx(), false)
	if ok {
		t.Fatal("should pause short on BTC +3%")
	}
	if reason == "" {
		t.Fatal("need reason")
	}
	st.BtcPrice = 101 // +1%
	ok, _ = p.Check(sig, st, mctx(), false)
	if !ok {
		t.Fatal("BTC +1% should allow short")
	}
	// 多头不受影响
	lg := &contract.Signal{Strategy: "lgb_long", Side: contract.SideBuy, Symbol: "X", Score: 0.8}
	st.BtcPrice = 120
	ok, _ = p.Check(lg, st, mctx(), false)
	if !ok {
		t.Fatal("long must ignore btc short pause")
	}
}

func TestConflictDrop(t *testing.T) {
	p := NewPipeline(Default())
	sig := &contract.Signal{Strategy: "lgb_long", Side: contract.SideBuy, Symbol: "X", Score: 0.9}
	ok, _ := p.Check(sig, &PortfolioState{}, mctx(), true)
	if ok {
		t.Fatal("conflict must drop")
	}
	// #25 conflictGate 必须走 Allow(), 且非 conflict 放行
	ok, reason := p.Check(sig, &PortfolioState{}, mctx(), false)
	if !ok {
		t.Fatalf("no-conflict must pass, reason=%q", reason)
	}
	// 直接测 Allow() 语义 (不再靠类型断言旁路)
	g := conflictGate{on: true}
	if ok, _ := g.Allow(sig, &PortfolioState{}, mctx()); !ok {
		t.Fatal("Allow without conflict flag must pass")
	}
	if ok, _ := g.Allow(sig, &PortfolioState{Conflict: true}, mctx()); ok {
		t.Fatal("Allow with conflict flag must block")
	}
}

// #26 SideLock=false 时不应全拒; 门关闭 = 放行 (与其它 Enabled()=false 一致)
func TestSideLockDisabledAllows(t *testing.T) {
	cfg := Default()
	cfg.SideLock = false
	p := NewPipeline(cfg)
	sig, err := contract.NewSignal("lr_short", contract.SideSell, "X", contract.SideSell, 0.2, contract.ExecParams{}, "", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	ok, reason := p.Check(sig, &PortfolioState{}, mctx(), false)
	if !ok {
		t.Fatalf("side_lock off must allow (gate disabled=pass), got reason=%q", reason)
	}
	// 默认配置仍锁侧
	p2 := NewPipeline(Default())
	if ok, _ := p2.Check(sig, &PortfolioState{}, mctx(), false); !ok {
		t.Fatal("default side_lock on: valid sell must pass")
	}
}
