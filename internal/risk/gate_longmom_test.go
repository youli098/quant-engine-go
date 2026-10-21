package risk

import (
	"math"
	"testing"

	"quant-engine/internal/contract"
)

// flat 构造 n 根平盘 5m K 线 (O=H=L=C=px), 用于精确控制 momPct 的参照点。
func flat(n int, px float64) []contract.OHLC {
	c := make([]contract.OHLC, n)
	for i := range c {
		c[i] = contract.OHLC{Ts: int64(i) * 300000, Open: px, High: px, Low: px, Close: px}
	}
	return c
}

// setRef 把第 idx 根的收盘改成 last/x, 使 momPct(lag = len-1-idx) 恰好 = x。
func setRef(c []contract.OHLC, idx int, last, x float64) {
	c[idx].Close = last / (1 + x)
}

func buySig() *contract.Signal {
	return &contract.Signal{Side: contract.SideBuy, Symbol: "IOST-USDT-SWAP", Strategy: "lr_long"}
}

func sellSig() *contract.Signal {
	return &contract.Signal{Side: contract.SideSell, Symbol: "IOST-USDT-SWAP", Strategy: "lr_short"}
}

// TestLongMomGate_Side 空单必须零影响(本闸只拦多)。
func TestLongMomGate_Side(t *testing.T) {
	g := longMomGate{on: true, m5dMax: 100, atrMax: 4, m1dLo: 5, m1dHi: 15, m6hMax: 3}
	c := flat(1500, 1.0)
	// 把四条指标全部打成必拦状态
	setRef(c, 59, 1.0, 2.5)      // m5d +250%
	setRef(c, 1499-72, 1.0, 0.5) // m6h +50%
	c[1499].Close = 1.5
	g2 := g
	ok, why := g2.Allow(sellSig(), nil, contract.MarketCtx{C5m: c})
	if !ok {
		t.Fatalf("空单被拦 = 严重回归: %s", why)
	}
	ok, why = g2.Allow(buySig(), nil, contract.MarketCtx{C5m: c})
	if ok {
		t.Fatalf("多单在这组数据下应被拦, 实际放行")
	}
	t.Logf("多单拦截理由: %s", why)
}

// TestLongMomGate_M5d 5日涨幅闸: 严格 > 才拦。
func TestLongMomGate_M5d(t *testing.T) {
	g := longMomGate{on: true, m5dMax: 100}
	for _, tc := range []struct {
		name string
		x    float64
		want bool // true = 拦截
	}{
		{"+101%(超阈值)", 1.01, true},
		{"+100%(等于阈值)", 1.00, false},
		{"+99%", 0.99, false},
		{"-20%", -0.20, false},
	} {
		c := flat(1500, 1.0)
		setRef(c, 59, 1.0, tc.x) // lag=1440 → idx 59
		ok, why := g.Allow(buySig(), nil, contract.MarketCtx{C5m: c})
		if blocked := !ok; blocked != tc.want {
			t.Fatalf("%s: blocked=%v want=%v (%s)", tc.name, blocked, tc.want, why)
		}
	}
}

// TestLongMomGate_M1dBand 24h 涨幅禁带 [lo, hi): 左闭右开。
func TestLongMomGate_M1dBand(t *testing.T) {
	g := longMomGate{on: true, m1dLo: 5, m1dHi: 15}
	for _, tc := range []struct {
		name string
		x    float64
		want bool
	}{
		// 注: 精确等于阈值受 float64 往返(先 1/(1+x) 再 x)误差影响, 不能作为断言;
		//     生产用严格 > 比较(与回测 ~(F>x) 同口径), 故用 ±0.1% 邻域钉边界语义。
		{"+4.9%(带外)", 0.049, false},
		{"+5.1%(刚进带)", 0.051, true},
		{"+8.9%(带内)", 0.089, true},
		{"+14.9%(带内,近右界)", 0.149, true},
		{"+15.1%(右界外)", 0.151, false},
		{"+37.6%(IOST实盘画像)", 0.376, false},
	} {
		c := flat(1500, 1.0)
		setRef(c, 1499-288, 1.0, tc.x) // lag=288 → idx 1211
		ok, why := g.Allow(buySig(), nil, contract.MarketCtx{C5m: c})
		if blocked := !ok; blocked != tc.want {
			t.Fatalf("%s: blocked=%v want=%v (%s)", tc.name, blocked, tc.want, why)
		}
	}
}

// TestLongMomGate_M6h 6h 涨幅闸 —— IOST 实盘 +8.5% 必须被拦。
func TestLongMomGate_M6h(t *testing.T) {
	g := longMomGate{on: true, m6hMax: 3}
	for _, tc := range []struct {
		name string
		x    float64
		want bool
	}{
		{"+8.5%(IOST实盘画像)", 0.085, true},
		{"+3.1%", 0.031, true},
		{"+2.9%(阈值下)", 0.029, false},
		{"+2%", 0.02, false},
	} {
		c := flat(1500, 1.0)
		setRef(c, 1499-72, 1.0, tc.x) // lag=72 → idx 1427
		ok, why := g.Allow(buySig(), nil, contract.MarketCtx{C5m: c})
		if blocked := !ok; blocked != tc.want {
			t.Fatalf("%s: blocked=%v want=%v (%s)", tc.name, blocked, tc.want, why)
		}
	}
}

// TestLongMomGate_ATR ATR14% 闸: 振幅 5% 拦 / 3% 放。
func TestLongMomGate_ATR(t *testing.T) {
	g := longMomGate{on: true, atrMax: 4}
	mk := func(amp float64) []contract.OHLC {
		c := flat(400, 100)
		for i := range c {
			c[i].High = 100 * (1 + amp/2)
			c[i].Low = 100 * (1 - amp/2)
		}
		return c
	}
	if ok, why := g.Allow(buySig(), nil, contract.MarketCtx{C5m: mk(0.05)}); ok {
		t.Fatalf("ATR14≈5%% 应拦多, 实际放行")
	} else {
		t.Logf("5%% 拦截理由: %s", why)
	}
	if ok, why := g.Allow(buySig(), nil, contract.MarketCtx{C5m: mk(0.03)}); !ok {
		t.Fatalf("ATR14≈3%% 应放行, 实际拦: %s", why)
	}
	// 数值正确性: 振幅 2% → atrPct ≈ 2.0
	if a, ok := atrPct(mk(0.02), 14); !ok || math.Abs(a-2.0) > 0.05 {
		t.Fatalf("atrPct(2%%振幅) = %.4f ok=%v, 期望 2.0±0.05", a, ok)
	}
}

// TestLongMomGate_FailOpen 数据不足/闸关 一律放行(与回测 NaN→保留 同口径)。
func TestLongMomGate_FailOpen(t *testing.T) {
	g := longMomGate{on: true, m5dMax: 100, atrMax: 4, m1dLo: 5, m1dHi: 15, m6hMax: 3}
	c := flat(100, 1.0) // 不足 1441 根, 也不足 289 根
	if ok, why := g.Allow(buySig(), nil, contract.MarketCtx{C5m: c}); !ok {
		t.Fatalf("数据不足应 fail-open, 实际拦: %s", why)
	}
	off := longMomGate{on: false, m5dMax: 100, atrMax: 4, m1dLo: 5, m1dHi: 15, m6hMax: 3}
	c2 := flat(1500, 1.0)
	setRef(c2, 1499-72, 1.0, 0.5)
	if ok, _ := off.Allow(buySig(), nil, contract.MarketCtx{C5m: c2}); !ok {
		t.Fatal("on=false 必须放行")
	}
	if off.Enabled() {
		t.Fatal("on=false 时 Enabled 必须 false")
	}
	zero := longMomGate{on: true} // 全 0 = off
	if zero.Enabled() {
		t.Fatal("全 0 阈值必须 Enabled=false(0=off 惯例)")
	}
}

// TestLongMomGate_Enabled 任一子闸 >0 且 on 才启用。
func TestLongMomGate_Enabled(t *testing.T) {
	cases := []struct {
		g    longMomGate
		want bool
	}{
		{longMomGate{on: true, m5dMax: 100}, true},
		{longMomGate{on: true, atrMax: 4}, true},
		{longMomGate{on: true, m1dLo: 5, m1dHi: 15}, true},
		{longMomGate{on: true, m6hMax: 3}, true},
		{longMomGate{on: true, m1dLo: 15, m1dHi: 5}, false}, // 倒带 = off
		{longMomGate{on: true, m1dLo: 5}, false},            // 只给 lo = off
	}
	for i, c := range cases {
		if got := c.g.Enabled(); got != c.want {
			t.Fatalf("case %d Enabled=%v want=%v", i, got, c.want)
		}
	}
}

// TestLongMomGate_PipelineIntegration 在真实 Pipeline 顺序里必须真的触发(防"配了但没接线")。
func TestLongMomGate_PipelineIntegration(t *testing.T) {
	cfg := Default()
	cfg.LongMomOn = true
	cfg.LongM6hMaxPct = 3
	p := NewPipeline(cfg)
	c := flat(1500, 1.0)
	setRef(c, 1499-72, 1.0, 0.085) // m6h = +8.5% (IOST 画像)
	ctx := contract.MarketCtx{Symbol: "IOST-USDT-SWAP", C5m: c}
	ok, why := p.Check(buySig(), &PortfolioState{}, ctx, false)
	if ok {
		t.Fatalf("Pipeline 未拦 6h+8.5%% 多单 = 闸未接线")
	}
	t.Logf("Pipeline 拦截: %s", why)
	// 同一根 K 线上的空单必须照常放行(闸只拦多)
	if ok, why := p.Check(sellSig(), &PortfolioState{}, ctx, false); !ok {
		t.Fatalf("Pipeline 误拦空单: %s", why)
	}
}
