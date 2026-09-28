package contract

import "testing"

func TestNewSignalSideLock(t *testing.T) {
	ex := ExecParams{SLAtr: 8, TPAtr: 24, MaxHoldMin: 240}
	if _, err := NewSignal("lr_short", SideSell, "BTC-USDT-SWAP", SideBuy, 0.2, ex, "", 0, 1); err == nil {
		t.Fatal("lr_short must not emit buy")
	}
	if _, err := NewSignal("lgb_long", SideBuy, "BTC-USDT-SWAP", SideSell, 0.8, ex, "", 0, 1); err == nil {
		t.Fatal("lgb_long must not emit sell")
	}
	sig, err := NewSignal("lgb_long", SideBuy, "BTC-USDT-SWAP", SideBuy, 0.8, ex, "ok", 0, 1)
	if err != nil || sig.Side != SideBuy {
		t.Fatalf("valid long rejected: %v", err)
	}
	if _, err := NewSignal("x", SideBuy, "S", SideBuy, 1.5, ex, "", 0, 1); err == nil {
		t.Fatal("score>1 must fail")
	}
}

// TestNewSignalSideLockNotBypassable [审计#12] 合法侧由 strategy 名决定,
// 调用方谎报 strategySide 不能绕过串侧锁。
func TestNewSignalSideLockNotBypassable(t *testing.T) {
	ex := ExecParams{SLAtr: 8, TPAtr: 24, MaxHoldMin: 240}
	// lr_short 是空头策略: 即使 strategySide 谎报为 buy 也不允许 buy
	if _, err := NewSignal("lr_short", SideBuy, "BTC-USDT-SWAP", SideBuy, 0.2, ex, "", 0, 1); err == nil {
		t.Fatal("lr_short must not emit buy even when strategySide lies")
	}
	// lgb_long 是多头策略: 即使 strategySide 谎报为 sell 也不允许 sell
	if _, err := NewSignal("lgb_long", SideSell, "BTC-USDT-SWAP", SideSell, 0.8, ex, "", 0, 1); err == nil {
		t.Fatal("lgb_long must not emit sell even when strategySide lies")
	}
	// 声明侧与名字不一致也必须拒绝
	if _, err := NewSignal("lr_short", SideBuy, "BTC-USDT-SWAP", SideSell, 0.2, ex, "", 0, 1); err == nil {
		t.Fatal("strategySide conflicting with strategy name must fail")
	}
	// 合法调用仍应成功
	sig, err := NewSignal("lr_short", SideSell, "BTC-USDT-SWAP", SideSell, 0.2, ex, "ok", 0, 1)
	if err != nil || sig.Side != SideSell {
		t.Fatalf("valid short rejected: %v", err)
	}
}
