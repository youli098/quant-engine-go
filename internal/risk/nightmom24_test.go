package risk

import (
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// [10-07 night_mom24] 夜段拉盘币禁空: 时段窗+涨幅阈值边界
func TestNightMom24Gate_时段与阈值(t *testing.T) {
	g := nightMom24Gate{hours: "23:00-06:00", pct: 5.0}
	if !g.Enabled() {
		t.Fatal("pct>0 必须启用")
	}
	sig := &contract.Signal{Symbol: "X", Side: contract.SideSell}
	buy := &contract.Signal{Symbol: "X", Side: contract.SideBuy}
	bj := func(h, m int) int64 {
		return time.Date(2026, 10, 7, h, m, 0, 0, AsiaShanghai).UnixMilli()
	}
	cases := []struct {
		name string
		h, m int
		chg  float64
		side contract.Side
		want bool
	}{
		{"夜段+涨6% 禁", 23, 30, 6.0, contract.SideSell, false},
		{"夜段+涨5%边界不拦(严格>)", 2, 0, 5.0, contract.SideSell, true},
		{"夜段+涨4% 放", 1, 0, 4.0, contract.SideSell, true},
		{"23:00整 窗内", 23, 0, 9.0, contract.SideSell, false},
		{"05:59 窗内", 5, 59, 9.0, contract.SideSell, false},
		{"06:00整 窗外放", 6, 0, 9.0, contract.SideSell, true},
		{"白天涨9% 放(白天不拦)", 14, 0, 9.0, contract.SideSell, true},
		{"夜段多单放(只管空)", 2, 0, 9.0, contract.SideBuy, true},
		{"夜段无数据放(fail-open)", 2, 0, 0, contract.SideSell, true},
	}
	for _, c := range cases {
		st := &PortfolioState{SymChg24h: map[string]float64{"X": c.chg}}
		if c.chg == 0 {
			st.SymChg24h = nil
		}
		sig2 := sig
		if c.side == contract.SideBuy {
			sig2 = buy
		}
		allow, _ := g.Allow(sig2, st, contract.MarketCtx{NowMs: bj(c.h, c.m), Backtest: true})
		if allow != c.want {
			t.Fatalf("%s (%02d:%02d chg=%.1f): got %v want %v", c.name, c.h, c.m, c.chg, allow, c.want)
		}
	}
}
