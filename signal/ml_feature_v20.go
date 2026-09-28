package signal

import (
	"math"
	"time"
)

// MLFeatureVector20 20维ML特征向量 (对齐训练端 feat_v20.py)
type MLFeatureVector20 [20]float64

// ExtractMLFeatures20 从K线提取20维ML特征 (对齐Python feat_v20.py)
func ExtractMLFeatures20(opens, highs, lows, closes, volumes []float64, btcCloses []float64, timestamps []int64) *MLFeatureVector20 {
	n := len(closes)
	if n < 100 {
		return nil
	}

	f := &MLFeatureVector20{}

	// === 第1组：趋势 (4维) ===
	f[0] = calcADX14(highs, lows, closes, 14)

	ema20 := emaSeries(closes, 20)
	ema50 := emaSeries(closes, 50)
	if ema50[n-1] > 1e-10 {
		f[1] = (ema20[n-1] - ema50[n-1]) / ema50[n-1] * 100
	}

	ema80 := emaSeries(closes, 80)
	if ema80[n-1] > 1e-10 {
		f[2] = (closes[n-1] - ema80[n-1]) / ema80[n-1] * 100
	}

	atrPct := atrPercent(highs, lows, closes, 14)
	f[3] = atrPct[n-1]

	// === 第2组：动量 (5维) ===
	rsi := rsiSeries(closes, 14)
	f[4] = rsi[n-1]

	ema12 := emaSeries(closes, 12)
	ema26 := emaSeries(closes, 26)
	macdLine := make([]float64, n)
	for i := 0; i < n; i++ {
		macdLine[i] = ema12[i] - ema26[i]
	}
	signalLine := emaSeries(macdLine, 9)
	f[5] = macdLine[n-1] - signalLine[n-1]

	if n > 1 {
		f[6] = (closes[n-1]/closes[n-2] - 1) * 100
	}
	if n > 3 {
		f[7] = (closes[n-1]/closes[n-4] - 1) * 100
	}
	if n > 5 {
		f[8] = (closes[n-1]/closes[n-6] - 1) * 100
	}

	// === 第3组：市场上下文 (3维) ===
	if btcCloses != nil && len(btcCloses) > 288 {
		btcLen := len(btcCloses)
		f[9] = (btcCloses[btcLen-1] / btcCloses[btcLen-288] - 1) * 100

		if btcLen > 1 && n > 1 {
			symRet := (closes[n-1] / closes[n-2] - 1) * 100
			btcRet := (btcCloses[btcLen-1] / btcCloses[btcLen-2] - 1) * 100
			f[10] = symRet - btcRet
		}
	}

	// === 第5组：时间 (3维) ===
	t := time.Unix(timestamps[n-1]/1000, 0).UTC()
	hour := t.Hour()

	f[14] = math.Sin(2 * math.Pi * float64(hour) / 24)
	f[15] = math.Cos(2 * math.Pi * float64(hour) / 24)

	if hour < 8 {
		f[16] = 0
	} else if hour < 16 {
		f[16] = 1
	} else {
		f[16] = 2
	}

	// === 第6组：价格位置 (3维) ===
	high20 := math.Inf(-1)
	for i := maxInt(0, n-20); i < n; i++ {
		if highs[i] > high20 {
			high20 = highs[i]
		}
	}
	if high20 > 0 {
		f[17] = (closes[n-1]/high20 - 1) * 100
	}

	low20 := math.Inf(1)
	for i := maxInt(0, n-20); i < n; i++ {
		if lows[i] < low20 {
			low20 = lows[i]
		}
	}
	if low20 > 0 {
		f[18] = (closes[n-1]/low20 - 1) * 100
	}

	volMean := emaSeries(volumes, 20)
	if volMean[n-1] > 0 {
		f[19] = (volumes[n-1]/volMean[n-1] - 1) * 100
	}

	return f
}

func calcADX14(h, l, c []float64, period int) float64 {
	n := len(c)
	if n < period*2+2 {
		return 0
	}

	tr := make([]float64, n)
	plusDM := make([]float64, n)
	minusDM := make([]float64, n)

	for i := 1; i < n; i++ {
		tr[i] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
		up := h[i] - h[i-1]
		down := l[i-1] - l[i]
		if up > down && up > 0 {
			plusDM[i] = up
		}
		if down > up && down > 0 {
			minusDM[i] = down
		}
	}

	plusDI := emaSeries(plusDM, period)
	minusDI := emaSeries(minusDM, period)

	diSum := plusDI[n-1] + minusDI[n-1]
	if diSum < 1e-10 {
		return 0
	}

	dxArr := make([]float64, n)
	for i := period; i < n; i++ {
		sum := plusDI[i] + minusDI[i]
		if sum > 1e-10 {
			dxArr[i] = math.Abs(plusDI[i]-minusDI[i]) / sum * 100
		}
	}
	adx := emaSeries(dxArr, period)
	return adx[n-1]
}

func atrPercent(h, l, c []float64, period int) []float64 {
	n := len(c)
	atrPct := make([]float64, n)
	if n < period+1 {
		return atrPct
	}

	tr := make([]float64, n)
	for i := 1; i < n; i++ {
		tr[i] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
	}
	atr := 0.0
	for i := 1; i <= period; i++ {
		atr += tr[i]
	}
	atr /= float64(period)
	atrPct[period] = atr / c[period] * 100

	for i := period + 1; i < n; i++ {
		atr = (atr*float64(period-1) + tr[i]) / float64(period)
		if c[i] > 0 {
			atrPct[i] = atr / c[i] * 100
		}
	}
	return atrPct
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}