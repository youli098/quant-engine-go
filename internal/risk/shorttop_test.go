package risk

import (
	"strings"
	"testing"

	"quant-engine/internal/contract"
)

// TestShortTopProxGate_贴顶禁空 [贴顶禁空 2026-10-12] 距24h最高价 < 1% 禁开空(只拦空):
//
//	dist=0.0099 禁 / 0.0101 放 / 恰=阈值 0.01 放(>=放行语义) / 做多不受影响 / 缺数据 fail-open /
//	dist<0(现价破24h新高) 禁(贴顶极限态) / pct=0 闸关。
func TestShortTopProxGate_贴顶禁空(t *testing.T) {
	g := shortTopProxGate{pct: 0.01}
	stWith := func(dist float64, present bool) *PortfolioState {
		m := map[string]float64{}
		if present {
			m["BTC-USDT-SWAP"] = dist
		}
		return &PortfolioState{SymTopDist24h: m}
	}
	ctx := contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)}

	// ① dist=0.0099 < 0.01 → 禁空, 理由带闸名与日志格式
	got, why := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), stWith(0.0099, true), ctx)
	if got {
		t.Fatal("dist=0.0099<1% 应禁空")
	}
	if !strings.Contains(why, "[贴顶禁空]") || !strings.Contains(why, "贴24h高点不开空") {
		t.Fatalf("拦截理由应含 '[贴顶禁空]' 日志格式, got=%q", why)
	}

	// ② dist=0.0101 >= 0.01 → 放行
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), stWith(0.0101, true), ctx); !got {
		t.Fatal("dist=0.0101>=1% 应放行")
	}

	// ③ 恰等于阈值 0.01 → 放行 (>= 放行语义, 不是 >)
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), stWith(0.01, true), ctx); !got {
		t.Fatal("dist 恰=阈值 0.01 应放行(>=放行)")
	}

	// ④ 做多完全不受影响(即使 dist<阈值)
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideBuy), stWith(0.0001, true), ctx); !got {
		t.Fatal("做多不应被贴顶禁空影响")
	}

	// ⑤ 缺数据 fail-open: nil map / 缺币 / 整个 st nil
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), &PortfolioState{}, ctx); !got {
		t.Fatal("SymTopDist24h=nil 应 fail-open")
	}
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), stWith(0.001, false), ctx); !got {
		t.Fatal("缺币(无24h高点数据) 应 fail-open")
	}
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), nil, ctx); !got {
		t.Fatal("st=nil 应 fail-open")
	}

	// ⑥ dist<0 = 现价破24h新高(贴顶极限态) → 禁
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), stWith(-0.005, true), ctx); got {
		t.Fatal("dist<0(破24h新高) 应禁空")
	}

	// ⑦ pct=0 闸关
	gOff := shortTopProxGate{pct: 0}
	if gOff.Enabled() {
		t.Fatal("pct=0 应关闭(0=off)")
	}
	if got, _ := gOff.Allow(sig("BTC-USDT-SWAP", contract.SideSell), stWith(0.0001, true), ctx); !got {
		t.Fatal("pct=0 闸关时应放行")
	}
}

// TestShortTopProxGate_接线Pipeline [贴顶禁空 2026-10-12] 与 night_mom24 同一条 gate 链(唯一裁判层):
// 开闸后空单被拦、多单放行; 关闸(0=off)后空单放行。
func TestShortTopProxGate_接线Pipeline(t *testing.T) {
	ctx := contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)}
	st := &PortfolioState{SymTopDist24h: map[string]float64{"BTC-USDT-SWAP": 0.004}, Held: map[string]bool{}, CdUntil: map[string]int64{}}

	p := NewPipeline(Config{ShortTopProxPct: 0.01})
	if ok, why := p.Check(sig("BTC-USDT-SWAP", contract.SideSell), st, ctx, false); ok {
		t.Fatal("Pipeline 应拦贴顶空单(short_top_prox 未接线?)")
	} else if !strings.Contains(why, "short_top_prox") {
		t.Fatalf("first-block-reason 应点名 short_top_prox 闸, got=%q", why)
	}
	if ok, _ := p.Check(sig("BTC-USDT-SWAP", contract.SideBuy), st, ctx, false); !ok {
		t.Fatal("Pipeline 不应拦多单")
	}

	pOff := NewPipeline(Config{ShortTopProxPct: 0})
	if ok, _ := pOff.Check(sig("BTC-USDT-SWAP", contract.SideSell), st, ctx, false); !ok {
		t.Fatal("0=off 关闸后空单应放行")
	}
}
