package risk

// [2026-12-06 美股代币全关] 生产配置(三窗全 00:00-24:00)下的行为钉。
//
// 语义: 纳斯达克 23/5 隔夜盘上线(北京 2026-12-07 10:00)前关闭美股代币 ——
// 任何工作日/周末时刻美股代币都禁开; 加密币完全不受本闸影响。
// 依据见 docs/parameters.md 的 us_open_stock_block 行; 回滚=三键改回 20:00-07:00,
// 届时本测试会红, 那是提醒不是故障。

import (
	"testing"

	"quant-engine/internal/contract"
)

func TestStockTokenFullyBlockedFrom1206(t *testing.T) {
	g := stockTokenBlockGate{hours: "00:00-24:00", summer: "00:00-24:00", winter: "00:00-24:00", weekend: "00:00-24:00"}
	sigStock := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "AAPL-USDT-SWAP"}
	sigCrypto := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "SOL-USDT-SWAP"}
	empty := func() *PortfolioState { return &PortfolioState{} }

	cases := []struct {
		name string
		ms   int64
	}{
		{"周一 07:30 原放行区", bj(2026, 12, 7, 7, 30)},
		{"周一 10:00 隔夜盘开盘", bj(2026, 12, 7, 10, 0)},
		{"周一 15:00 隔夜盘中", bj(2026, 12, 7, 15, 0)},
		{"周一 19:59 原放行区末尾", bj(2026, 12, 7, 19, 59)},
		{"周二 03:00 原冬令禁窗", bj(2026, 12, 8, 3, 0)},
		{"周六 12:00 周末", bj(2026, 12, 12, 12, 0)},
	}
	for _, c := range cases {
		withWall(t, c.ms)
		if ok, _ := g.Allow(sigStock, empty(), contract.MarketCtx{}); ok {
			t.Fatalf("%s: 美股代币必须禁开, 但被放行", c.name)
		}
		if ok, r := g.Allow(sigCrypto, empty(), contract.MarketCtx{}); !ok {
			t.Fatalf("%s: 加密币不得被美股闸误伤, got %q", c.name, r)
		}
	}
}
