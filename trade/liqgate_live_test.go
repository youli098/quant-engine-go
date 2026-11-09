//go:build live

package trade

import (
	"testing"

	"quant-engine/okx"
)

// 真实盘口自检（人工运行, 默认构建不含）:
//
//	go test ./trade -tags live -run TestLiqGateLive -v
//
// 验证 GetDepthLevels 在真 OKX 数据上能解析、ctVal 换算正确、滑点数值量级合理。
// 不断言 ROK/SHLD 的具体值 —— 它们随盘口变化; 只断言 BTC 这种深池必须吃满且 <10bp。
func TestLiqGateLive_真实盘口自检(t *testing.T) {
	c := okx.NewClient("", "", "", "http://127.0.0.1:7890") // 只打公开接口, 无需 key
	cases := []struct {
		sym      string
		notional float64
		ctVal    float64
		buy      bool
	}{
		{"BTC-USDT-SWAP", 1243, 0.01, false},
		{"ONE-USDT-SWAP", 1243, 100, false},
		{"ROK-USDT-SWAP", 1243, 1, false},
		{"SHLD-USDT-SWAP", 1243, 1, false},
		{"APLD-USDT-SWAP", 1243, 1, false},
	}
	var btcSlip float64
	for _, cs := range cases {
		bids, asks, err := c.GetDepthLevels(cs.sym, 400)
		if err != nil {
			t.Errorf("%s 取盘口失败: %v", cs.sym, err)
			continue
		}
		side := bids
		if cs.buy {
			side = asks
		}
		if len(side) == 0 {
			t.Errorf("%s 该侧为空", cs.sym)
			continue
		}
		lv := make([]LiqLevel, 0, len(side))
		for _, x := range side {
			lv = append(lv, LiqLevel{Px: x.Px, PxStr: x.PxStr, Sz: x.Sz})
		}
		slip, _, fillStr, ok := RoundTripSlipBP(lv, cs.notional, cs.ctVal)
		t.Logf("%-14s bid档=%-3d ask档=%-3d 最优=%-12.8g 吃满挂价=%-12s 往返=%-8.1fbp 吃满=%v",
			cs.sym, len(bids), len(asks), side[0].Px, fillStr, slip, ok)
		if cs.sym == "BTC-USDT-SWAP" {
			btcSlip = slip
			if !ok {
				t.Error("BTC 必须能吃满 $1243")
			}
			if slip >= 10 {
				t.Errorf("BTC 往返滑点应 <10bp, 实得 %.2f", slip)
			}
		}
	}
	_ = btcSlip
}