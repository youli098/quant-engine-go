package trade

import (
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// 3-16 风控门输入快照
// ---------------------------------------------------------------------------
//
// engine/v2_bridge.go 此前把 risk.PortfolioState 写死成
// {Held:{}, CdUntil:{}, Equity:10}，于是 config.flex.json 里开着的
// loss_cooldown 门（读 Held / CdUntil）永远放行，实际等于没开。

func TestRiskStateSnapshot_持仓与冷却都能被读到(t *testing.T) {
	now := time.Now()
	e := &Executor{
		positions:  map[string]*Position{},
		cooldowns:  map[string]time.Time{},
		blacklist:  map[string]time.Time{},
		lossStreak: map[string]int{},
	}

	e.positions["HELD-USDT-SWAP"] = &Position{Symbol: "HELD-USDT-SWAP", Filled: true}
	// 未成交挂单也算"已持有"：本地一有记录就不能再开第二张
	e.positions["PENDING-USDT-SWAP"] = &Position{Symbol: "PENDING-USDT-SWAP", Filled: false}
	e.cooldowns["COOL-USDT-SWAP"] = now.Add(5 * time.Minute)
	// 黑名单更久，CdUntil 必须取较晚的那个
	e.blacklist["COOL-USDT-SWAP"] = now.Add(30 * time.Minute)
	e.lossStreak["LOSS-USDT-SWAP"] = 2

	held, cdUntil, streak, openCount := e.RiskStateSnapshot()

	if !held["HELD-USDT-SWAP"] || !held["PENDING-USDT-SWAP"] {
		t.Fatalf("持仓与未成交挂单都必须算 held: %+v", held)
	}
	if held["COOL-USDT-SWAP"] {
		t.Fatal("只冷却没持仓的币不该进 held")
	}
	if openCount != 2 {
		t.Fatalf("openCount 应为 2，实际 %d", openCount)
	}
	want := now.Add(30 * time.Minute).UnixMilli()
	if got := cdUntil["COOL-USDT-SWAP"]; got != want {
		t.Fatalf("CdUntil 应取黑名单(较晚)时刻 %d，实际 %d", want, got)
	}
	if streak["LOSS-USDT-SWAP"] != 2 {
		t.Fatalf("连亏次数应透传，实际 %d", streak["LOSS-USDT-SWAP"])
	}
}

// TestRiskStateSnapshot_空表不返回nil
//
// 门里对 nil map 做读操作虽然不 panic，但返回 nil 会让"到底是没有数据还是
// 数据为空"无法区分；且调用方若忘记判空直接写就会 panic。
func TestRiskStateSnapshot_空表不返回nil(t *testing.T) {
	e := &Executor{
		positions:  map[string]*Position{},
		cooldowns:  map[string]time.Time{},
		blacklist:  map[string]time.Time{},
		lossStreak: map[string]int{},
	}
	held, cdUntil, streak, n := e.RiskStateSnapshot()
	if held == nil || cdUntil == nil || streak == nil {
		t.Fatal("三个 map 都必须非 nil")
	}
	if n != 0 {
		t.Fatalf("openCount 应为 0，实际 %d", n)
	}
}
