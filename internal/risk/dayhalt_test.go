package risk

import (
	"strings"
	"testing"

	"quant-engine/internal/contract"
)

// TestDailyLossHaltGate_日亏熔断 [日亏熔断 2026-10-12] 当日(CST)已实现亏损 <= -10%×权益 → 多空禁开新仓至次日0点:
//
//	-9.9% 不熔断 / -10.0% 熔断(含等于) / 熔断中多空全拦 / 次日0点自动恢复 /
//	触发日=昨日 次日自动失效 / 盈利日永不触发 / pct=0 闸关。
func TestDailyLossHaltGate_日亏熔断(t *testing.T) {
	g := dailyLossHaltGate{pct: 10.0}
	mk := func(dayPnl float64, haltDay string, ms int64) *PortfolioState {
		return &PortfolioState{DayPnl: dayPnl, Equity: 10000, HaltDay: haltDay}
	}

	// ① -9.9%×权益 = -990U → 不熔断
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), mk(-990, "", msBJ(2026, 10, 12, 12, 0)),
		contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)}); !got {
		t.Fatal("亏到-9.9%不应熔断")
	}

	// ② -10.0%×权益 = -1000U → 熔断(含等于: <=)
	got, why := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), mk(-1000, "", msBJ(2026, 10, 12, 12, 0)),
		contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)})
	if got {
		t.Fatal("亏到-10.0%应熔断(含等于)")
	}
	if !strings.Contains(why, "[日亏熔断]") || !strings.Contains(why, "停止开新仓至次日0点") {
		t.Fatalf("拦截理由应含 '[日亏熔断]' 日志格式, got=%q", why)
	}

	// ③ 熔断中(触发日=今日, 活体已回血但标志在)多空全拦
	for _, side := range []contract.Side{contract.SideBuy, contract.SideSell} {
		got, _ := g.Allow(sig("ETH-USDT-SWAP", side), mk(0, "2026-10-12", msBJ(2026, 10, 12, 23, 0)),
			contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 23, 0)})
		if got {
			t.Fatalf("熔断中 side=%v 应拦(多空都禁)", side)
		}
	}

	// ④ 次日0点(CST)自动恢复: HaltDay=昨日 → 不再拦
	if got, _ := g.Allow(sig("ETH-USDT-SWAP", contract.SideBuy), mk(0, "2026-10-12", msBJ(2026, 10, 13, 0, 0)),
		contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 13, 0, 0)}); !got {
		t.Fatal("次日0点应自动恢复开仓")
	}

	// ⑤ 触发日=昨日, 次日任意时刻均失效
	if got, _ := g.Allow(sig("ETH-USDT-SWAP", contract.SideSell), mk(0, "2026-10-11", msBJ(2026, 10, 12, 1, 0)),
		contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 1, 0)}); !got {
		t.Fatal("触发日应只在当日生效(次日自动失效)")
	}

	// ⑥ 盈利日永不触发
	if got, _ := g.Allow(sig("ETH-USDT-SWAP", contract.SideBuy), mk(500, "", msBJ(2026, 10, 12, 12, 0)),
		contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)}); !got {
		t.Fatal("盈利日不应触发熔断")
	}

	// ⑦ pct=0 闸关
	gOff := dailyLossHaltGate{pct: 0}
	if gOff.Enabled() {
		t.Fatal("pct=0 应关闭(0=off)")
	}
	if got, _ := gOff.Allow(sig("ETH-USDT-SWAP", contract.SideBuy), mk(-99999, "2026-10-12", msBJ(2026, 10, 12, 12, 0)),
		contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)}); !got {
		t.Fatal("pct=0 闸关时应放行")
	}
}

// TestDailyLossHaltBreached_阈值边界 [日亏熔断 2026-10-12] 触发算式与闸/引擎共用的纯函数:
// -9.9% false / -10.0% true(含等于) / 盈利 false / 权益未同步 false / 闸关 false。
func TestDailyLossHaltBreached_阈值边界(t *testing.T) {
	if DailyLossHaltBreached(-990, 10000, 10) {
		t.Fatal("-9.9% 不应触发")
	}
	if !DailyLossHaltBreached(-1000, 10000, 10) {
		t.Fatal("-10.0% 应触发(含等于)")
	}
	if DailyLossHaltBreached(500, 10000, 10) {
		t.Fatal("盈利日不应触发")
	}
	if DailyLossHaltBreached(-1000, 0, 10) {
		t.Fatal("权益<=0(未同步)不应触发")
	}
	if DailyLossHaltBreached(-1000, 10000, 0) {
		t.Fatal("pct=0 闸关不应触发")
	}
}

// TestDailyLossHaltGate_接线Pipeline [日亏熔断 2026-10-12] 账户级熔断在 gate 链(唯一裁判层)最先拦:
// 熔断中多空都被拦且理由点名 daily_loss_halt; 关闸放行。
func TestDailyLossHaltGate_接线Pipeline(t *testing.T) {
	ctx := contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)}
	st := &PortfolioState{DayPnl: -1200, Equity: 10000, Held: map[string]bool{}, CdUntil: map[string]int64{}}

	p := NewPipeline(Config{DailyLossHaltPct: 10})
	for _, side := range []contract.Side{contract.SideBuy, contract.SideSell} {
		ok, why := p.Check(sig("BTC-USDT-SWAP", side), st, ctx, false)
		if ok {
			t.Fatalf("熔断中 side=%v 应被 Pipeline 拦", side)
		}
		if !strings.Contains(why, "daily_loss_halt") {
			t.Fatalf("first-block-reason 应点名 daily_loss_halt 闸, got=%q", why)
		}
	}

	pOff := NewPipeline(Config{DailyLossHaltPct: 0})
	if ok, _ := pOff.Check(sig("BTC-USDT-SWAP", contract.SideBuy), st, ctx, false); !ok {
		t.Fatal("0=off 关闸后应放行")
	}
}
