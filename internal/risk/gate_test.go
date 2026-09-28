package risk

import (
	"testing"

	"quant-engine/internal/contract"
)

func TestSideLock(t *testing.T) {
	p := NewPipeline(Default())
	sig, err := contract.NewSignal("lr_short", contract.SideSell, "X", contract.SideSell, 0.2, contract.ExecParams{}, "", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	ok, _ := p.Check(sig, &PortfolioState{}, contract.MarketCtx{}, false)
	if !ok {
		t.Fatal("sell should pass")
	}
	// forge buy from lr_short via raw struct (bypass NewSignal) must be blocked
	bad := &contract.Signal{Strategy: "lr_short", Side: contract.SideBuy, Symbol: "X"}
	ok, reason := p.Check(bad, &PortfolioState{}, contract.MarketCtx{}, false)
	if ok {
		t.Fatal("forged buy must fail")
	}
	if reason == "" {
		t.Fatal("need reason")
	}
}

func TestChaseShortDefaultOff(t *testing.T) {
	cfg := Default()
	if cfg.ChaseShort {
		t.Fatal("chase_short must default off (A/B lost)")
	}
	if cfg.VolGateK != 0 {
		t.Fatal("vol gate default off")
	}
	p := NewPipeline(cfg)
	sig := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "X", Score: 0.2}
	cs := make([]contract.OHLC, 60)
	for i := range cs {
		cs[i] = contract.OHLC{Ts: int64(i) * 300000, Close: float64(100 + i)}
	}
	// 拉升中也不应拦 (门关)
	ok, _ := p.Check(sig, &PortfolioState{}, contract.MarketCtx{NowMs: int64(59) * 300000, C5m: cs}, false)
	if !ok {
		t.Fatal("chase gate must be off by default")
	}
}

func TestBtcUpPauseShort(t *testing.T) {
	p := NewPipeline(Default())
	sig := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "X", Score: 0.2}
	st := &PortfolioState{BtcDayOpen: 100, BtcPrice: 103} // +3%
	ok, reason := p.Check(sig, st, contract.MarketCtx{}, false)
	if ok {
		t.Fatal("should pause short on BTC +3%")
	}
	if reason == "" {
		t.Fatal("need reason")
	}
	st.BtcPrice = 101 // +1%
	ok, _ = p.Check(sig, st, contract.MarketCtx{}, false)
	if !ok {
		t.Fatal("BTC +1% should allow short")
	}
	// 多头不受影响
	lg := &contract.Signal{Strategy: "lgb_long", Side: contract.SideBuy, Symbol: "X", Score: 0.8}
	st.BtcPrice = 120
	ok, _ = p.Check(lg, st, contract.MarketCtx{}, false)
	if !ok {
		t.Fatal("long must ignore btc short pause")
	}
}

func TestConflictDrop(t *testing.T) {
	p := NewPipeline(Default())
	sig := &contract.Signal{Strategy: "lgb_long", Side: contract.SideBuy, Symbol: "X", Score: 0.9}
	ok, _ := p.Check(sig, &PortfolioState{}, contract.MarketCtx{}, true)
	if ok {
		t.Fatal("conflict must drop")
	}
	// #25 conflictGate 必须走 Allow(), 且非 conflict 放行
	ok, reason := p.Check(sig, &PortfolioState{}, contract.MarketCtx{}, false)
	if !ok {
		t.Fatalf("no-conflict must pass, reason=%q", reason)
	}
	// 直接测 Allow() 语义 (不再靠类型断言旁路)
	g := conflictGate{on: true}
	if ok, _ := g.Allow(sig, &PortfolioState{}, contract.MarketCtx{}); !ok {
		t.Fatal("Allow without conflict flag must pass")
	}
	if ok, _ := g.Allow(sig, &PortfolioState{Conflict: true}, contract.MarketCtx{}); ok {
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
	ok, reason := p.Check(sig, &PortfolioState{}, contract.MarketCtx{}, false)
	if !ok {
		t.Fatalf("side_lock off must allow (gate disabled=pass), got reason=%q", reason)
	}
	// 默认配置仍锁侧
	p2 := NewPipeline(Default())
	if ok, _ := p2.Check(sig, &PortfolioState{}, contract.MarketCtx{}, false); !ok {
		t.Fatal("default side_lock on: valid sell must pass")
	}
}
