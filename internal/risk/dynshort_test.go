package risk

import (
	"strings"
	"testing"

	"quant-engine/internal/contract"
)

// [动态空闸 2026-10-15] 行为级表驱动: 收紧只拦新开空单; 样本不足 fail-open; 边界=0 放行。
func TestShortDynCapGate(t *testing.T) {
	g := shortDynCapGate{on: true, cap: 2, window: 10}
	full := func(v float64) []float64 {
		s := make([]float64, 10)
		for i := range s {
			s[i] = v
		}
		return s
	}
	sell := &contract.Signal{Side: contract.SideSell}
	buy := &contract.Signal{Side: contract.SideBuy}
	cases := []struct {
		name string
		sig  *contract.Signal
		st   PortfolioState
		want bool
	}{
		{"样本不足不收紧(3笔负也不收)", sell, PortfolioState{ShortCount: 4, RecentPnls: []float64{-5, -5, -5}}, true},
		{"收紧+空2仓=拦", sell, PortfolioState{ShortCount: 2, RecentPnls: full(-1)}, false},
		{"收紧+空1仓=放", sell, PortfolioState{ShortCount: 1, RecentPnls: full(-1)}, true},
		{"均值>0 全开", sell, PortfolioState{ShortCount: 3, RecentPnls: full(1)}, true},
		{"均值=0 放行(边界与回测<0一致)", sell, PortfolioState{ShortCount: 4, RecentPnls: full(0)}, true},
		{"多单永远放", buy, PortfolioState{ShortCount: 4, RecentPnls: full(-1)}, true},
		{"11笔含1笔大亏(取最近10)=收", sell, PortfolioState{ShortCount: 2, RecentPnls: append(full(1), -30)}, false},
		{"历史旧亏+最近10笔正=放(窗口只看最近)", sell, PortfolioState{ShortCount: 3, RecentPnls: append([]float64{-50, -50}, full(1)...)}, true},
	}
	for _, c := range cases {
		ok, why := g.Allow(c.sig, &c.st, contract.MarketCtx{})
		if ok != c.want {
			t.Fatalf("%s: got %v want %v (why=%s)", c.name, ok, c.want, why)
		}
		if !ok && !strings.Contains(why, "动态空闸") {
			t.Fatalf("%s: 拒绝理由必须可读, got %q", c.name, why)
		}
	}
	if ok, _ := (shortDynCapGate{on: false, cap: 2, window: 10}).Allow(sell, &PortfolioState{ShortCount: 4, RecentPnls: full(-1)}, contract.MarketCtx{}); !ok {
		t.Fatal("on=false 必须放行")
	}
	if ok, _ := (shortDynCapGate{on: true, cap: 2, window: 0}).Allow(sell, &PortfolioState{ShortCount: 4, RecentPnls: full(-1)}, contract.MarketCtx{}); !ok {
		t.Fatal("window=0 必须放行(Enabled=false)")
	}
	if ok, _ := (shortDynCapGate{on: true, cap: 0, window: 10}).Allow(sell, &PortfolioState{ShortCount: 4, RecentPnls: full(-1)}, contract.MarketCtx{}); !ok {
		t.Fatal("cap=0 必须放行(Enabled=false)")
	}
}
