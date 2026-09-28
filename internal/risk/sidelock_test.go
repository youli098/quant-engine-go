package risk

import (
	"testing"

	"quant-engine/internal/contract"
)

func TestSideLockGate_LGBLongR12(t *testing.T) {
	g := sideLockGate{on: true}
	sig, err := contract.NewSignal("lgb_long_r12", contract.SideBuy, "BTC-USDT-SWAP", contract.SideBuy, 0.9, contract.ExecParams{}, "r", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := g.Allow(sig, &PortfolioState{}, contract.MarketCtx{}); !ok {
		t.Fatal("buy signal must pass sideLockGate")
	}
	// 直接构造 sell 侧 (NewSignal 会拦, 这里测 gate 本身)
	sig2 := &contract.Signal{Strategy: "lgb_long_r12", Side: contract.SideSell}
	if ok, _ := g.Allow(sig2, &PortfolioState{}, contract.MarketCtx{}); ok {
		t.Fatal("sell must be blocked by sideLockGate for lgb_long_r12")
	}
}
