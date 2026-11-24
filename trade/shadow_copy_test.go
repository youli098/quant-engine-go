package trade

import (
	"testing"
	"time"
)

// newShadowTestExecutor 造一个够用的 Executor(只初始化影子结算会碰到的容器)。
// 生产实例由 NewExecutor 构造；单测需手工补齐 map，否则 shadowClose 里的
// 冷却/连亏记账会在 nil map 上 panic。
func newShadowTestExecutor() *Executor {
	SetObserveOnly(true) // 影子模式: 冷却/连亏只活在内存, 不落盘
	return &Executor{
		positions:    map[string]*Position{},
		shadowPos:    map[string]*Position{},   // [2026-11-24 分表] 影子仓独立表
		cooldowns:    map[string]time.Time{},
		lossStreak:   map[string]int{},
		coinDayLoss:  map[string]float64{},
		blacklist:    map[string]time.Time{},
		recentCloses: map[string]int64{},
		fee:          0.0005,
	}
}

// TestShadowTryExitAcceptsCopy 影子出场必须能接受"持仓副本"。
//
// 事故(2026-10-27): engine_core.go wsOnPrice 与 engine_price.go 都传 *pos 的副本,
// 而 ShadowTryExit / shadowClose 原来用 `cur != p` 做指针身份校验 → 副本永远不相等
// → 影子仓的 SL/TP **一次都没触发过**。实测 DOOD 空单止损 0.002212, 价格冲到
// 0.002311(反向 +17%) 仍在持仓, 浮亏 -85U, 且没有任何 [影子平仓] 日志。
func TestShadowTryExitAcceptsCopy(t *testing.T) {
	e := newShadowTestExecutor()
	now := time.Now().Add(-time.Hour)
	real := &Position{
		Symbol: "DOOD-USDT-SWAP", Side: "sell", Shadow: true,
		EntryPrice: 0.001975, Size: 253, CtVal: 1000,
		StopLoss: 0.002212, TakeProfit: 0,
		Filled: true, FilledAt: now, ShadowMargin: 124.92,
	}
	e.shadowPos[real.Symbol] = real

	cp := *real // 模拟调用点: 传副本
	if !e.ShadowTryExit(&cp, 0.002311) {
		t.Fatal("传副本时止损未触发 —— 指针身份校验又退化成了致命限制")
	}
	if _, ok := e.shadowPos[real.Symbol]; ok {
		t.Fatal("止损触发后仓位应已从表里移除")
	}
	if e.shadowClosed != 1 {
		t.Fatalf("应记 1 笔平仓, 实际 %d", e.shadowClosed)
	}
}

// TestShadowTryExitRejectsStaleCopy 陈旧副本(同币已平掉并重开)必须拒绝结算,
// 否则会用旧信号把新仓平掉。
func TestShadowTryExitRejectsStaleCopy(t *testing.T) {
	e := newShadowTestExecutor()
	now := time.Now()
	fresh := &Position{
		Symbol: "X-USDT-SWAP", Side: "sell", Shadow: true,
		EntryPrice: 2.0, Size: 10, CtVal: 1,
		StopLoss: 2.2, Filled: true, FilledAt: now, ShadowMargin: 10,
	}
	e.shadowPos[fresh.Symbol] = fresh

	stale := &Position{ // 旧副本: 入场价与开仓时刻都不同
		Symbol: "X-USDT-SWAP", Side: "sell", Shadow: true,
		EntryPrice: 1.5, Size: 10, CtVal: 1,
		StopLoss: 1.8, Filled: true, FilledAt: now.Add(-time.Hour),
	}
	if e.ShadowTryExit(stale, 2.5) {
		t.Fatal("陈旧副本不应结算当前仓位")
	}
	if _, ok := e.shadowPos[fresh.Symbol]; !ok {
		t.Fatal("新仓被旧副本误平")
	}
}

// TestShadowTryExitRealPointer 真指针路径保持可用
func TestShadowTryExitRealPointer(t *testing.T) {
	e := newShadowTestExecutor()
	p := &Position{
		Symbol: "Y-USDT-SWAP", Side: "buy", Shadow: true,
		EntryPrice: 10, Size: 1, CtVal: 1,
		StopLoss: 9.0, TakeProfit: 12,
		Filled: true, FilledAt: time.Now(), ShadowMargin: 1,
	}
	e.shadowPos[p.Symbol] = p
	if !e.ShadowTryExit(p, 8.9) {
		t.Fatal("真指针止损应触发")
	}
}