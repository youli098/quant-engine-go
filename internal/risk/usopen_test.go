package risk

import (
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// [2026-10-06 美盘开盘闸] 21:20-23:00 北京多空全禁开新仓。
// 真账依据: 近10天该窗口-20.34U逐日一致, 死法=美股现货开盘买盘灌入拉盘打损(SPCX/APP 21:37)。
// 机器口径禁后仅让出~5% pnl(连乘-38%是复利路径假象), 代价不对称。
func TestUsOpenBlockGate_窗口内多空全禁(t *testing.T) {
	g := usOpenBlockGate{spec: "21:20-23:00"}
	if !g.Enabled() {
		t.Fatal("spec非空必须启用")
	}
	bj := func(h, m int) int64 {
		return time.Date(2026, 10, 6, h, m, 0, 0, AsiaShanghai).UnixMilli()
	}
	cases := []struct {
		name string
		now  int64
		side contract.Side
		want bool
	}{
		{"21:25 空单禁", bj(21, 25), contract.SideSell, false},
		{"21:25 多单也禁", bj(21, 25), contract.SideBuy, false},
		{"22:59 禁", bj(22, 59), contract.SideSell, false},
		{"21:20 整点边界=禁", bj(21, 20), contract.SideSell, false},
		{"23:00 边界=放行", bj(23, 0), contract.SideSell, true},
		{"21:19 放行", bj(21, 19), contract.SideSell, true},
		{"白天 14:00 放行", bj(14, 0), contract.SideBuy, true},
	}
	for _, c := range cases {
		sig := &contract.Signal{Symbol: "X", Side: c.side}
		ctx := contract.MarketCtx{NowMs: c.now}
		ok, _ := g.Allow(sig, &PortfolioState{}, ctx)
		if ok != c.want {
			t.Fatalf("%s: got %v want %v", c.name, ok, c.want)
		}
	}
}

func TestUsOpenBlockGate_空spec恒放行(t *testing.T) {
	g := usOpenBlockGate{spec: ""}
	if g.Enabled() {
		t.Fatal("空spec必须禁用")
	}
	sig := &contract.Signal{Symbol: "X", Side: contract.SideSell}
	ctx := contract.MarketCtx{NowMs: time.Date(2026, 10, 6, 21, 30, 0, 0, AsiaShanghai).UnixMilli()}
	if ok, _ := g.Allow(sig, &PortfolioState{}, ctx); !ok {
		t.Fatal("禁用门必须放行")
	}
}

func TestParseHHMMRange(t *testing.T) {
	a, b, ok := parseHHMMRange("21:20-23:00")
	if !ok || a != 21*60+20 || b != 23*60 {
		t.Fatalf("got %d %d %v", a, b, ok)
	}
	if _, _, ok := parseHHMMRange("bad"); ok {
		t.Fatal("非法串必须返回 !ok")
	}
	if _, _, ok := parseHHMMRange("25:00-26:00"); ok {
		t.Fatal("越界小时必须返回 !ok")
	}
}
