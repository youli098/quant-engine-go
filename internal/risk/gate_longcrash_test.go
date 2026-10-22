package risk

import (
	"testing"

	"quant-engine/internal/contract"
)

// ===== [10-22 山寨阴跌闸 longCrashGate] 行为测试 =====
// 语义: 只拦 SideBuy; 本币 6h 跌 > crashPct 且 |BTC 6h| < btcCalmPct → 拦。
// 边界与回测严格一致: 回测条件 `M6 < -X && abs(BTC6) < Y` => 等号一律放行。
// 未知一律 fail-open(预热期不能把多单全灭)。

// mkC5m 造 200 根平盘 K 线, 并让 momPct(C5m, 72) 精确等于 m6hPct(百分点)。
func mkC5m(m6hPct float64) []contract.OHLC {
	c := flat(200, 1.0)
	setRef(c, 199-72, 1.0, m6hPct/100)
	return c
}

func crashCtx(m6hPct, btc6Pct float64, btcOK bool) contract.MarketCtx {
	return contract.MarketCtx{C5m: mkC5m(m6hPct), Btc6hPct: btc6Pct, Btc6hOK: btcOK}
}

func TestLongCrashGate_关闸放行(t *testing.T) {
	g := longCrashGate{on: false, crashPct: 5, btcCalmPct: 1}
	if ok, why := g.Allow(buySig(), nil, crashCtx(-20, 0, true)); !ok {
		t.Fatalf("关闸必须放行, 实际拦: %s", why)
	}
}

func TestLongCrashGate_空单零影响(t *testing.T) {
	g := longCrashGate{on: true, crashPct: 5, btcCalmPct: 1}
	// 把条件全打成必拦状态(本币跌20% + BTC横盘)
	if ok, why := g.Allow(sellSig(), nil, crashCtx(-20, 0, true)); !ok {
		t.Fatalf("空单被拦 = 严重回归(本闸只拦多), 实际: %s", why)
	}
}

// 核心用例: GRVT 10-22 09:14 真实画像 (本币6h -13.31%, BTC 6h -0.09%)
func TestLongCrashGate_山寨阴跌必拦(t *testing.T) {
	g := longCrashGate{on: true, crashPct: 5, btcCalmPct: 1}
	cases := []struct {
		name       string
		m6h, btc6  float64
	}{
		{"GRVT09:14", -13.31, -0.09},
		{"GRVT09:32", -15.43, -0.55},
		{"just over threshold", -5.01, 0},
		{"deep crash", -40, 0.99},
		{"btc minus side calm", -8, -0.99},
	}
	for _, c := range cases {
		if ok, why := g.Allow(buySig(), nil, crashCtx(c.m6h, c.btc6, true)); ok {
			t.Fatalf("[%s] 本币跌%.2f%% + BTC %.2f%% 应拦多, 实际放行", c.name, c.m6h, c.btc6)
		} else {
			t.Logf("[%s] 拦: %s", c.name, why)
		}
	}
}

// BTC 同跌 = 全市场跌, 属"跌后抄底"正肉(回测 +74.4bp/笔) → 必须放行
func TestLongCrashGate_BTC同跌放行(t *testing.T) {
	g := longCrashGate{on: true, crashPct: 5, btcCalmPct: 1}
	cases := []struct{ name string; m6h, btc6 float64 }{
		{"IOST11:03 real", -34.84, -2.04},
		{"btc -1.01", -10, -1.01},
		{"btc -5", -10, -5},
	}
	for _, c := range cases {
		if ok, why := g.Allow(buySig(), nil, crashCtx(c.m6h, c.btc6, true)); !ok {
			t.Fatalf("[%s] BTC 同跌(%+.2f%%)不算山寨阴跌, 应放行, 实际拦: %s", c.name, c.btc6, why)
		}
	}
}

// BTC 同涨也放行(BTC 涨 + 本币跌 = 弱者, 不是本闸管的范围)
func TestLongCrashGate_BTC涨放行(t *testing.T) {
	g := longCrashGate{on: true, crashPct: 5, btcCalmPct: 1}
	for _, b := range []float64{1.0, 1.5, 5} {
		if ok, why := g.Allow(buySig(), nil, crashCtx(-20, b, true)); !ok {
			t.Fatalf("BTC %+.2f%% (非横盘) 应放行, 实际拦: %s", b, why)
		}
	}
}

// 本币没跌够阈值 → 放行 (回归"只按本币跌拦=砍赚钱单"的教训)
func TestLongCrashGate_没跌够放行(t *testing.T) {
	g := longCrashGate{on: true, crashPct: 5, btcCalmPct: 1}
	for _, m := range []float64{0, -1, -4.99, 3, 10} {
		if ok, why := g.Allow(buySig(), nil, crashCtx(m, 0, true)); !ok {
			t.Fatalf("本币6h %.2f%% 未跌破 -5%%, 应放行, 实际拦: %s", m, why)
		}
	}
}

// 边界: 与回测 `M6 < -X` / `abs(BTC6) < Y` 严格一致 → 等号放行
func TestLongCrashGate_边界等号放行(t *testing.T) {
	g := longCrashGate{on: true, crashPct: 5, btcCalmPct: 1}
	if ok, why := g.Allow(buySig(), nil, crashCtx(-5.0, 0, true)); !ok {
		t.Fatalf("本币6h == -5.00%% (等号) 应放行(回测用严格小于), 实际拦: %s", why)
	}
	if ok, why := g.Allow(buySig(), nil, crashCtx(-20, 1.0, true)); !ok {
		t.Fatalf("|BTC6h| == 1.00%% (等号) 应放行(回测用严格小于), 实际拦: %s", why)
	}
	if ok, why := g.Allow(buySig(), nil, crashCtx(-20, -1.0, true)); !ok {
		t.Fatalf("|BTC6h| == 1.00%%(负向等号) 应放行, 实际拦: %s", why)
	}
}

// BTC 未知 → fail-open (预热期不能把多单全灭)
func TestLongCrashGate_BTC未知放行(t *testing.T) {
	g := longCrashGate{on: true, crashPct: 5, btcCalmPct: 1}
	ctx := crashCtx(-20, 0, false) // Btc6hOK=false
	if ok, why := g.Allow(buySig(), nil, ctx); !ok {
		t.Fatalf("BTC 6h 未知必须 fail-open, 实际拦: %s", why)
	}
}

// 本币 K 线不足 73 根 → fail-open
func TestLongCrashGate_K线不足放行(t *testing.T) {
	g := longCrashGate{on: true, crashPct: 5, btcCalmPct: 1}
	ctx := contract.MarketCtx{C5m: flat(50, 1.0), Btc6hPct: 0, Btc6hOK: true}
	if ok, why := g.Allow(buySig(), nil, ctx); !ok {
		t.Fatalf("C5m 不足 73 根必须 fail-open, 实际拦: %s", why)
	}
	ctx2 := contract.MarketCtx{Btc6hPct: 0, Btc6hOK: true} // C5m 为 nil
	if ok, why := g.Allow(buySig(), nil, ctx2); !ok {
		t.Fatalf("C5m 为 nil 必须 fail-open, 实际拦: %s", why)
	}
}

// 参数缺失(0) = 实质 off
func TestLongCrashGate_参数缺失放行(t *testing.T) {
	for _, g := range []longCrashGate{
		{on: true, crashPct: 0, btcCalmPct: 1},
		{on: true, crashPct: 5, btcCalmPct: 0},
		{on: true, crashPct: 0, btcCalmPct: 0},
	} {
		if ok, why := g.Allow(buySig(), nil, crashCtx(-50, 0, true)); !ok {
			t.Fatalf("参数为0应视为off放行(%+v), 实际拦: %s", g, why)
		}
	}
}

func TestLongCrashGate_Enabled与Name(t *testing.T) {
	if (longCrashGate{on: true}).Name() != "long_crash" {
		t.Fatal("Name 必须为 long_crash(日志/限流聚合按此分组)")
	}
	if !(longCrashGate{on: true}).Enabled() {
		t.Fatal("on=true 时 Enabled 必须 true")
	}
	if (longCrashGate{on: false}).Enabled() {
		t.Fatal("on=false 时 Enabled 必须 false")
	}
}

// Pipeline 集成: 走完整管道, 确认本闸真的在链上且顺序不影响结论
func TestLongCrashGate_PipelineIntegration(t *testing.T) {
	cfg := Default()
	cfg.LongCrashOn = true
	cfg.LongCrashPct = 5
	cfg.LongBtcCalmPct = 1
	cfg.LongStockBlock = false // 隔离: 不让美股闸抢先拦
	cfg.LongMomOn = false      // 隔离: 不让四闸抢先拦
	p := NewPipeline(cfg)
	st := &PortfolioState{}
	ctx := crashCtx(-20, 0, true)
	if ok, why := p.Check(buySig(), st, ctx, false); ok {
		t.Fatalf("Pipeline 中山寨阴跌单应被拦, 实际放行")
	} else {
		t.Logf("Pipeline 拦: %s", why)
	}
	// 关掉本闸后同一信号必须放行(证明拦截确实来自本闸)
	cfg2 := Default()
	cfg2.LongCrashOn = false
	cfg2.LongStockBlock = false
	cfg2.LongMomOn = false
	p2 := NewPipeline(cfg2)
	if ok, why := p2.Check(buySig(), st, ctx, false); !ok {
		t.Fatalf("关掉 long_crash 后同一信号应放行, 实际拦: %s", why)
	}
}