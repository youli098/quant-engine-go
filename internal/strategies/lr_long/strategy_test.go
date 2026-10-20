package lr_long

import (
	"testing"

	"quant-engine/internal/contract"
)

// TestBandOK 边界口径: 下含上不含 (0.6499✗ / 0.65✓ / 0.8999✓ / 0.90✗)
func TestBandOK(t *testing.T) {
	lo, hi := 0.65, 0.90
	cases := []struct {
		p    float64
		want bool
		why  string
	}{
		{0.0, false, "below"},
		{0.6499, false, "below"},
		{0.65, true, ""},
		{0.70, true, ""},
		{0.8999, true, ""},
		{0.90, false, "hot"},
		{0.95, false, "hot"},
	}
	for _, c := range cases {
		ok, why := bandOK(c.p, lo, hi)
		if ok != c.want || why != c.why {
			t.Fatalf("bandOK(%.4f) = (%v,%q), want (%v,%q)", c.p, ok, why, c.want, c.why)
		}
	}
	// hi<=0 = 不封顶
	if ok, _ := bandOK(0.99, lo, 0); !ok {
		t.Fatal("hi<=0 must not cap")
	}
}

// TestSideLock lr_long 命名锁死 buy (contract.strategySideOf _long 后缀规则)
func TestSideLock(t *testing.T) {
	if got := (&Strategy{}).Side(); got != contract.SideBuy {
		t.Fatalf("Side() = %q, want buy", got)
	}
	if got := (&Strategy{}).Name(); got != "lr_long" {
		t.Fatalf("Name() = %q, want lr_long", got)
	}
	// NewSignal 串侧锁: sell 必须拒
	if _, err := contract.NewSignal("lr_long", contract.SideBuy, "BTC-USDT-SWAP", contract.SideSell, 0.8, contract.ExecParams{}, "r", 1, 1); err == nil {
		t.Fatal("sell must be rejected for lr_long")
	}
	if _, err := contract.NewSignal("lr_long", contract.SideBuy, "BTC-USDT-SWAP", contract.SideBuy, 0.8, contract.ExecParams{}, "r", 1, 1); err != nil {
		t.Fatalf("buy must pass: %v", err)
	}
}

// TestExecPassthrough 几何参数(扫参定案 SL16/TP24/180min) 逐字透传
func TestExecPassthrough(t *testing.T) {
	e := contract.ExecParams{SLAtr: 16, SLCapPct: 8, TPAtr: 24, MaxHoldMin: 180}
	s := &Strategy{exec: e, lo: 0.65, hi: 0.90}
	got := s.Exec()
	if got.SLAtr != 16 || got.TPAtr != 24 || got.MaxHoldMin != 180 || got.SLCapPct != 8 {
		t.Fatalf("Exec() = %+v, want SL16/TP24/180/cap8", got)
	}
	if s.Threshold() != 0.65 {
		t.Fatalf("Threshold() = %v", s.Threshold())
	}
}

// TestNilSafe 空实例不 panic
func TestNilSafe(t *testing.T) {
	var s *Strategy
	if s.Evaluate(contract.MarketCtx{}) != nil {
		t.Fatal("nil strategy must return nil")
	}
	if s.Enabled() {
		t.Fatal("nil strategy must be disabled")
	}
}
