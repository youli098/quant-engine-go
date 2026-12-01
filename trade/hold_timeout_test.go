package trade

import "testing"

// [2026-10-21 超时口径修复] 策略声明值(HoldFixed)必须压过 MAX_HOLD_MIN env 全局覆盖——
// 修复前 env(lr_short pack=360)无条件碾压一切, config.lr_long.hold_min=180 从未生效。
func TestHoldMaxMinFor_策略声明值权威(t *testing.T) {
	e := &Executor{}

	t.Setenv("MAX_HOLD_MIN", "360")
	t.Setenv("HOLD_SCALE", "1.0")

	// lr_long 声明 180: 必须 180, 不被 env 360 / ATR分桶(2.5→50)碾压
	pLong := &Position{Side: "buy", HoldMaxMin: 180, HoldFixed: true, EntryATR: 2.5}
	if got := e.holdMaxMinFor(pLong); got != 180 {
		t.Fatalf("HoldFixed 多单应=180, got %d", got)
	}
	// lr_short 声明 360
	pShort := &Position{Side: "sell", HoldMaxMin: 360, HoldFixed: true}
	if got := e.holdMaxMinFor(pShort); got != 360 {
		t.Fatalf("HoldFixed 空单应=360, got %d", got)
	}
	// 未声明(旧MR路径): 走旧链最终吃 env → 360(行为与修复前一致)
	pLegacy := &Position{Side: "buy", HoldMaxMin: 90, HoldFixed: false}
	if got := e.holdMaxMinFor(pLegacy); got != 360 {
		t.Fatalf("未声明持仓旧链应吃 env=360, got %d", got)
	}
	pLegacyATR := &Position{Side: "buy", HoldMaxMin: 90, HoldFixed: false, EntryATR: 2.5}
	if got := e.holdMaxMinFor(pLegacyATR); got != 360 {
		t.Fatalf("未声明多单(带ATR分桶)旧链最终也应=360, got %d", got)
	}
	// [2026-10-21 用户拍板] 恢复仓/手动仓同口径: 多180/空360(HoldFixed), 常量钉死
	if recoveredHoldMinLong != 180 || recoveredHoldMinShort != 1080 {
		t.Fatalf("恢复仓超时常量被改: 多=%d 空=%d, want 180/1080", recoveredHoldMinLong, recoveredHoldMinShort)
	}
	pRecvLong := &Position{Side: "buy", HoldMaxMin: recoveredHoldMinLong, HoldFixed: true}
	if got := e.holdMaxMinFor(pRecvLong); got != 180 {
		t.Fatalf("恢复仓多单应=180, got %d", got)
	}
	pRecvShort := &Position{Side: "sell", HoldMaxMin: recoveredHoldMinShort, HoldFixed: true}
		if got := e.holdMaxMinFor(pRecvShort); got != 1080 {
			t.Fatalf("恢复仓空单应=1080, got %d", got)
		}
}

// 无 env 时旧链完整生效: ATR分桶(2.5→50)×HOLD_SCALE 0.75 = 37。
func TestHoldMaxMinFor_旧链分桶缩放(t *testing.T) {
	e := &Executor{}
	t.Setenv("MAX_HOLD_MIN", "")
	t.Setenv("HOLD_SCALE", "0.75")

	p := &Position{Side: "buy", HoldMaxMin: 90, HoldFixed: false, EntryATR: 2.5}
	if got := e.holdMaxMinFor(p); got != 37 {
		t.Fatalf("旧链 50*0.75 应=37, got %d", got)
	}
	// HoldFixed 不吃缩放
	pf := &Position{Side: "buy", HoldMaxMin: 180, HoldFixed: true, EntryATR: 2.5}
	if got := e.holdMaxMinFor(pf); got != 180 {
		t.Fatalf("HoldFixed 不应被 HOLD_SCALE 缩放, got %d", got)
	}
}
