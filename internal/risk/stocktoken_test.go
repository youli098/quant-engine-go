package risk

import (
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// [10-07 us_open_stock_block] 美股代币时段闸: 窗口内美股币全禁(多空), 非美股币放行
func TestStockTokenBlockGate(t *testing.T) {
	g := stockTokenBlockGate{hours: "21:20-23:00"}
	bj := func(h, m int) int64 {
		return time.Date(2026, 10, 7, h, m, 0, 0, AsiaShanghai).UnixMilli()
	}
	st := &PortfolioState{}
	cases := []struct {
		name   string
		sym    string
		h, m   int
		want   bool
	}{
		{"窗口内美股币禁", "CIEN-USDT-SWAP", 21, 30, false},
		{"窗口内SPCX禁(未上市股票代币)", "SPCX-USDT-SWAP", 22, 0, false},
		{"窗口内加密币放", "MAGIC-USDT-SWAP", 22, 0, true},
		{"21:20整 窗内", "APP-USDT-SWAP", 21, 20, false},
		{"23:00整 窗外", "APP-USDT-SWAP", 23, 0, true},
		{"白天美股币放", "CIEN-USDT-SWAP", 14, 0, true},
		{"窗口内多单也禁(对称)", "SNOW-USDT-SWAP", 21, 45, false},
	}
	for _, c := range cases {
		sig := &contract.Signal{Symbol: c.sym, Side: contract.SideSell}
		if c.name == "窗口内多单也禁(对称)" {
			sig.Side = contract.SideBuy
		}
		allow, _ := g.Allow(sig, st, contract.MarketCtx{NowMs: bj(c.h, c.m), Backtest: true})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
}

// [10-09回归] 美股币全天禁 "00:00-24:00" — ISRG实盘漏网事故(解析器拒24:00致闸静默放行)的钉子
func TestStockTokenBlockGateFullDay(t *testing.T) {
	g := stockTokenBlockGate{hours: "00:00-24:00"}
	// 解析层: 24:00 必须合法(=1440)
	a, b, ok := parseHHMMRange("00:00-24:00")
	if !ok || a != 0 || b != 1440 {
		t.Fatalf("parseHHMMRange(00:00-24:00) = %d,%d,%v want 0,1440,true", a, b, ok)
	}
	if !g.Enabled() {
		t.Fatal("全天禁闸未启用")
	}
	st := &PortfolioState{}
	for _, hm := range [][2]int{{2, 15}, {6, 0}, {12, 0}, {18, 42}, {21, 53}, {23, 30}} {
		sig := &contract.Signal{Symbol: "ISRG-USDT-SWAP", Side: contract.SideSell}
		allow, _ := g.Allow(sig, st, contract.MarketCtx{NowMs: time.Date(2026, 10, 9, hm[0], hm[1], 0, 0, AsiaShanghai).UnixMilli(), Backtest: true})
		if allow {
			t.Fatalf("全天禁在 %02d:%02d 放行了美股币(闸死)", hm[0], hm[1])
		}
	}
	// 加密币全天放
	sig := &contract.Signal{Symbol: "MAGIC-USDT-SWAP", Side: contract.SideSell}
	if allow, _ := g.Allow(sig, st, contract.MarketCtx{NowMs: time.Date(2026, 10, 9, 12, 0, 0, 0, AsiaShanghai).UnixMilli(), Backtest: true}); !allow {
		t.Fatal("全天禁误伤加密币")
	}
}
