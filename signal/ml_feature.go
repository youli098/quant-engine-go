package signal

import (
	"math"
	"quant-engine/okx"
)

// MLFeatureVector 35维ML特征向量 (对齐训练端 ml_train_v6.py:feat35, 不含funding/OBI)
// [2026-08-29 修复] 旧类型 [38]float64 包含 f[35]/f[36]/f[37] 三维度(funding/obi/占位),
// 训练端 feat35() 实际只输出 35 维(0..34) 且不含 funding/OBI 因子。
// 推理时 multi_strategy.go 硬截断 featSlice[:35] 凑巧对齐模型 feature_count=35,
// 但这是"38提取→砍3→凑35"的巧合链, 维度语义混乱且未来升级真38维模型会静默丢特征。
// 改为 [35]float64 后类型即真相, 编译期保证 Go 提取维度 == 模型训练维度。
type MLFeatureVector [35]float64

// ExtractMLFeatures 从K线提取35维ML特征 (对齐训练端 feat35(), 不含funding/OBI)
// fundingRate/obi 参数保留仅为兼容签名, 内部已不再写入特征向量(训练端无此因子)。
func ExtractMLFeatures(candles []okx.Candle, fundingRate float64, obi float64) *MLFeatureVector {
	n := len(candles)
	if n < 80 {
		return nil
	}

	c := make([]float64, n)
	o := make([]float64, n)
	h := make([]float64, n)
	l := make([]float64, n)
	for i, x := range candles {
		c[i] = x.Close
		o[i] = x.Open
		h[i] = x.High
		l[i] = x.Low
	}

	// EMA
	ema20 := emaSeries(c, 20)
	ema50 := emaSeries(c, 50)
	ema80 := emaSeries(c, 80)

	// RSI
	rsi := rsiSeries(c, 14)

	// ATR
	atrPct := make([]float64, n)
	if n > 15 {
		tr := make([]float64, n)
		for i := 1; i < n; i++ {
			tr[i] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
		}
		atr := 0.0
		for i := 1; i <= 14; i++ {
			atr += tr[i]
		}
		atr /= 14.0
		atrPct[14] = atr / c[14] * 100
		for i := 15; i < n; i++ {
			// Wilder's smoothing (对齐Python训练端: atr = (atr*13 + tr[i]) / 14)
			atr = (atr*13 + tr[i]) / 14
			if c[i] > 0 {
				atrPct[i] = atr / c[i] * 100
			}
		}
	}

	// MACD
	ema12 := emaSeries(c, 12)
	ema26 := emaSeries(c, 26)
	macdDif := make([]float64, n)
	for i := 0; i < n; i++ {
		macdDif[i] = ema12[i] - ema26[i]
	}
	macdDea := emaSeries(macdDif, 9)

	// Bollinger Bands (20, 2.0)
	bbWidth := make([]float64, n)
	bbPos := make([]float64, n)
	for i := 0; i < n; i++ {
		start := 0
		if i >= 19 {
			start = i - 19
		}
		sum := 0.0
		for j := start; j <= i; j++ {
			sum += c[j]
		}
		cnt := i - start + 1
		basis := sum / float64(cnt)
		varSum := 0.0
		for j := start; j <= i; j++ {
			d := c[j] - basis
			varSum += d * d
		}
		std := math.Sqrt(varSum / float64(cnt))
		upper := basis + 2.0*std
		lower := basis - 2.0*std
		if basis > 0 {
			bbWidth[i] = (upper - lower) / basis * 100
		}
		if upper-lower > 0 {
			bbPos[i] = (c[i]-lower)/(upper-lower)*100 - 50
		}
	}

	// Last bar index
	i := n - 1
	var f MLFeatureVector

	// 0: dev_ema20
	if ema20[i] > 0 {
		f[0] = (c[i] - ema20[i]) / ema20[i] * 100
	}
	// 1: dev_ema50
	if ema50[i] > 0 {
		f[1] = (c[i] - ema50[i]) / ema50[i] * 100
	}
	// 2: dev_ema80
	if ema80[i] > 0 {
		f[2] = (c[i] - ema80[i]) / ema80[i] * 100
	}
	// 3: ema20_50_cross
	if ema50[i] > 0 {
		f[3] = (ema20[i] - ema50[i]) / ema50[i] * 100
	}
	// 4: ema50_80_cross
	if ema80[i] > 0 {
		f[4] = (ema50[i] - ema80[i]) / ema80[i] * 100
	}
	// 5: RSI
	f[5] = rsi[i]
	// 6: ATR%
	f[6] = atrPct[i]
	// 7-9: MACD [2026-09-03 v7修复] 绝对价格差→百分比: 0.004美元与100美元的币MACD差4个数量级,
	// 树分裂阈值全局共享, 旧版实为"价格水平代理"(占10.2%分裂). 除以价格后跨币可比, 对齐feat_align.py
	if c[i] > 0 {
		f[7] = macdDif[i] / c[i] * 100
		f[8] = macdDea[i] / c[i] * 100
		f[9] = 2 * (macdDif[i] - macdDea[i]) / c[i] * 100
	}
	// 10-11: BB
	f[10] = bbWidth[i]
	f[11] = bbPos[i]
	// 12-17: historical returns
	periods := []int{1, 3, 6, 12, 24, 48}
	for pi, p := range periods {
		if i >= p && c[i-p] > 0 {
			f[12+pi] = (c[i] - c[i-p]) / c[i-p] * 100
		}
	}
	// 18: bar range
	if c[i] > 0 {
		f[18] = (h[i] - l[i]) / c[i] * 100
	}
	// 19: body ratio
	if h[i] > l[i] {
		f[19] = (c[i] - o[i]) / (h[i] - l[i]) * 100
	}
	// 20-22: momentum
	momPeriods := []int{5, 10, 20}
	for pi, p := range momPeriods {
		if i >= p && c[i-p] > 0 {
			f[20+pi] = (c[i] - c[i-p]) / c[i-p] * 100
		}
	}
	// 23-25: historical volatility
	volPeriods := []int{10, 20, 40}
	for pi, vp := range volPeriods {
		if i >= vp {
			start := i - vp
			rets := make([]float64, vp-1)
			for k := 0; k < vp-1; k++ {
				if c[start+k] > 0 {
					rets[k] = (c[start+k+1] - c[start+k]) / c[start+k]
				}
			}
			f[23+pi] = stdDev(rets) * 100
		}
	}
	// 26-27: time encoding
	hour := math.Mod(float64(candles[i].Ts)/1000/3600, 24)
	f[26] = math.Sin(2 * math.Pi * hour / 24)
	f[27] = math.Cos(2 * math.Pi * hour / 24)
	// 28: volume change (需从candles取Volume)
	if n >= 20 {
		volSum := 0.0
		for k := n - 20; k < n; k++ {
			volSum += float64(candles[k].Volume)
		}
		volMean := volSum / 20.0
		curVol := float64(candles[i].Volume)
		if volMean > 0 {
			f[28] = (curVol/volMean - 1) * 100
		}
	}
	// 29: price acceleration (二阶差分) [2026-09-03 v7修复] 绝对价差→百分比, 对齐feat_align.py
	if n >= 3 && i >= 2 && c[i] > 0 {
		f[29] = ((c[i] - c[i-1]) - (c[i-1] - c[i-2])) / c[i] * 100
	}
	// 30: RSI变化
	if i >= 5 {
		f[30] = rsi[i] - rsi[i-5]
	}
	// 31: 短/长期波动率比 - 修复：当前ATR / 24h均值ATR
	if n >= 288 {
		atrSum := 0.0
		for k := n - 288; k < n; k++ {
			if k >= 0 {
				atrSum += atrPct[k]
			}
		}
		atrMean := atrSum / 288.0
		if atrMean > 0.01 {
			f[31] = atrPct[i] / atrMean
		} else {
			f[31] = 1.0
		}
	} else {
		f[31] = 1.0
	}
	// 32: 上影线比
	upper := 0.0
	if h[i] > math.Max(c[i], o[i]) {
		upper = h[i] - math.Max(c[i], o[i])
	}
	if h[i] > l[i] {
		f[32] = upper / (h[i] - l[i]) * 100
	}
	// 33: 下影线比
	lower := 0.0
	if math.Min(c[i], o[i]) > l[i] {
		lower = math.Min(c[i], o[i]) - l[i]
	}
	if h[i] > l[i] {
		f[33] = lower / (h[i] - l[i]) * 100
	}
	// 34: 成交量均值(标准化)
	if n >= 40 {
		vol40 := 0.0
		for k := n - 40; k < n; k++ {
			vol40 += float64(candles[k].Volume)
		}
		vol40 /= 40.0
		if vol40 > 0 {
			f[34] = (float64(candles[i].Volume) / vol40 - 1) * 100
		}
	}
	// [2026-08-29 修复] 删除原 f[35]/f[36]/f[37] 三维度(funding_rate/funding_change/obi)。
	// 训练端 feat35() 不含 funding/OBI 因子(推理时传0等于噪声), 且模型 feature_count=35。
	// Go 提取维度现与训练端严格一致: 35 维, 索引 0..34。

	return &f
}

// rsiSeries 返回完整RSI序列
func rsiSeries(closes []float64, period int) []float64 {
	n := len(closes)
	out := make([]float64, n)
	for i := range out {
		out[i] = 50.0
	}
	if n < period+1 {
		return out
	}
	gains := make([]float64, n-1)
	losses := make([]float64, n-1)
	for i := 1; i < n; i++ {
		d := closes[i] - closes[i-1]
		if d > 0 {
			gains[i-1] = d
		} else {
			losses[i-1] = -d
		}
	}
	avgGain, avgLoss := 0.0, 0.0
	for i := 0; i < period; i++ {
		avgGain += gains[i]
		avgLoss += losses[i]
	}
	avgGain /= float64(period)
	avgLoss /= float64(period)
	for i := period; i < n; i++ {
		if i > period {
			avgGain = (avgGain*float64(period-1) + gains[i-1]) / float64(period)
			avgLoss = (avgLoss*float64(period-1) + losses[i-1]) / float64(period)
		}
		if avgLoss > 0 {
			out[i] = 100.0 - 100.0/(1.0+avgGain/avgLoss)
		} else {
			out[i] = 100.0
		}
	}
	return out
}

// stdDev 计算标准差
func stdDev(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	mean := sum / float64(len(vals))
	varSum := 0.0
	for _, v := range vals {
		d := v - mean
		varSum += d * d
	}
	return math.Sqrt(varSum / float64(len(vals)))
}

// ToSlice 返回float64切片
func (f *MLFeatureVector) ToSlice() []float64 {
	return f[:]
}
