package risk

import (
	"testing"

	"quant-engine/internal/contract"
)

// [2026-10-21 拉盘禁空] 行为级测试(闸死事故教训: 配置断言≠行为生效, 必须真实钟点/涨幅调 Allow)。
func TestShortPumpMom24Gate_行为(t *testing.T) {
	g := shortPumpMom24Gate{pct: 45.0}
	ctx := contract.MarketCtx{NowMs: bj(2026, 10, 21, 6, 5), Backtest: true}
	st := &PortfolioState{SymChg24h: map[string]float64{"X": 87.1, "Y": 45.0, "Z": 12.3}}

	// 拉盘币(DOOD画像 mom24=87.1%)空单: 禁
	if ok, why := g.Allow(sigSell(), st, ctx); ok {
		t.Fatalf("mom24=87.1>45 应禁开空, why=%q", why)
	}
	// 恰等于阈值: 放行(严格大于, 与回测 mom*100>thr 口径一致)
	sigY := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "Y"}
	if ok, _ := g.Allow(sigY, st, ctx); !ok {
		t.Fatal("mom24=45.0 恰等于阈值应放行")
	}
	// 正常币(mom24=12.3): 放行
	sigZ := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "Z"}
	if ok, _ := g.Allow(sigZ, st, ctx); !ok {
		t.Fatal("mom24=12.3 应放行")
	}
	// 多单零影响(拉盘币开多照常)
	sigBX := &contract.Signal{Strategy: "lr_long", Side: contract.SideBuy, Symbol: "X"}
	if ok, _ := g.Allow(sigBX, st, ctx); !ok {
		t.Fatal("多单不应被拉盘禁空拦截")
	}
	// fail-open: 状态nil / 表nil / 缺币
	if ok, _ := g.Allow(sigSell(), nil, ctx); !ok {
		t.Fatal("st=nil 应 fail-open")
	}
	if ok, _ := g.Allow(sigSell(), &PortfolioState{}, ctx); !ok {
		t.Fatal("SymChg24h=nil 应 fail-open")
	}
	if ok, _ := g.Allow(&contract.Signal{Side: contract.SideSell, Symbol: "NOPE"}, st, ctx); !ok {
		t.Fatal("缺币应 fail-open")
	}
	// pct=0 = off
	if ok, _ := (shortPumpMom24Gate{pct: 0}).Allow(sigSell(), st, ctx); !ok {
		t.Fatal("pct=0 应 off")
	}
}

// [2026-10-21 空单时段禁开] 行为级: 06:00-07:00 只拦空, 边界含头不含尾。
func TestShortHourBlockGate_行为(t *testing.T) {
	g := shortHourBlockGate{spec: "06:00-07:00"}
	st := &PortfolioState{}

	// 06:30 空单: 禁
	ctx630 := contract.MarketCtx{NowMs: bj(2026, 10, 21, 6, 30), Backtest: true}
	if ok, why := g.Allow(sigSell(), st, ctx630); ok {
		t.Fatalf("06:30 空单应禁开, why=%q", why)
	}
	// 06:00 整点: 禁([a,b) 含头)
	ctx600 := contract.MarketCtx{NowMs: bj(2026, 10, 21, 6, 0), Backtest: true}
	if ok, _ := g.Allow(sigSell(), st, ctx600); ok {
		t.Fatal("06:00 整点空单应禁开")
	}
	// 07:00 整点: 放行([a,b) 不含尾) —— 毒只在6点档, 严禁延长
	ctx700 := contract.MarketCtx{NowMs: bj(2026, 10, 21, 7, 0), Backtest: true}
	if ok, _ := g.Allow(sigSell(), st, ctx700); !ok {
		t.Fatal("07:00 整点空单应放行")
	}
	// 05:59 / 08:00 窗外: 放行
	ctx559 := contract.MarketCtx{NowMs: bj(2026, 10, 21, 5, 59), Backtest: true}
	if ok, _ := g.Allow(sigSell(), st, ctx559); !ok {
		t.Fatal("05:59 空单应放行")
	}
	ctx800 := contract.MarketCtx{NowMs: bj(2026, 10, 21, 8, 0), Backtest: true}
	if ok, _ := g.Allow(sigSell(), st, ctx800); !ok {
		t.Fatal("08:00 空单应放行")
	}
	// 多单 06:30: 零影响(45天真账06时多单20笔65%胜率+0.54U无毒)
	if ok, _ := g.Allow(sigBuy(), st, ctx630); !ok {
		t.Fatal("多单不应被空单时段闸拦截")
	}
	// 坏串: fail-closed(禁开)
	if ok, _ := (shortHourBlockGate{spec: "25:00-26:00"}).Allow(sigSell(), st, ctx630); ok {
		t.Fatal("坏串必须 fail-closed")
	}
	// "" = off
	if ok, _ := (shortHourBlockGate{spec: ""}).Allow(sigSell(), st, ctx630); !ok {
		t.Fatal("spec空 应 off")
	}
}
