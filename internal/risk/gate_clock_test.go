package risk

// gate_clock_test.go — [2026-10-10 防线F1/P0-D1/P1-D2]
//   ① 5 个零测试闸的行为级测试(真实钟点调 Allow): session / btc_day_long / max_long_pos /
//      loss_cooldown / vol_gate_k
//   ② 墙钟边界探针: 22:59:59 放行 / 23:00:00 拦 (实盘 Backtest=false 路径)
//   ③ P0-D1 时间窗右移回归: 实盘判窗必须用墙钟(而非慢 5-10min 的 ctx.NowMs), 回测仍用 NowMs
//   ④ DST 转换瞬间: 3月第二周日 07:00UTC / 11月第一周日 06:00UTC 边界 ±1ms
//   ⑤ P1-D2 窗口串坏串 fail-closed(禁开): 全角冒号 / en-dash / 乱码不再静默放行

import (
	"strings"
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// withWall 注入假墙钟(仅测试; 生产恒 time.Now)。
func withWall(t *testing.T, ms int64) {
	t.Helper()
	old := wallNowMs
	wallNowMs = func() int64 { return ms }
	t.Cleanup(func() { wallNowMs = old })
}

func bj(y int, mo time.Month, d, h, m int) int64 {
	return time.Date(y, mo, d, h, m, 0, 0, AsiaShanghai).UnixMilli()
}

func sigSell() *contract.Signal  { return &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "X"} }
func sigBuy() *contract.Signal   { return &contract.Signal{Strategy: "lgb_long", Side: contract.SideBuy, Symbol: "X"} }

// ==================== ① 五个零测试闸 ====================

// [F1] sessionGate 真实钟点行为
func TestSessionGate_RealClock(t *testing.T) {
	g := sessionGate{on: true, buy: "6-23", sell: "0-24"}
	st := &PortfolioState{}
	cases := []struct {
		name string
		sig  *contract.Signal
		ms   int64
		want bool
	}{
		{"多单05:59 窗外拦", sigBuy(), bj(2026, 10, 8, 5, 59), false},
		{"多单06:00 整点放", sigBuy(), bj(2026, 10, 8, 6, 0), true},
		{"多单22:59 放", sigBuy(), bj(2026, 10, 8, 22, 59), true},
		{"多单23:00 整点拦", sigBuy(), bj(2026, 10, 8, 23, 0), false},
		{"空单03:00 放(sell 0-24)", sigSell(), bj(2026, 10, 9, 3, 0), true},
		{"空单23:59 放", sigSell(), bj(2026, 10, 8, 23, 59), true},
	}
	for _, c := range cases {
		allow, _ := g.Allow(c.sig, st, contract.MarketCtx{NowMs: c.ms, Backtest: true})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
	// 跨午夜窗 "23-6"
	gw := sessionGate{on: true, buy: "6-23", sell: "23-6"}
	for _, c := range []struct {
		name string
		ms   int64
		want bool
	}{
		{"跨夜窗23:30 放", bj(2026, 10, 8, 23, 30), true},
		{"跨夜窗02:00 放", bj(2026, 10, 9, 2, 0), true},
		{"跨夜窗07:00 拦", bj(2026, 10, 9, 7, 0), false},
		{"跨夜窗22:00 拦", bj(2026, 10, 8, 22, 0), false},
	} {
		allow, _ := gw.Allow(sigSell(), st, contract.MarketCtx{NowMs: c.ms, Backtest: true})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
	if (sessionGate{on: false, buy: "6-23", sell: "0-24"}).Enabled() {
		t.Fatal("on=false 必须禁用")
	}
	// [P1-D2] 坏串 fail-closed
	for _, bad := range []string{"6–23", "6:00-23:00", "6-2x", "6"} {
		gg := sessionGate{on: true, buy: bad, sell: "0-24"}
		allow, reason := gg.Allow(sigBuy(), st, contract.MarketCtx{NowMs: bj(2026, 10, 8, 12, 0), Backtest: true})
		if allow {
			t.Fatalf("坏串 %q 必须 fail-closed(禁开)", bad)
		}
		if !strings.Contains(reason, "解析失败") {
			t.Fatalf("坏串 %q 理由应含 解析失败, got %q", bad, reason)
		}
	}
}

// [F1] btcDayLongGate 行为
func TestBtcDayLongGate(t *testing.T) {
	g := btcDayLongGate{on: true}
	if !g.Enabled() {
		t.Fatal("on 必须启用")
	}
	cases := []struct {
		name     string
		open, px float64
		sig      *contract.Signal
		want     bool
	}{
		{"BTC日涨 多单放", 100, 101, sigBuy(), true},
		{"BTC日跌 多单拦", 100, 99, sigBuy(), false},
		{"BTC平盘 多单放(严格<0才拦)", 100, 100, sigBuy(), true},
		{"BTC日跌 空单放(只管多)", 100, 90, sigSell(), true},
		{"无BTC数据 多单放(fail-open)", 0, 0, sigBuy(), true},
	}
	for _, c := range cases {
		st := &PortfolioState{BtcDayOpen: c.open, BtcPrice: c.px}
		allow, _ := g.Allow(c.sig, st, contract.MarketCtx{})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
	if (btcDayLongGate{}).Enabled() {
		t.Fatal("默认必须禁用")
	}
}

// [F1] maxLongPosGate 行为
func TestMaxLongPosGate(t *testing.T) {
	g := maxLongPosGate{max: 2}
	if !g.Enabled() {
		t.Fatal("max>0 必须启用")
	}
	for _, c := range []struct {
		name string
		n    int
		sig  *contract.Signal
		want bool
	}{
		{"床位0 多单放", 0, sigBuy(), true},
		{"床位1 多单放", 1, sigBuy(), true},
		{"床位满2 多单拦", 2, sigBuy(), false},
		{"床位满2 空单放(只管多)", 2, sigSell(), true},
	} {
		allow, reason := g.Allow(c.sig, &PortfolioState{LongCount: c.n}, contract.MarketCtx{})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v (reason=%q)", c.name, allow, c.want, reason)
		}
	}
	if (maxLongPosGate{}).Enabled() {
		t.Fatal("max<=0 必须禁用(不限)")
	}
	if ok, _ := (maxLongPosGate{}).Allow(sigBuy(), &PortfolioState{LongCount: 99}, contract.MarketCtx{}); !ok {
		t.Fatal("禁用态必须放行")
	}
}

// [F1] lossCooldownGate 行为 (只读 CdUntil/Held)
func TestLossCooldownGate(t *testing.T) {
	g := lossCooldownGate{on: true}
	if !g.Enabled() {
		t.Fatal("on 必须启用")
	}
	now := bj(2026, 10, 8, 12, 0)
	fut, past := now+60000, now-60000
	cases := []struct {
		name string
		st   *PortfolioState
		want bool
	}{
		{"冷却中 拦", &PortfolioState{CdUntil: map[string]int64{"X": fut}}, false},
		{"冷却已过 放", &PortfolioState{CdUntil: map[string]int64{"X": past}}, true},
		{"已持仓 拦", &PortfolioState{Held: map[string]bool{"X": true}}, false},
		{"空状态 放", &PortfolioState{}, true},
		{"他币冷却 放(按币名隔离)", &PortfolioState{CdUntil: map[string]int64{"Y": fut}}, true},
	}
	for _, c := range cases {
		allow, _ := g.Allow(sigSell(), c.st, contract.MarketCtx{NowMs: now, Backtest: true})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
	if (lossCooldownGate{}).Enabled() {
		t.Fatal("on=false 必须禁用")
	}
}

// [F1] volGateKGate 行为
func TestVolGateKGate(t *testing.T) {
	g := volGateKGate{k: 1.5}
	if !g.Enabled() {
		t.Fatal("k>0 必须启用")
	}
	for _, c := range []struct {
		name string
		ratio float64
		nilSt bool
		want  bool
	}{
		{"波动2.0>K 拦", 2.0, false, false},
		{"波动=K 放(严格>)", 1.5, false, true},
		{"波动1.0 放", 1.0, false, true},
		{"无数据 放(fail-open)", 0, true, true},
	} {
		st := &PortfolioState{BtcVolRatio: c.ratio}
		if c.nilSt {
			st = &PortfolioState{}
		}
		allow, _ := g.Allow(sigSell(), st, contract.MarketCtx{})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
	if (volGateKGate{}).Enabled() {
		t.Fatal("k<=0 必须禁用")
	}
}

// ==================== ② 墙钟边界探针 (实盘 Backtest=false) ====================

// [F1/P0-D1] 22:59:59 放行 / 23:00:00 拦 —— 实盘墙钟路径的分钟粒度边界。
func TestWallClockBoundaryProbe_2259_2300(t *testing.T) {
	probes := []struct {
		name string
		allow func(ctx contract.MarketCtx) (bool, string)
	}{
		{"night_mom24", func(ctx contract.MarketCtx) (bool, string) {
			g := nightMom24Gate{hours: "23:00-06:00", pct: 5.0}
			st := &PortfolioState{SymChg24h: map[string]float64{"X": 6.0}}
			return g.Allow(sigSell(), st, ctx)
		}},
		{"us_open_block_dst", func(ctx contract.MarketCtx) (bool, string) {
			g := usOpenDstGate{summer: "23:00-06:00", winter: "23:00-06:00", weekend: "23:00-06:00"}
			return g.Allow(sigSell(), &PortfolioState{}, ctx)
		}},
		{"us_open_stock_block", func(ctx contract.MarketCtx) (bool, string) {
			g := stockTokenBlockGate{hours: "23:00-06:00"}
			sig := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "AAPL-USDT-SWAP"}
			return g.Allow(sig, &PortfolioState{}, ctx)
		}},
		{"us_open_block", func(ctx contract.MarketCtx) (bool, string) {
			g := usOpenBlockGate{spec: "23:00-06:00"}
			return g.Allow(sigSell(), &PortfolioState{}, ctx)
		}},
	}
	for _, p := range probes {
		withWall(t, bj(2026, 10, 8, 22, 59)+59000) // 22:59:59
		if ok, reason := p.allow(contract.MarketCtx{}); !ok {
			t.Fatalf("%s: 墙钟22:59:59 必须放行, got %q", p.name, reason)
		}
		withWall(t, bj(2026, 10, 8, 23, 0)) // 23:00:00
		if ok, _ := p.allow(contract.MarketCtx{}); ok {
			t.Fatalf("%s: 墙钟23:00:00 必须拦", p.name)
		}
	}
}

// ==================== ③ P0-D1 时间窗右移回归 ====================

// 实盘判窗必须看墙钟: ctx.NowMs(慢 5-10min 的已收盘 bar ts) 与墙钟打架时以墙钟为准。
func TestLiveWindowUsesWallClock_NotNowMs(t *testing.T) {
	g := nightMom24Gate{hours: "23:00-06:00", pct: 5.0}
	st := &PortfolioState{SymChg24h: map[string]float64{"X": 6.0}}

	// 墙钟 23:02(夜窗内) 但 ctx.NowMs=22:57(窗沿外, 旧实现=未生效, 拉盘币照开空)
	withWall(t, bj(2026, 10, 8, 23, 2))
	ctx := contract.MarketCtx{NowMs: bj(2026, 10, 8, 22, 57)}
	if ok, _ := g.Allow(sigSell(), st, ctx); ok {
		t.Fatal("P0-D1: 墙钟23:02 落夜窗, 必须拦(旧实现用 NowMs=22:57 漏放)")
	}

	// 墙钟 05:58(夜窗内) 但 ctx.NowMs=06:03(窗外) → 仍拦
	withWall(t, bj(2026, 10, 9, 5, 58))
	ctx = contract.MarketCtx{NowMs: bj(2026, 10, 9, 6, 3)}
	if ok, _ := g.Allow(sigSell(), st, ctx); ok {
		t.Fatal("P0-D1: 墙钟05:58 落夜窗, 必须拦")
	}

	// 墙钟 06:02(窗外) 但 ctx.NowMs=05:57(窗内, 旧实现=06:00-06:04 误拦) → 放
	withWall(t, bj(2026, 10, 9, 6, 2))
	ctx = contract.MarketCtx{NowMs: bj(2026, 10, 9, 5, 57)}
	if ok, reason := g.Allow(sigSell(), st, ctx); !ok {
		t.Fatalf("P0-D1: 墙钟06:02 已出夜窗, 必须放行(旧实现用 NowMs=05:57 误拦), got %q", reason)
	}

	// 周末会话日归属: 墙钟周六 00:30(周五夜) 但 ctx.NowMs 周五 23:55 —— usOpenDstGate 会话日按墙钟
	dst := usOpenDstGate{summer: "23:00-06:00", winter: "23:00-06:00", weekend: "23:00-06:00"}
	withWall(t, bj(2026, 10, 10, 0, 30)) // 2026-10-10 是周六
	ctx = contract.MarketCtx{NowMs: bj(2026, 10, 9, 23, 55)}
	if ok, _ := dst.Allow(sigSell(), &PortfolioState{}, ctx); ok {
		t.Fatal("墙钟周六00:30 落周末窗(23:00-06:00), 必须拦")
	}

	// 回测(Backtest=true) 仍按 ctx.NowMs 判窗, 不受墙钟影响
	withWall(t, bj(2026, 10, 8, 12, 0)) // 墙钟正午
	ctx = contract.MarketCtx{NowMs: bj(2026, 10, 8, 23, 30), Backtest: true}
	if ok, _ := g.Allow(sigSell(), st, ctx); ok {
		t.Fatal("回测必须按 ctx.NowMs=23:30 判窗并拦截")
	}
	ctx = contract.MarketCtx{NowMs: bj(2026, 10, 8, 12, 0), Backtest: true}
	withWall(t, bj(2026, 10, 8, 23, 30)) // 墙钟夜窗也不能影响回测
	if ok, _ := g.Allow(sigSell(), st, ctx); !ok {
		t.Fatal("回测 ctx.NowMs=12:00 在窗外, 必须放行(墙钟不得串入回测)")
	}
}

// ==================== ④ DST 转换瞬间 ====================

// usDST 边界 ±1ms: 3月第二周日 07:00UTC 起 / 11月第一周日 06:00UTC 止。
func TestUsDST_TransitionInstants(t *testing.T) {
	utc := func(y int, mo time.Month, d, h, mi, s int) int64 {
		return time.Date(y, mo, d, h, mi, s, 0, time.UTC).UnixMilli()
	}
	cases := []struct {
		name string
		ms   int64
		want bool
	}{
		// 2026: 夏令起 3-08(第二个周日) 07:00UTC; 冬令起 11-01(第一个周日) 06:00UTC
		{"2026起-1ms 冬令(精确)", utc(2026, 3, 8, 7, 0, 0) - 1, false},
		{"2026起+0ms 夏令", utc(2026, 3, 8, 7, 0, 0), true},
		{"2026止-1ms 夏令", utc(2026, 11, 1, 6, 0, 0) - 1, true},
		{"2026止+0ms 冬令", utc(2026, 11, 1, 6, 0, 0), false},
		// 2025: 起 3-09 / 止 11-02
		{"2025起-1ms 冬令", utc(2025, 3, 9, 7, 0, 0) - 1, false},
		{"2025起+0ms 夏令", utc(2025, 3, 9, 7, 0, 0), true},
		{"2025止-1ms 夏令", utc(2025, 11, 2, 6, 0, 0) - 1, true},
		{"2025止+0ms 冬令", utc(2025, 11, 2, 6, 0, 0), false},
	}
	for _, c := range cases {
		if got := usDST(c.ms); got != c.want {
			t.Fatalf("%s: usDST=%v want %v", c.name, got, c.want)
		}
	}
}

// usOpenDstGate 在 DST 转换瞬间/转换后首个工作日的窗选择。
func TestUsOpenDstGate_TransitionSwitch(t *testing.T) {
	g := usOpenDstGate{summer: "21:00-22:00", winter: "23:00-24:00", weekend: ""}
	st := &PortfolioState{}
	// 转换瞬间都是周日 → 会话日=周末 → weekend="" 恒放行 (钉住现状语义)
	for _, c := range []struct {
		name string
		ms   int64
	}{
		{"夏令起瞬间(2026-03-08 15:00北京=07:00UTC)", bj(2026, 3, 8, 15, 0)},
		{"冬令起瞬间(2026-11-01 14:00北京=06:00UTC)", bj(2026, 11, 1, 14, 0)},
	} {
		if ok, reason := g.Allow(sigSell(), st, contract.MarketCtx{NowMs: c.ms, Backtest: true}); !ok {
			t.Fatalf("%s: 周末窗=off 必须放行, got %q", c.name, reason)
		}
	}
	// 转换后首个工作日(周一): 夏令窗/冬令窗切换生效
	cases := []struct {
		name string
		ms   int64
		want bool
	}{
		{"2026-03-09(周一)21:30 夏令窗内拦", bj(2026, 3, 9, 21, 30), false},
		{"2026-03-09(周一)23:30 夏令窗外放", bj(2026, 3, 9, 23, 30), true},
		{"2026-11-02(周一)21:30 冬令窗外放", bj(2026, 11, 2, 21, 30), true},
		{"2026-11-02(周一)23:30 冬令窗内拦", bj(2026, 11, 2, 23, 30), false},
	}
	for _, c := range cases {
		allow, _ := g.Allow(sigSell(), st, contract.MarketCtx{NowMs: c.ms, Backtest: true})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
}

// ==================== ⑤ P1-D2 坏串 fail-closed ====================

// 全角冒号/en-dash/乱码窗口串: 旧实现静默跳过=整窗死亡 fail-open; 现在必须禁开。
func TestWindowSpecsFailClosed(t *testing.T) {
	badSpecs := []string{"23：00-06:00", "23:00–06:00", "23:00-06:00,garbage", "25:00-26:00"}
	noon := contract.MarketCtx{NowMs: bj(2026, 10, 8, 12, 0), Backtest: true}
	for _, spec := range badSpecs {
		checks := []struct {
			name string
			allow func() (bool, string)
		}{
			{"us_open_block", func() (bool, string) {
				return usOpenBlockGate{spec: spec}.Allow(sigSell(), &PortfolioState{}, noon)
			}},
			{"night_mom24", func() (bool, string) {
				g := nightMom24Gate{hours: spec, pct: 5.0}
				return g.Allow(sigSell(), &PortfolioState{SymChg24h: map[string]float64{"X": 6.0}}, noon)
			}},
			{"us_open_stock_block", func() (bool, string) {
				sig := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: "AAPL-USDT-SWAP"}
				return stockTokenBlockGate{hours: spec}.Allow(sig, &PortfolioState{}, noon)
			}},
			{"us_open_block_dst", func() (bool, string) {
				g := usOpenDstGate{summer: spec, winter: spec, weekend: spec}
				return g.Allow(sigSell(), &PortfolioState{}, noon)
			}},
		}
		for _, c := range checks {
			allow, reason := c.allow()
			if allow {
				t.Fatalf("%s 坏串 %q: 必须 fail-closed(禁开), 不能静默放行", c.name, spec)
			}
			if !strings.Contains(reason, "解析失败") {
				t.Fatalf("%s 坏串 %q: 理由应含 解析失败, got %q", c.name, spec, reason)
			}
		}
	}
	// 好串仍正常
	if !parseWindowSpec("23:00-06:00") || !parseWindowSpec("21:20-23:00,02:00-03:00") || !parseWindowSpec("00:00-24:00") {
		t.Fatal("合法窗口串必须解析成功")
	}
	if parseWindowSpec("") || parseWindowSpec("23：00-06:00") {
		t.Fatal("空串/坏串必须判非法")
	}
}

// ValidateWindowSpecs: 启动校验逐键报出坏串。
func TestValidateWindowSpecs(t *testing.T) {
	cfg := Config{
		SessionBuy:         "6-23",
		SessionSell:        "0-24",
		UsOpenBlock:        "21:20-23:00",
		NightMom24Hours:    "23:00–06:00", // en-dash 坏串
		UsOpenStockBlock:   "00:00-24:00",
		UsOpenBlockSummer:  "23：00-06:00", // 全角冒号坏串
		UsOpenBlockWinter:  "23:00-06:00",
		UsOpenBlockWeekend: "",
	}
	bad := ValidateWindowSpecs(cfg)
	if len(bad) != 2 {
		t.Fatalf("应报出 2 个坏串, got %v", bad)
	}
	if _, ok := bad["gates.night_mom24_hours"]; !ok {
		t.Fatalf("缺 night_mom24_hours: %v", bad)
	}
	if _, ok := bad["gates.us_open_block_summer"]; !ok {
		t.Fatalf("缺 us_open_block_summer: %v", bad)
	}
	if len(ValidateWindowSpecs(Config{SessionBuy: "6-23", SessionSell: "0-24", UsOpenStockBlock: "00:00-24:00"})) != 0 {
		t.Fatal("全好串必须零告警")
	}
	bad2 := ValidateWindowSpecs(Config{SessionSell: "6:00-23:00"})
	if _, ok := bad2["gates.session_sell"]; !ok {
		t.Fatalf("session_sell 坏串未报: %v", bad2)
	}
}
