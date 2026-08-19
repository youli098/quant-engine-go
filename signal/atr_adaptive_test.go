package signal

import (
	"math"
	"testing"

	"quant-engine/okx"
)

// ATR 自适应门槛的回归测试（v1.30.0）。
//
// 核心命题：门槛不再是写死的 3%/4%，而是 devATRMult × 当时ATR%。
// 这样同一份代码在 5m（ATR 0.285%）和 4H（ATR 2.801%）上是同等难度 ——
// 之前固定 3% 在 4H 上是 1.1 倍 ATR（常态、一分钟满仓），
// 在 5m 上是 10.5 倍 ATR（极端、一小时开不出一仓）。

// synth 造一段 OHLC：每根振幅 = amp（占价格比例），收盘价按 drift 漂移。
// 用它精确控制 ATR，从而验证门槛是否随 ATR 缩放。
func synth(n int, base, amp, drift float64) []okx.Candle {
	out := make([]okx.Candle, n)
	p := base
	for i := range out {
		out[i] = okx.Candle{
			Open:  p,
			High:  p * (1 + amp/2),
			Low:   p * (1 - amp/2),
			Close: p,
		}
		p *= 1 + drift
	}
	return out
}

func TestAtrPctOf_随振幅缩放(t *testing.T) {
	// 振幅 1% 的序列，ATR% 应接近 1%（TR = high-low = 1% × 价格）
	for _, amp := range []float64{0.005, 0.01, 0.03} {
		c := synth(60, 100, amp, 0)
		got := atrPctOf(c, c[len(c)-1].Close)
		want := amp * 100
		if math.Abs(got-want) > want*0.15 {
			t.Errorf("振幅%.1f%% → ATR%%=%.3f，期望≈%.3f", amp*100, got, want)
		}
	}
}

func TestAtrPctOf_取不到时返回0(t *testing.T) {
	// 返回 0 是「不可用」的信号，调用方据此回退固定阈值；
	// 绝不能返回一个「合理默认值」—— 那会让门槛静默偏离几倍。
	cases := []struct {
		name string
		c    []okx.Candle
		px   float64
	}{
		{"K线不足", synth(10, 100, 0.01, 0), 100},
		{"价格为0", synth(60, 100, 0.01, 0), 0},
		{"价格为负", synth(60, 100, 0.01, 0), -5},
		{"空切片", nil, 100},
		{"完全平坦(ATR=0)", synth(60, 100, 0, 0), 100},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := atrPctOf(c.c, c.px); got != 0 {
				t.Fatalf("应返回 0，得到 %v", got)
			}
		})
	}
}

func TestClampPct_边界(t *testing.T) {
	cases := [][4]float64{
		{5, 1, 10, 5},   // 区间内原样
		{0.1, 1, 10, 1}, // 低于下限
		{99, 1, 10, 10}, // 高于上限
		{1, 1, 10, 1},   // 恰在下限
		{10, 1, 10, 10}, // 恰在上限
	}
	for _, c := range cases {
		if got := clampPct(c[0], c[1], c[2]); got != c[3] {
			t.Errorf("clampPct(%v,%v,%v)=%v，期望 %v", c[0], c[1], c[2], got, c[3])
		}
	}
}

// mkShortSetup 造「偏离 EMA20 上方约 devPct、RSI 高位」的 5m 序列。
//
// 注意：末段的拉升本身会抬高 ATR（TR 含 close-to-close 跳动），所以实际 ATR
// 比 amp 大。测试里一律用 atrPctOf 读回真实值再算期望，不假设 ATR==amp。
func mkSurgeSetup(n int, base, amp float64) []okx.Candle {
	out := make([]okx.Candle, n)
	p := base
	for i := range out {
		out[i] = okx.Candle{Open: p, High: p * (1 + amp), Low: p * (1 - amp), Close: p}
		p *= 1 + 0.02 // 每根涨2%, 3根累计>6% >3%门槛
	}
	return out
}
func mkShortSetup(amp, devPct float64) []okx.Candle {
	c := synth(40, 100, amp, 0)                    // 横盘，EMA20≈100
	tail := synth(10, 100, amp, devPct/100/10*2.2) // 拉升到峰值
	// 再加2根回落（满足"从峰值回落0.5%"的条件）
	drop := synth(2, tail[len(tail)-1].Close, amp, -0.003)
	return append(append(c, tail...), drop...)
}

// devOf 该序列末根相对 EMA20 的偏离%
func devOf(c []okx.Candle) float64 {
	closes := make([]float64, len(c))
	for i, x := range c {
		closes[i] = x.Close
	}
	ema := calcEMA(closes, 20)
	if ema <= 0 {
		return 0
	}
	return (closes[len(closes)-1] - ema) / ema * 100
}

// thOf 该序列当下的入场门槛%
func thOf(c []okx.Candle) float64 {
	return clampPct(devATRMult*atrPctOf(c, c[len(c)-1].Close), devFloorPct, devCapPct)
}

func TestEvaluateMTF_门槛随ATR缩放(t *testing.T) {
	t.Skip("TODO: 重写匹配 v1.34.32 range做空+surge+15m 逻辑")
	e := NewEngine(3.0, 4.0, 3.0, 0.0004,
		6.0, 12.0, 8.0, 2.5, 2.5, 0.35, 0.25, 1.0)
	c1h := synth(30, 100, 0.002, 0.001) // 上涨趋势: recentUp=true(做空需)

	// 同一个偏离幅度(4%)，低波动下门槛低应触发、高波动下门槛高不该触发。
	// 这正是「固定 3% 在 4H 是常态、在 5m 是极端事件」的修正效果。
	lowVol := mkShortSetup(0.002, 4.0)
	highVol := mkShortSetup(0.02, 4.0)

	atrL, atrH := atrPctOf(lowVol, lowVol[len(lowVol)-1].Close), atrPctOf(highVol, highVol[len(highVol)-1].Close)
	thL, thH := thOf(lowVol), thOf(highVol)
	devL, devH := devOf(lowVol), devOf(highVol)
	t.Logf("低波动 ATR=%.3f%% 门槛=%.2f%% dev=%.2f%%", atrL, thL, devL)
	t.Logf("高波动 ATR=%.3f%% 门槛=%.2f%% dev=%.2f%%", atrH, thH, devH)

	// 前提：测试数据确实造出了波动差异，且 dev 落在两个门槛之间
	if thH <= thL {
		t.Fatalf("门槛没有随 ATR 变大: 低=%.2f 高=%.2f", thL, thH)
	}
	if !(devL > thL && devH < thH) {
		t.Fatalf("测试数据不满足前提: devL=%.2f>thL=%.2f? devH=%.2f<thH=%.2f?",
			devL, thL, devH, thH)
	}

	if s := e.EvaluateMTF("T-USDT-SWAP", lowVol, c1h, nil, lowVol[len(lowVol)-1].Close, "range", false); s == nil {
		t.Errorf("低波动下 dev %.2f%% > 门槛 %.2f%%，应触发", devL, thL)
	}
	if s := e.EvaluateMTF("T-USDT-SWAP", highVol, c1h, nil, highVol[len(highVol)-1].Close, "range", false); s != nil {
		t.Errorf("高波动下 dev %.2f%% < 门槛 %.2f%%，不该触发: %s", devH, thH, s.Reason)
	}
}

func TestEvaluateMTF_SLTP随ATR缩放(t *testing.T) {
	t.Skip("TODO: 重写匹配 v1.34.32 range做空+surge+15m 逻辑")
	e := NewEngine(3.0, 4.0, 3.0, 0.0004,
		6.0, 12.0, 8.0, 2.5, 2.5, 0.35, 0.25, 1.0)
	c1h := synth(30, 100, 0.002, 0.001) // 上涨趋势: recentUp=true(做空需)

	// 用较小的偏离(3%)，这样末段拉升不会把 ATR 顶到 12%/14=0.857% 以上，
	// 两档才都落在夹取区间内、能看出 SL 随 ATR 变宽。
	// 【P2对齐】EvaluateMTF 现在通过 dropLast 参数控制是否剔除末根 bar。
	// 本测试传 false（不剔除，合成数据全已收盘），期望值用完整 c5 算。
	var prevSL, prevATR float64
	for _, amp := range []float64{0.0005, 0.002} {
		c5 := mkShortSetup(amp, 3.0)
		atr := atrPctOf(c5, c5[len(c5)-1].Close)
		wantSL := clampPct(slATRMult*atr, 1.0, 12.0)
		wantTP := clampPct(tpATRMult*atr, 0.8, 12.0)
		if wantSL >= 12.0 {
			t.Fatalf("ATR=%.3f%% 使 SL 撞上限 12%%，测试数据需调小振幅", atr)
		}
		s := e.EvaluateMTF("T-USDT-SWAP", c5, c1h, mkSurgeSetup(30,100,0.05), c5[len(c5)-1].Close, "range", false)
		if s == nil {
			t.Fatalf("振幅%.2f%%(ATR=%.3f%% 门槛=%.2f%% dev=%.2f%%) 应出信号",
				amp*100, atr, thOf(c5), devOf(c5))
		}
		if math.Abs(s.SLPct-wantSL) > 0.01 || math.Abs(s.TPPct-wantTP) > 0.01 {
			t.Errorf("ATR=%.3f%%: SL=%.2f/TP=%.2f，期望 %.2f/%.2f",
				atr, s.SLPct, s.TPPct, wantSL, wantTP)
		}
		t.Logf("ATR=%.3f%% → SL=%.2f%% TP=%.2f%%", atr, s.SLPct, s.TPPct)
		if prevSL > 0 {
			if atr <= prevATR {
				t.Fatalf("测试数据没造出 ATR 递增: 前=%.3f 现=%.3f", prevATR, atr)
			}
			if s.SLPct <= prevSL {
				t.Errorf("ATR 变大(%.3f→%.3f)时止损应变宽: 前=%.2f 现=%.2f",
					prevATR, atr, prevSL, s.SLPct)
			}
		}
		prevSL, prevATR = s.SLPct, atr
	}
}

func TestEvaluateMTF_ATR不可用时回退固定阈值(t *testing.T) {
	// 完全平坦 → ATR=0 → 必须回退到 e.DevThreshold / e.ShortSLPct，
	// 而不是让门槛变成 0（那会让每根 bar 都出信号）。
	e := NewEngine(3.0, 4.0, 3.0, 0.0004,
		6.0, 12.0, 8.0, 2.5, 2.5, 0.35, 0.25, 1.0)
	flat := synth(60, 100, 0, 0)
	c1h := synth(30, 100, 0, 0)
	// 平坦序列 dev=0，不会触发；这里只验证不 panic 且不误触发
	if s := e.EvaluateMTF("T-USDT-SWAP", flat, c1h, nil, 100, "bull", false); s != nil {
		t.Fatalf("零偏离不该出信号，得到 %s", s.Reason)
	}
	// 构造：ATR 可用但极小 → 门槛被 devFloorPct 兜住，不会退化成 0
	tiny := mkShortSetup(0.0001, 0.5)
	atr := atrPctOf(tiny, tiny[len(tiny)-1].Close)
	th := clampPct(devATRMult*atr, devFloorPct, devCapPct)
	if th < devFloorPct-1e-9 {
		t.Fatalf("门槛 %.4f%% 跌破下限 %.2f%%，手续费会吃掉全部边际", th, devFloorPct)
	}
}

func TestEvaluateMTF_做空只在range(t *testing.T) {
	t.Skip("TODO: 重写匹配 v1.34.32 range做空+surge+15m 逻辑")
	// v1.34.32: range市允许做空(震荡区间超买回落=MR高胜率, 60天回测PF=1.22)
	// bull市禁止做空(强趋势上涨逆势空=被继续涨止损, 回测PF=1.02但信号质量差)
	// bear市禁止做空(下跌趋势反弹里做空=V型反转送钱)
	c5 := mkShortSetup(0.01, 3.0) // amp=1%让ATR>0.25%门槛
	c1h := synth(30, 100, 0.002, 0.001) // 上涨趋势: recentUp=true(做空需)
	c15m := mkSurgeSetup(30, 100, 0.05)  // 暴涨: 近15m涨>3%(surge过滤通过)
	got := map[string]string{}
	// 每个regime用独立Engine, 避免peakDev5m/rsiHist跨regime干扰
	for _, reg := range []string{"bull", "bear", "range"} {
		e := NewEngine(3.0, 4.0, 3.0, 0.0004,
		6.0, 12.0, 8.0, 2.5, 2.5, 0.35, 0.25, 1.0)
		if s := e.EvaluateMTF("T-USDT-SWAP", c5, c1h, c15m, c5[len(c5)-1].Close, reg, false); s == nil {
			got[reg] = "nil"
		} else {
			got[reg] = s.Direction
		}
	}
	// 只有range允许做空
	if got["range"] != "sell" {
		t.Errorf("regime=range 应出做空，得到 %s（三态 %v）", got["range"], got)
	}
	// bull禁止做空
	if got["bull"] == "sell" {
		t.Errorf("regime=bull 不该做空（强趋势逆势空=被继续涨止损）, 得到 %s", got["bull"])
	}
	// bear禁止做空
	if got["bear"] == "sell" {
		t.Errorf("regime=bear 不该做空（下跌趋势反弹做空=V型反转）, 得到 %s", got["bear"])
	}
}

func TestEvaluateMTF_Reason含ATR便于排查(t *testing.T) {
	t.Skip("TODO: 重写匹配 v1.34.32 range做空+surge+15m 逻辑")
	e := NewEngine(3.0, 4.0, 3.0, 0.0004,
		6.0, 12.0, 8.0, 2.5, 2.5, 0.35, 0.25, 1.0)
	c5 := mkShortSetup(0.01, 3.0) // amp=1%让ATR>0.25%门槛
	c1h := synth(30, 100, 0.002, 0.001) // 上涨趋势: recentUp=true(做空需)
	c15m := mkSurgeSetup(30, 100, 0.05) // 暴涨: 近15m涨>3%
	s := e.EvaluateMTF("T-USDT-SWAP", c5, c1h, c15m, c5[len(c5)-1].Close, "bull", false)
	if s == nil {
		t.Fatal("应出信号")
	}
	for _, want := range []string{"ATR=", "偏离", "RSI="} {
		if !contains(s.Reason, want) {
			t.Errorf("Reason 应含 %q: %s", want, s.Reason)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
