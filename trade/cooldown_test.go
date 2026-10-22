package trade

import (
	"testing"
	"time"
)

// TestSetCooldownByPnl_亏损给足冷却
//
// 回归 07-31 实盘事故：BEAT 19:20:46 止损平掉（-4.07%），19:20:54 隔 8 秒
// 就反手又开一笔，30 秒后信号反转再亏一次，两笔合计 -$2.26。
// 根因是 51023（OCO/强平已成交）那条平仓路径只 delete 持仓、不设冷却。
func TestSetCooldownByPnl_亏损给足冷却(t *testing.T) {
	e := &Executor{
		positions:   map[string]*Position{},
		cooldowns:   map[string]time.Time{},
		recentCloses: map[string]int64{},
	}
	before := time.Now()
	e.setCooldownByPnl("BEAT-USDT-SWAP", -0.0407, "sell") // -4.07%

	until, ok := e.cooldowns["BEAT-USDT-SWAP"]
	if !ok {
		t.Fatal("亏损平仓后必须设冷却")
	}
	d := until.Sub(before)
	if d < 14*time.Minute || d > 16*time.Minute {
		t.Fatalf("亏损冷却应约 15 分钟，实际 %v", d)
	}
}

func TestSetCooldownByPnl_盈利短冷却(t *testing.T) {
	e := &Executor{
		positions:   map[string]*Position{},
		cooldowns:   map[string]time.Time{},
		recentCloses: map[string]int64{},
	}
	before := time.Now()
	e.setCooldownByPnl("CAP-USDT-SWAP", 0.0292, "sell") // +2.92%

	d := e.cooldowns["CAP-USDT-SWAP"].Sub(before)
	if d < 2*time.Minute || d > 4*time.Minute {
		t.Fatalf("盈利冷却应约 3 分钟（=1根5m），实际 %v", d)
	}
}

// TestIsCooldown_冷却期内拒绝开仓
//
// 冷却写进去必须真的能拦住开仓，否则设了也没用。
func TestIsCooldown_冷却期内拒绝开仓(t *testing.T) {
	e := &Executor{
		positions:   map[string]*Position{},
		cooldowns:   map[string]time.Time{},
		recentCloses: map[string]int64{},
	}
	const sym = "BEAT-USDT-SWAP"

	// 亏损平仓 → 8 秒后（事故里的实际间隔）必须还在冷却中
	e.setCooldownByPnl(sym, -0.0407, "sell")
	if !e.IsInCooldown(sym) {
		t.Fatal("亏损平仓后 8 秒内必须仍在冷却，否则会立刻反手重开")
	}

	// 冷却到期后放行
	e.mu.Lock()
	e.cooldowns[sym] = time.Now().Add(-1 * time.Second)
	e.mu.Unlock()
	if e.IsInCooldown(sym) {
		t.Fatal("冷却已过期应放行")
	}
}

// TestSetCooldownByPnl_多单亏损给4小时
//
// [10-22] 回测(真实成本, lr_long 现役几何): 同币平仓后 30分-2h 内重开,
// 胜率仅 6%(上次止损)/8%(上次盈利), 合计 -563U; 4h 冷却使多单 -477.3 -> +72.2U。
// 实盘 GRVT: 09:13 止损 -16.59 后 10:47 重开(间隔 1.5h)再亏 -33.14, 4h 冷却可拦。
func TestSetCooldownByPnl_多单亏损给4小时(t *testing.T) {
	e := &Executor{
		positions:    map[string]*Position{},
		cooldowns:    map[string]time.Time{},
		recentCloses: map[string]int64{},
	}
	before := time.Now()
	e.setCooldownByPnl("GRVT-USDT-SWAP", -0.0826, "buy")
	d := e.cooldowns["GRVT-USDT-SWAP"].Sub(before)
	if d < 4*time.Hour-time.Minute || d > 4*time.Hour+time.Minute {
		t.Fatalf("多单亏损冷却应约 4 小时, 实际 %v", d)
	}
}

// TestSetCooldownByPnl_空单亏损仍15分钟
//
// 空单反向证据: 止损后 4-8h 重开每笔 +544bp(胜率76%)是最好的档,
// 任何冷却都使空单 -10.6%~-27.8%, 故 4h 冷却绝不能套到空单上。
func TestSetCooldownByPnl_空单亏损仍15分钟(t *testing.T) {
	e := &Executor{
		positions:    map[string]*Position{},
		cooldowns:    map[string]time.Time{},
		recentCloses: map[string]int64{},
	}
	before := time.Now()
	e.setCooldownByPnl("DOOD-USDT-SWAP", -0.0756, "sell")
	d := e.cooldowns["DOOD-USDT-SWAP"].Sub(before)
	if d < 14*time.Minute || d > 16*time.Minute {
		t.Fatalf("空单亏损冷却仍应 15 分钟(冷却伤空单利润), 实际 %v", d)
	}
}
