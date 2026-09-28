package contract

import "testing"

func TestStrategySideOf_LGBLongR12(t *testing.T) {
	side, ok := strategySideOf("lgb_long_r12")
	if !ok || side != SideBuy {
		t.Fatalf("lgb_long_r12 must lock SideBuy, got %q ok=%v", side, ok)
	}
	// NewSignal: buy 通过, sell 拒绝
	if _, err := NewSignal("lgb_long_r12", SideBuy, "BTC-USDT-SWAP", SideBuy, 0.9, ExecParams{}, "r", 1, 1); err != nil {
		t.Fatalf("buy must pass: %v", err)
	}
	if _, err := NewSignal("lgb_long_r12", SideBuy, "BTC-USDT-SWAP", SideSell, 0.9, ExecParams{}, "r", 1, 1); err == nil {
		t.Fatal("sell must be rejected for lgb_long_r12")
	}
}
