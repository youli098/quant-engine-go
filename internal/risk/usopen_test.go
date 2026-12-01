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
		ctx := contract.MarketCtx{NowMs: c.now, Backtest: true}
		ok, _ := g.Allow(sig, &PortfolioState{}, ctx)
		if ok != c.want {
			t.Fatalf("%s: got %v want %v", c.name, ok, c.want)
		}
	}
}

// [2026-12-01 美盘开盘点火闸 21:00-23:00] 用户拍板只砍 21-22 两小时(3年加密唯一两个负收益小时:
// 21时 -0.221%/止损率25.9% 全年最高, 22时 -0.300%/胜率54.1%); 20时 +1.259%(125笔) 与 23时 +0.280% 是好小时放行。
// 回测(1m/HOLD720/5seed): 3年持平(-0.5% 噪声内) / 2026H1 +2.5% / 2026-07~10 +24%(eq 530→657, 最低权益 368→426) / 2025 -14%。
func TestUsOpenBlockGate_2100_2300边界(t *testing.T) {
	g := usOpenBlockGate{spec: "21:00-23:00"}
	if !g.Enabled() {
		t.Fatal("spec非空必须启用")
	}
	bj := func(h, m int) int64 {
		return time.Date(2026, 12, 1, h, m, 0, 0, AsiaShanghai).UnixMilli()
	}
	cases := []struct {
		name string
		now  int64
		want bool
	}{
		{"20:59 放行", bj(20, 59), true},
		{"21:00 整点=禁", bj(21, 0), false},
		{"21:30 禁", bj(21, 30), false},
		{"22:59 禁", bj(22, 59), false},
		{"23:00 整点=放行", bj(23, 0), true},
		{"次日 00:30 放行", bj(0, 30), true},
		{"白天 14:00 放行", bj(14, 0), true},
	}
	for _, c := range cases {
		sig := &contract.Signal{Symbol: "X", Side: contract.SideSell}
		ctx := contract.MarketCtx{NowMs: c.now, Backtest: true}
		ok, why := g.Allow(sig, &PortfolioState{}, ctx)
		if ok != c.want {
			t.Fatalf("%s: got %v want %v (%s)", c.name, ok, c.want, why)
		}
	}
}

func TestUsOpenBlockGate_空spec恒放行(t *testing.T) {
	g := usOpenBlockGate{spec: ""}
	if g.Enabled() {
		t.Fatal("空spec必须禁用")
	}
	sig := &contract.Signal{Symbol: "X", Side: contract.SideSell}
	ctx := contract.MarketCtx{NowMs: time.Date(2026, 10, 6, 21, 30, 0, 0, AsiaShanghai).UnixMilli(), Backtest: true}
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

// [10-07] 多时段 spec: "21:20-23:00,02:00-03:00" 逐段判 + 跨夜段正确
func TestUsOpenBlockGate_多时段逐段判(t *testing.T) {
	g := usOpenBlockGate{spec: "21:20-23:00,02:00-03:00"}
	if !g.Enabled() {
		t.Fatal("多时段spec必须启用")
	}
	sig := &contract.Signal{Symbol: "X", Side: contract.SideSell}
	bj := func(h, m int) int64 {
		return time.Date(2026, 10, 6, h, m, 0, 0, AsiaShanghai).UnixMilli()
	}
	cases := []struct {
		name     string
		h, m     int
		wantAllow bool
	}{
		{"21:30在第一段禁", 21, 30, false},
		{"22:59在第一段禁", 22, 59, false},
		{"23:00出第一段放", 23, 0, true},
		{"01:59两段之间放", 1, 59, true},
		{"02:00入第二段禁", 2, 0, false},
		{"02:59在第二段禁", 2, 59, false},
		{"03:00出第二段放", 3, 0, true},
		{"12:00全外放", 12, 0, true},
	}
	for _, c := range cases {
		ctx := contract.MarketCtx{NowMs: bj(c.h, c.m), Backtest: true}
		allow, _ := g.Allow(sig, nil, ctx)
		if allow != c.wantAllow {
			t.Fatalf("%s (%02d:%02d): got allow=%v want=%v", c.name, c.h, c.m, allow, c.wantAllow)
		}
	}
}

// [10-07] 跨夜段: "23:30-01:00" 语义 = 23:30起 至次日01:00
func TestUsOpenBlockGate_跨夜段(t *testing.T) {
	g := usOpenBlockGate{spec: "23:30-01:00"}
	sig := &contract.Signal{Symbol: "X", Side: contract.SideSell}
	bj := func(h, m int) int64 {
		return time.Date(2026, 10, 6, h, m, 0, 0, AsiaShanghai).UnixMilli()
	}
	cases := []struct {
		name      string
		h, m      int
		wantAllow bool
	}{
		{"23:29放", 23, 29, true},
		{"23:30禁", 23, 30, false},
		{"00:30禁", 0, 30, false},
		{"01:00放", 1, 0, true},
	}
	for _, c := range cases {
		ctx := contract.MarketCtx{NowMs: bj(c.h, c.m), Backtest: true}
		allow, _ := g.Allow(sig, nil, ctx)
		if allow != c.wantAllow {
			t.Fatalf("%s (%02d:%02d): got allow=%v want=%v", c.name, c.h, c.m, allow, c.wantAllow)
		}
	}
}
