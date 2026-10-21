package engine

// portfolio_var_test.go — [P2-② 2026-10-21] 组合 VaR 非对角项双计修复 单测。
// 打真实生产函数 calcPortfolioVaR, 禁止复刻副本。

import (
	"math"
	"testing"

	"quant-engine/okx"
	"quant-engine/trade"
)

// TestCalcPortfolioVaR_FullyCorrelatedSingleAsset 两完全相关等名义资产的组合 VaR ≈ 单资产 VaR(权重归一)。
//
//	校验原理: corr=1、等名义 → w̃=0.5/0.5, VaR_i=v → sqrt(0.25v²+0.25v²+2·0.25·v²)=v == 单资产。
//	旧 ×2 双计实现(全矩阵遍历又乘2 = 非对角4倍)给出 sqrt(1.5)v≈1.2247v —— 本测试对旧实现必红。
func TestCalcPortfolioVaR_FullyCorrelatedSingleAsset(t *testing.T) {
	prm := NewPortfolioRiskManager()
	// 两条完全相同的收益序列 → CalcCorrelation=1.0
	px := []float64{100, 101, 99, 102, 98, 103, 97, 104, 96, 105, 95, 106, 94, 107, 93, 108, 92, 109}
	cs := make([]okx.Candle, len(px))
	for i, p := range px {
		cs[i] = okx.Candle{Close: p}
	}
	prm.UpdateReturnCache("AAA-USDT-SWAP", cs)
	prm.UpdateReturnCache("BBB-USDT-SWAP", cs)

	posA := &trade.Position{Symbol: "AAA-USDT-SWAP", Side: "buy", EntryPrice: 100, Size: 1, CtVal: 1}
	posB := &trade.Position{Symbol: "BBB-USDT-SWAP", Side: "buy", EntryPrice: 100, Size: 1, CtVal: 1}

	single := prm.calcPortfolioVaR(map[string]*trade.Position{"AAA-USDT-SWAP": posA})
	two := prm.calcPortfolioVaR(map[string]*trade.Position{"AAA-USDT-SWAP": posA, "BBB-USDT-SWAP": posB})

	if single <= 0 {
		t.Fatalf("单资产 VaR 应为正, got %f", single)
	}
	if math.Abs(two-single) > 1e-9*single {
		t.Fatalf("两完全相关等名义资产组合VaR应==单资产VaR(权重归一): single=%.6f two=%.6f (旧双计实现 two≈%.4f)",
			single, two, single*math.Sqrt(1.5))
	}
}

// TestCalcPortfolioVaR_UncorrelatedDiversify 对照: 两不相关资产组合 VaR < 单资产 VaR×1(分散效应仍在),
// 且不为 0 —— 防"修复把非对角项整个删没"的另一种极端。
func TestCalcPortfolioVaR_UncorrelatedDiversify(t *testing.T) {
	prm := NewPortfolioRiskManager()
	pxA := []float64{100, 101, 99, 102, 98, 103, 97, 104, 96, 105, 95, 106, 94, 107, 93, 108, 92, 109}
	// B 与 A 不同构(非镜像非同序): corr 强度远小于 1, 保留分散效应但组合 VaR > 0
	pxB := []float64{100, 103, 102, 99, 101, 97, 100, 105, 103, 98, 101, 96, 99, 104, 100, 95, 99, 103}
	mk := func(px []float64) []okx.Candle {
		cs := make([]okx.Candle, len(px))
		for i, p := range px {
			cs[i] = okx.Candle{Close: p}
		}
		return cs
	}
	prm.UpdateReturnCache("AAA-USDT-SWAP", mk(pxA))
	prm.UpdateReturnCache("BBB-USDT-SWAP", mk(pxB))
	posA := &trade.Position{Symbol: "AAA-USDT-SWAP", Side: "buy", EntryPrice: 100, Size: 1, CtVal: 1}
	posB := &trade.Position{Symbol: "BBB-USDT-SWAP", Side: "buy", EntryPrice: 100, Size: 1, CtVal: 1}
	single := prm.calcPortfolioVaR(map[string]*trade.Position{"AAA-USDT-SWAP": posA})
	two := prm.calcPortfolioVaR(map[string]*trade.Position{"AAA-USDT-SWAP": posA, "BBB-USDT-SWAP": posB})
	if two <= 0 {
		t.Fatalf("组合 VaR 不得被修成 0: %f", two)
	}
	if two >= single {
		t.Fatalf("反相关/不相关资产应有分散效应(two < single): single=%.6f two=%.6f", single, two)
	}
}
