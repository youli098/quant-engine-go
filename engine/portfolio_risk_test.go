package engine

import (
	"math"
	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
	"testing"
)

func TestCalcCorrelation(t *testing.T) {
	// Perfectly correlated
	a := []float64{0.01, 0.02, -0.01, 0.03, -0.02}
	b := []float64{0.01, 0.02, -0.01, 0.03, -0.02}
	corr := CalcCorrelation(a, b)
	if math.Abs(corr-1.0) > 1e-10 {
		t.Errorf("expected 1.0, got %f", corr)
	}

	// Perfectly anti-correlated
	c := []float64{-0.01, -0.02, 0.01, -0.03, 0.02}
	corr = CalcCorrelation(a, c)
	if math.Abs(corr+1.0) > 1e-10 {
		t.Errorf("expected -1.0, got %f", corr)
	}

	// Weakly/negatively correlated (not perfectly correlated)
	d := []float64{0.01, -0.01, 0.01, -0.01, 0.01}
	corr = CalcCorrelation(a, d)
	if math.Abs(corr) > 0.99 {
		t.Errorf("expected not perfectly correlated, got %f", corr)
	}

	// Empty/short
	corr = CalcCorrelation([]float64{0.01}, []float64{0.02})
	if corr != 0 {
		t.Errorf("expected 0 for short input, got %f", corr)
	}
}

func TestCalcVaR(t *testing.T) {
	// Known distribution: mean=0, std=1, 95% confidence
	// VaR should be ~1.645 * notional * std
	returns := []float64{-0.02, 0.01, -0.01, 0.03, -0.015, 0.005, -0.008, 0.012, -0.02, 0.01,
		-0.005, 0.008, -0.012, 0.02, -0.01, 0.015, -0.003, 0.007, -0.018, 0.009}
	notional := 1000.0
	var95 := CalcVaR(returns, 0.95, notional)
	if var95 <= 0 {
		t.Errorf("expected positive VaR, got %f", var95)
	}
	// VaR should be reasonable (between 1% and 10% of notional)
	if var95 < 10 || var95 > 100 {
		t.Errorf("VaR %f out of expected range [10, 100] for notional=%f", var95, notional)
	}

	// Zero notional
	var0 := CalcVaR(returns, 0.95, 0)
	if var0 != 0 {
		t.Errorf("expected 0 for zero notional, got %f", var0)
	}

	// Empty returns
	varEmpty := CalcVaR([]float64{}, 0.95, 1000)
	if varEmpty != 0 {
		t.Errorf("expected 0 for empty returns, got %f", varEmpty)
	}
}

func TestCalcKellySize(t *testing.T) {
	// 60% win, avg win 2%, avg loss 1.5% → Kelly should be positive
	kelly := CalcKellySize(0.6, 2.0, 1.5)
	if kelly < 0.05 || kelly > 0.25 {
		t.Errorf("expected Kelly in [0.05, 0.25], got %f", kelly)
	}

	// 40% win, avg win 1%, avg loss 3% → should be near minimum
	kellyLow := CalcKellySize(0.4, 1.0, 3.0)
	if kellyLow < 0.04 || kellyLow > 0.10 {
		t.Errorf("expected low Kelly, got %f", kellyLow)
	}

	// Edge: zero loss
	kellyEdge := CalcKellySize(0.5, 1.0, 0)
	if kellyEdge != 0.25 {
		t.Errorf("expected default 0.25 for zero loss, got %f", kellyEdge)
	}
}

func TestNormInv(t *testing.T) {
	// 95% → 1.645
	z95 := normInv(0.95)
	if math.Abs(z95-1.645) > 0.01 {
		t.Errorf("expected ~1.645, got %f", z95)
	}
	// 50% → 0
	z50 := normInv(0.5)
	if math.Abs(z50) > 0.01 {
		t.Errorf("expected ~0, got %f", z50)
	}
	// 99% → 2.326
	z99 := normInv(0.99)
	if math.Abs(z99-2.326) > 0.02 {
		t.Errorf("expected ~2.326, got %f", z99)
	}
}

func TestPortfolioRiskManager_CheckPortfolioRisk(t *testing.T) {
	prm := NewPortfolioRiskManager()

	// No positions → should allow
	allowed, reason, scale := prm.CheckPortfolioRisk(
		"BTC-USDT-SWAP", "sell", nil, nil, 100, 100, "", 0)
	if !allowed {
		t.Errorf("expected allowed with no positions, got: %s", reason)
	}
	if scale < 0.99 {
		t.Errorf("expected scale ~1.0, got %f", scale)
	}

	// 回撤刹车已于 v1.34.71 彻底移除(用户2026-08-15'回撤刹车直接去掉不要')。
	// CheckPortfolioRisk 不再因回撤拒绝/缩仓, 故此处不再断言回撤语义。
	// 保留相关性/VaR检查(由 TestCalcCorrelation/TestCalcVaR 覆盖)。
}

// TestCheckPortfolioRisk_CorrStrongExemption [2026-11-23 相关闸强信号豁免] 钉口径:
// LR 强空(conf>=0.68 即 p<=0.32)遇 |corr|>MaxCorrelation 不拒; 弱单照拒; 非LR不豁免;
// 边界含等号; 豁免只针对相关闸 —— VaR 缩放照常。场景=实盘 SAMSUNG-vs-SKHYNIX(0.92)拒单。
func TestCheckPortfolioRisk_CorrStrongExemption(t *testing.T) {
	// 两币完全同涨跌 -> corr=1.0 > 0.85
	mk := func() []okx.Candle {
		cs := make([]okx.Candle, 30)
		for i := range cs {
			px := 100.0
			if i%2 == 1 {
				px = 102.0
			}
			cs[i] = okx.Candle{Close: px}
		}
		return cs
	}
	prm := NewPortfolioRiskManager()
	prm.UpdateReturnCache("AAA-USDT-SWAP", mk())
	prm.UpdateReturnCache("BBB-USDT-SWAP", mk())
	pos := map[string]*trade.Position{"BBB-USDT-SWAP": {Side: "sell"}}

	if allowed, reason, _ := prm.CheckPortfolioRisk("AAA-USDT-SWAP", "sell", pos, nil, 100, 100, signal.LRStrategyName, 0.64); allowed {
		t.Fatalf("弱单 conf0.64(p0.36) corr=1.0 应拒绝, got allowed (%s)", reason)
	}
	if allowed, reason, _ := prm.CheckPortfolioRisk("AAA-USDT-SWAP", "sell", pos, nil, 100, 100, signal.LRStrategyName, 0.68); !allowed {
		t.Fatalf("边界 conf0.68(p=0.32) 应豁免(含等号), got %s", reason)
	}
	if allowed, _, _ := prm.CheckPortfolioRisk("AAA-USDT-SWAP", "sell", pos, nil, 100, 100, signal.LRStrategyName, 0.6799); allowed {
		t.Fatal("conf0.6799(p=0.3201) 不应豁免")
	}
	if allowed, _, _ := prm.CheckPortfolioRisk("AAA-USDT-SWAP", "sell", pos, nil, 100, 100, "extreme_dip_long", 0.90); allowed {
		t.Fatal("非LR策略 conf再高也不得豁免")
	}
	if allowed, _, _ := prm.CheckPortfolioRisk("AAA-USDT-SWAP", "buy", pos, nil, 100, 100, "", 0); !allowed {
		t.Fatal("反向持仓本就不触发相关闸(原有语义不变)")
	}
	// 豁免只针对相关闸: VaR 缩放照常(权益>=varExemptEquity 且名义放大 -> 缩仓)
	posBig := map[string]*trade.Position{"BBB-USDT-SWAP": {Side: "sell", EntryPrice: 100, Size: 50, CtVal: 1}}
	allowed, reason, scale := prm.CheckPortfolioRisk("AAA-USDT-SWAP", "sell", posBig, nil, 300, 300, signal.LRStrategyName, 0.90)
	if !allowed {
		t.Fatalf("强单应通过相关闸, got %s", reason)
	}
	if scale >= 1.0 {
		t.Fatalf("VaR 缩放不应被豁免, got scale=%v", scale)
	}
}
