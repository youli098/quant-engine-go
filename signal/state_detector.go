package signal

import (
	"quant-engine/okx"
)

// === 探测器架构 Layer1: 状态识别层 ===
// 每币每bar计算一个市场状态向量, 供 Layer2(策略模板) 路由使用。
// 设计原则: 状态维度用"币自身滚动分位"而非绝对阈值, 避免低波动币被错杀。

// CoinState 市场状态向量
type CoinState struct {
	Symbol   string
	Regime   string  // "trend_up" / "trend_down" / "range"
	Vol      string  // "high" / "mid" / "low" (ATR% 币自身滚动分位)
	Momentum string  // "accel_up" / "decel_up" / "accel_down" / "decel_down" / "flat"
	OBI      string  // "net_buy" / "net_sell" / "neutral" (bar代理, 真实OBI需client)
	RSI      float64 // 5m RSI
	Dev5m    float64 // 偏离5m EMA%(负=下方)
	AtrPct   float64 // ATR占价%
	ADX      float64 // 1H ADX
}

// DetectState 计算单币当前状态向量。dropLast 与 EvaluateMTF 同口径。
func DetectState(symbol string, c5m, c1H, c15m []okx.Candle, currentPrice float64, dropLast bool) *CoinState {
	need5m, need1H := 30, 25
	if dropLast {
		need5m, need1H = 31, 26
	}
	if len(c5m) < need5m || len(c1H) < need1H {
		return nil
	}
	c5 := c5m
	c1 := c1H
	if dropLast {
		c5 = c5[:len(c5)-1]
		c1 = c1[:len(c1)-1]
	}
	closes5 := closesOf(c5)
	closes1 := closesOf(c1)
	n5 := len(closes5)
	n1 := len(closes1)
	if n5 < 2 || n1 < 2 {
		return nil
	}

	// RSI(5m)
	rsi := calcRSI(closes5, 14)

	// EMA20/50 on 1H -> regime 初判
	regime := "range"
	if n1 >= 50 {
		ema20 := emaSeries(closes1, 20)
		ema50 := emaSeries(closes1, 50)
		if ema20[n1-1] > ema50[n1-1] {
			regime = "trend_up"
		} else if ema20[n1-1] < ema50[n1-1] {
			regime = "trend_down"
		}
	}

	// ADX(1H): >25 才把 regime 视为有效趋势, 否则归 range
	var adx float64
	if n1 >= 50 {
		ads := adxSeries(candlesHighs(c1), candlesLows(c1), closes1, 14)
		if len(ads) > 0 {
			adx = ads[len(ads)-1]
		}
	}
	if adx < 25 {
		regime = "range"
	}

	// ATR% 当前 + 波动分位
	atrPct := atrPctOf(c5, currentPrice)
	vol := volState(c5, currentPrice)

	// 动量加速度(5m): 近5根斜率 vs 近15根斜率
	mom := "flat"
	if n5 >= 30 {
		a := calcAccel(closes5, 5) // s2-s1, 正=加速上涨
		switch {
		case a > 0.2:
			mom = "accel_up"
		case a < -0.2:
			mom = "accel_down"
		case a >= -0.2 && a <= 0.2:
			// 区分 decel_up / decel_down: 看近5根平均斜率方向
			s2 := slopeOf(closes5, n5-5, n5)
			if s2 > 0 {
				mom = "decel_up" // 仍在涨但加速度转平/回落
			} else if s2 < 0 {
				mom = "decel_down"
			}
		}
	}

	// OBI bar代理: 近20根 (close-open)/(high-low) 滚动均值
	obi := obiProxyState(c5)

	// dev5m: 偏离5m EMA
	dev5m := 0.0
	if n5 >= 20 {
		ema5 := emaSeries(closes5, 20)
		if ema5[n5-1] > 0 {
			dev5m = (currentPrice/ema5[n5-1] - 1) * 100
		}
	}

	return &CoinState{
		Symbol:   symbol,
		Regime:   regime,
		Vol:      vol,
		Momentum: mom,
		OBI:      obi,
		RSI:      rsi,
		Dev5m:    dev5m,
		AtrPct:   atrPct,
		ADX:      adx,
	}
}

// volState ATR% 币自身滚动分位 -> high(p>=0.8)/mid/low(p<=0.2)
func volState(c5m []okx.Candle, cur float64) string {
	const win = 30
	n := len(c5m)
	if n < win*3 {
		return "mid"
	}
	curAtr := atrPctOf(c5m[n-win:n], cur)
	var hist []float64
	for i := win; i+win <= n; i += win {
		hist = append(hist, atrPctOf(c5m[i:i+win], c5m[i+win-1].Close))
	}
	if len(hist) == 0 {
		return "mid"
	}
	cnt := 0
	for _, h := range hist {
		if h < curAtr {
			cnt++
		}
	}
	p := float64(cnt) / float64(len(hist))
	switch {
	case p >= 0.8:
		return "high"
	case p <= 0.2:
		return "low"
	default:
		return "mid"
	}
}

// obiProxyState bar代理 OBI: 近20根 (close-open)/(high-low) 均值
func obiProxyState(c5m []okx.Candle) string {
	const win = 20
	n := len(c5m)
	if n < win {
		return "neutral"
	}
	var sum float64
	cnt := 0
	for i := n - win; i < n; i++ {
		c := c5m[i]
		rng := c.High - c.Low
		if rng > 0 {
			sum += (c.Close - c.Open) / rng
			cnt++
		}
	}
	if cnt == 0 {
		return "neutral"
	}
	v := sum / float64(cnt)
	switch {
	case v > 0.3:
		return "net_buy"
	case v < -0.3:
		return "net_sell"
	default:
		return "neutral"
	}
}

// slopeOf 线性回归斜率(百分比), 用于动量减速细分
func slopeOf(closes []float64, a, b int) float64 {
	if b <= a || a < 0 {
		return 0
	}
	xs := closes[a:b]
	nn := len(xs)
	var sx, sy, sxx, sxy float64
	for i := 0; i < nn; i++ {
		sx += float64(i)
		sy += xs[i]
		sxx += float64(i) * float64(i)
		sxy += float64(i) * xs[i]
	}
	denom := sxx - sx*sx/float64(nn)
	if denom == 0 {
		return 0
	}
	return (sxy - sx*sy/float64(nn)) / denom / xs[0] * 100
}
