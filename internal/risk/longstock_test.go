package risk

import (
	"strings"
	"testing"

	"quant-engine/internal/contract"
)

// TestLongStockBlockGate_多单禁美股 [多单禁美股 2026-10-12] 美股代币禁开多(只拦多):
//
//	证据: 3年283笔美股币多单 每笔-0.86% 合计-242% (加密多单4564笔 +0.43% 合计+1973%);
//	做空侧美股币每笔+0.66%是利润主力, 绝不能碰。
//	① 美股币多单拦(理由带闸名/日志格式) ② 美股币空单放 ③ 加密币多单放
//	④ 清单外币放 ⑤ 配置off全放 ⑥ 裸名输入同禁(裸名=split('-')[0])。
func TestLongStockBlockGate_多单禁美股(t *testing.T) {
	g := longStockBlockGate{on: true}
	ctx := contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)}

	// ① 美股币多单 → 禁, 理由带闸名与日志格式
	got, why := g.Allow(sig("NVDA-USDT-SWAP", contract.SideBuy), &PortfolioState{}, ctx)
	if got {
		t.Fatal("美股币(NVDA)多单应禁")
	}
	if !strings.Contains(why, "[多单禁美股]") || !strings.Contains(why, "美股代币不开多") {
		t.Fatalf("拦截理由应含 '[多单禁美股] ... 美股代币不开多' 日志格式, got=%q", why)
	}
	if !strings.Contains(why, "NVDA") {
		t.Fatalf("拦截理由应点名裸名 NVDA, got=%q", why)
	}

	// ② 美股币空单 → 放行(空单是利润主力, 零影响)
	if got, _ := g.Allow(sig("NVDA-USDT-SWAP", contract.SideSell), &PortfolioState{}, ctx); !got {
		t.Fatal("美股币空单应放行(做空侧每笔+0.66%, 绝不能碰)")
	}

	// ③ 加密币多单 → 放行
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideBuy), &PortfolioState{}, ctx); !got {
		t.Fatal("加密币多单应放行(加密多单+1973%是主利润)")
	}
	if got, _ := g.Allow(sig("DOGE-USDT-SWAP", contract.SideBuy), &PortfolioState{}, ctx); !got {
		t.Fatal("加密币(DOGE)多单应放行")
	}

	// ⑦ [X28 豁免 2026-10-22] lr_long 腿美股币多单 → 放行(真窗+27.1bp/笔 两时代同向; 旧-242%是1012模型尸检)
	sigLRL := &contract.Signal{Symbol: "NVDA-USDT-SWAP", Side: contract.SideBuy, Strategy: "lr_long"}
	if got, _ := g.Allow(sigLRL, &PortfolioState{}, ctx); !got {
		t.Fatal("lr_long 腿美股币多单应豁免放行(X28判决)")
	}
	sigOther := &contract.Signal{Symbol: "NVDA-USDT-SWAP", Side: contract.SideBuy, Strategy: "lgb_long_r12"}
	if got, _ := g.Allow(sigOther, &PortfolioState{}, ctx); got {
		t.Fatal("非lr_long策略的美股币多单应照禁(仅豁免lr_long)")
	}

	// ④ 清单外币 → 放行
	if got, _ := g.Allow(sig("FAKECOIN-USDT-SWAP", contract.SideBuy), &PortfolioState{}, ctx); !got {
		t.Fatal("清单外币多单应放行")
	}

	// ⑤ 配置 off → 全放(含美股币多单), Enabled()=false
	gOff := longStockBlockGate{on: false}
	if gOff.Enabled() {
		t.Fatal("long_stock_block=false 应关闭")
	}
	if got, _ := gOff.Allow(sig("NVDA-USDT-SWAP", contract.SideBuy), &PortfolioState{}, ctx); !got {
		t.Fatal("闸关(off)时美股币多单应放行")
	}
	if got, _ := gOff.Allow(sig("NVDA-USDT-SWAP", contract.SideSell), &PortfolioState{}, ctx); !got {
		t.Fatal("闸关(off)时美股币空单应放行")
	}

	// ⑥ 裸名输入同禁(裸名 = split('-')[0])
	if got, _ := g.Allow(sig("TSLA", contract.SideBuy), &PortfolioState{}, ctx); got {
		t.Fatal("裸名 TSLA 多单应同禁(split('-')[0] 口径)")
	}
}

// TestLongStockBlockGate_接线Pipeline [多单禁美股 2026-10-12] 与 shortTopProxGate 同一条
// risk.Pipeline 裁判链(唯一裁判层铁律): 开闸后美股币多单被拦、空单/加密币放行; 关闸全放。
func TestLongStockBlockGate_接线Pipeline(t *testing.T) {
	ctx := contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 10, 12, 12, 0)}
	st := &PortfolioState{Held: map[string]bool{}, CdUntil: map[string]int64{}}

	p := NewPipeline(Config{LongStockBlock: true})
	if ok, why := p.Check(sig("NVDA-USDT-SWAP", contract.SideBuy), st, ctx, false); ok {
		t.Fatal("Pipeline 应拦美股币多单(long_stock_block 未接线?)")
	} else if !strings.Contains(why, "long_stock_block") {
		t.Fatalf("first-block-reason 应点名 long_stock_block 闸, got=%q", why)
	}
	if ok, _ := p.Check(sig("NVDA-USDT-SWAP", contract.SideSell), st, ctx, false); !ok {
		t.Fatal("Pipeline 不应拦美股币空单")
	}
	if ok, _ := p.Check(sig("BTC-USDT-SWAP", contract.SideBuy), st, ctx, false); !ok {
		t.Fatal("Pipeline 不应拦加密币多单")
	}

	pOff := NewPipeline(Config{LongStockBlock: false})
	if ok, _ := pOff.Check(sig("NVDA-USDT-SWAP", contract.SideBuy), st, ctx, false); !ok {
		t.Fatal("关闸(off)后美股币多单应放行")
	}
}

// TestLongStockBlockGate_默认开 [多单禁美股 2026-10-12] Default() 默认 true(美股币多单3年-242%)。
func TestLongStockBlockGate_默认开(t *testing.T) {
	if !Default().LongStockBlock {
		t.Fatal("long_stock_block 默认应为 true(美股币多单3年-242%)")
	}
}
