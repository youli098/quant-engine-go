package risk

// [2026-11-07 加密夜开] 只解除加密侧宵禁的边界钉。
//
// 语义(与回测 night_1107 B 臂对齐):
//   us_open_dst 宵禁三键全空 = 该闸关闭 → 加密币 23:00-06:00 可开;
//   美股代币夜里仍被自己的 us_open_stock_block(工作日 20:00-07:00 / 周末全天)
//   关死 —— 所以"解除宵禁"在行为上 = 只解加密侧, 不是给美股币放夜;
//   夜拉闸 night_mom24(23:00-06:00 该币24h涨>3%禁空)保留不动。
// 跑在旧配置(三键=23:00-06:00)上必须红: 第 1/4/6 断言会让它失败。

import (
	"testing"

	"quant-engine/internal/contract"
)

func TestCryptoNightOpen_OnlyCryptoSide(t *testing.T) {
	dstGate := usOpenDstGate{summer: "", winter: "", weekend: ""} // [11-07] 宵禁解除后的生产值
	stockGate := stockTokenBlockGate{summer: "20:00-07:00", winter: "20:00-07:00", weekend: "00:00-24:00"}
	sigStock := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "AAPL-USDT-SWAP"}
	sigCrypto := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "SOL-USDT-SWAP"}
	empty := func() *PortfolioState { return &PortfolioState{} }

	// 周一 23:30(夜窗内): 加密放行, 美股仍关死, 美股闸不误伤加密
	withWall(t, bj(2026, 11, 9, 23, 30))
	if ok, r := dstGate.Allow(sigCrypto, empty(), contract.MarketCtx{}); !ok {
		t.Fatalf("加密币 23:30 必须放行(宵禁已解除), got %q", r)
	}
	if ok, _ := stockGate.Allow(sigStock, empty(), contract.MarketCtx{}); ok {
		t.Fatal("美股代币 23:30 必须仍被 us_open_stock_block 关死 —— 只解加密侧")
	}
	if ok, r := stockGate.Allow(sigCrypto, empty(), contract.MarketCtx{}); !ok {
		t.Fatalf("美股闸不得误伤加密币, got %q", r)
	}

	// 夜拉闸保留: 同一时刻该币 24h 涨 5% > 3% → 禁空
	ng := nightMom24Gate{hours: "23:00-06:00", pct: 3.0}
	st := &PortfolioState{SymChg24h: map[string]float64{"SOL-USDT-SWAP": 5.0}}
	if ok, _ := ng.Allow(sigCrypto, st, contract.MarketCtx{}); ok {
		t.Fatal("夜拉闸必须保留: 23:30 mom24=5%% 应禁空")
	}

	// 周二凌晨 03:00: 加密放行 / 美股(工作日 20:00-07:00 窗)关死
	withWall(t, bj(2026, 11, 10, 3, 0))
	if ok, r := dstGate.Allow(sigCrypto, empty(), contract.MarketCtx{}); !ok {
		t.Fatalf("凌晨3点加密币必须放行, got %q", r)
	}
	if ok, _ := stockGate.Allow(sigStock, empty(), contract.MarketCtx{}); ok {
		t.Fatal("凌晨3点美股代币必须仍关死")
	}

	// 周六 12:00: 加密放行 / 美股周末全天禁
	withWall(t, bj(2026, 11, 14, 12, 0))
	if ok, r := dstGate.Allow(sigCrypto, empty(), contract.MarketCtx{}); !ok {
		t.Fatalf("周末加密币必须放行, got %q", r)
	}
	if ok, _ := stockGate.Allow(sigStock, empty(), contract.MarketCtx{}); ok {
		t.Fatal("周末美股代币必须全天禁")
	}
}
