package signal

import (
	"math"
	"quant-engine/okx"
)

// MLFeatureVector 46维ML特征向量 (对齐训练端 ml_train_v6.py:feat41 = feat35 + 1H/4H 多周期6维 + 动量5维)
// [2026-09-03 升级] 原 [35]float64 仅含5m基底特征(0..34)。扩展至41维(多周期6维 f[35..40])。
// [2026-09-04 升级] 扩展至46维: 追加动量5维 f[41..45] (治EMA滞后逆势开空, 严格对齐 mp_features MOM_DIMS=5):
//
//	f[35] h1_dev_ema20  = (ema20(1H)-close(1H))/close*100
//	f[36] h1_rsi14      = RSI(14) on 1H
//	f[37] h1_atr_pct    = ATR%(14) on 1H
//	f[38] h1_trend      = (ema20(1H)-ema50(1H))/ema50*100
//	f[39] h4_dev_ema20  = (ema20(4H)-close(4H))/close*100
//	f[40] h4_rsi14      = RSI(14) on 4H
//	f[41] h1_mom3        = (close(1H)[j]/close(1H)[j-3]-1)*100   近3根1H累计涨跌%(j=对齐索引,无泄漏)
//	f[42] h1_ema20_slope = (ema20(1H)[j]/ema20(1H)[j-2]-1)*100  趋势一阶导(比h1_trend更快)
//	f[43] h1_rsi_delta   = rsi14(1H)[j]-rsi14(1H)[j-3]           区分超买钝化vs超买回落
//	f[44] h4_mom1        = (close(4H)[j]/close(4H)[j-1]-1)*100   最近1根4H涨跌%
//	f[45] h4_ema20_slope = (ema20(4H)[j]/ema20(4H)[j-1]-1)*100  4H趋势一阶导
//
// 多周期对齐严格无未来函数: 对每根5m ts 取 <=ts 的最新1H/4H bar(前向填充), 指标只用该bar及之前数据。
// 类型即真相, 编译期保证 Go 提取维度 == 模型 feature_count(训练端 FEAT_DIM)。
// 46维模型未上线前, 调用处按模型 featLen 截断尾部(41维), 动量维 f[41..45] 被忽略, 生产照常运行。
type MLFeatureVector [46]float64

// ExtractMLFeatures 从K线提取41维ML特征 (对齐训练端 feat41() = feat35 + 1H/4H 多周期6维, 不含funding/OBI)
// fundingRate/obi 参数保留仅为兼容签名, 内部已不再写入特征向量(训练端无此因子)。
// c1H/c4H 为对齐到同一交易对的1小时/4小时K线(用于多周期上下文维度 f[35..40]), 缺失时对应维度置0。
func ExtractMLFeatures(candles []okx.Candle, fundingRate float64, obi float64, c1H []okx.Candle, c4H []okx.Candle) *MLFeatureVector {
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
		if !(c[i] > 0) || math.IsInf(c[i], 0) {
			return nil // NaN/Inf/非正收盘价 → 拒绝
		}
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
		if c[14] > 0 {
			atrPct[14] = atr / c[14] * 100
		}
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
			f[34] = (float64(candles[i].Volume)/vol40 - 1) * 100
		}
	}

	// === [2026-09-03 升级] 多周期维度 f[35..40] (对齐训练端 feat41 / mp_features) ===
	// 严格无未来函数: 对最后一根5m bar 的 ts, 取 <=ts 的最新1H/4H bar(前向填充),
	// 指标(ema/rsi/atr)在完整多周期序列上计算后按该索引取值, 只用 <=ts 的数据。
	lastTs := candles[i].Ts
	if len(c1H) > 1 {
		c1 := candleCloses(c1H)
		h1 := candleHighs(c1H)
		l1 := candleLows(c1H)
		t1 := candleTs(c1H)
		e20_1 := emaSeries(c1, 20)
		e50_1 := emaSeries(c1, 50)
		r14_1 := rsiSeries(c1, 14)
		a14_1 := atrPctSeries(h1, l1, c1, 14)
		j := lastIndexLE(t1, lastTs-3600000) // [2026-09-05 泄漏修复] 只用已收盘1H bar(开盘t+1h<=信号ts), 对齐训练端修复
		if j >= 0 {
			if c1[j] > 0 {
				f[35] = (e20_1[j] - c1[j]) / c1[j] * 100 // h1_dev_ema20
			}
			f[36] = r14_1[j] // h1_rsi14
			f[37] = a14_1[j] // h1_atr_pct
			if e50_1[j] > 0 {
				f[38] = (e20_1[j] - e50_1[j]) / e50_1[j] * 100 // h1_trend
			}
			// [2026-09-04 动量维] 严格对齐训练端 mp_features (MOM_DIMS>=1..3)
			// 仅用对齐索引 j 及其历史值, 无未来泄漏; j 不足时静默置0 (同 Python np.zeros 初值)。
			// 分母保护 + 非有限值置0, 对齐 Python nan_to_num。
			if j >= 3 && c1[j-3] > 0 {
				f[41] = (c1[j]/c1[j-3] - 1) * 100 // h1_mom3 近3根1H累计涨跌%
			}
			if j >= 2 && e20_1[j-2] != 0 {
				f[42] = (e20_1[j]/e20_1[j-2] - 1) * 100 // h1_ema20_slope 趋势一阶导
			}
			if j >= 3 {
				f[43] = r14_1[j] - r14_1[j-3] // h1_rsi_delta
			}
		}
	}
	if len(c4H) > 1 {
		c4 := candleCloses(c4H)
		t4 := candleTs(c4H)
		e20_4 := emaSeries(c4, 20)
		r14_4 := rsiSeries(c4, 14)
		j := lastIndexLE(t4, lastTs-14400000) // [2026-09-05 泄漏修复] 只用已收盘4H bar(开盘t+4h<=信号ts), 对齐训练端修复
		if j >= 0 {
			if c4[j] > 0 {
				f[39] = (e20_4[j] - c4[j]) / c4[j] * 100 // h4_dev_ema20
			}
		f[40] = r14_4[j] // h4_rsi14
		// [2026-09-04 动量维] 对齐训练端 mp_features (MOM_DIMS>=4..5)
		// 仅用对齐索引 j 及其历史值, 无未来泄漏; j 不足时静默置0。分母保护 + 非有限值置0。
		if j >= 1 && c4[j-1] > 0 {
			f[44] = (c4[j]/c4[j-1] - 1) * 100 // h4_mom1 最近1根4H涨跌%
		}
		if j >= 1 && e20_4[j-1] != 0 {
			f[45] = (e20_4[j]/e20_4[j-1] - 1) * 100 // h4_ema20_slope
		}
	}
}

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

// === [2026-09-03 升级] 多周期维度辅助函数 (供 f[35..40] 计算, 严格对齐训练端 ema/rsi/calc_atr_pct) ===

// atrPctSeries 返回完整 ATR% 序列 (对齐 ml_feature.go 内联的5m ATR% 逻辑: Wilder平滑, period=14)
// 与训练端 calc_atr_pct(h,l,c,14) 完全一致: tr=max(h-l,|h-c_prev|,|l-c_prev|);
// 种子=前period根tr均值, 之后 (atr*(period-1)+tr[i])/period。
func atrPctSeries(h, l, c []float64, period int) []float64 {
	n := len(c)
	out := make([]float64, n)
	if n > period { // period=14 -> 需要 >=15 根 (index 0..period) 才有完整种子
		tr := make([]float64, n)
		for i := 1; i < n; i++ {
			tr[i] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
		}
		atr := 0.0
		for i := 1; i <= period; i++ {
			atr += tr[i]
		}
		atr /= float64(period)
		if c[period] > 0 {
			out[period] = atr / c[period] * 100
		}
		for i := period + 1; i < n; i++ {
			atr = (atr*float64(period-1) + tr[i]) / float64(period)
			if c[i] > 0 {
				out[i] = atr / c[i] * 100
			}
		}
	}
	return out
}

// candleCloses/Highs/Lows/Ts 将 []okx.Candle 拆为各字段切片
func candleCloses(cs []okx.Candle) []float64 {
	out := make([]float64, len(cs))
	for i, c := range cs {
		out[i] = c.Close
	}
	return out
}
func candleHighs(cs []okx.Candle) []float64 {
	out := make([]float64, len(cs))
	for i, c := range cs {
		out[i] = c.High
	}
	return out
}
func candleLows(cs []okx.Candle) []float64 {
	out := make([]float64, len(cs))
	for i, c := range cs {
		out[i] = c.Low
	}
	return out
}
func candleTs(cs []okx.Candle) []int64 {
	out := make([]int64, len(cs))
	for i, c := range cs {
		out[i] = c.Ts
	}
	return out
}

// lastIndexLE 返回 ts 中 <= target 的最大索引 (前向填充: 对齐 Python searchsorted(side='right')-1)
// ts 必须升序。无满足条件的元素返回 -1。
func lastIndexLE(ts []int64, target int64) int {
	lo, hi, ans := 0, len(ts)-1, -1
	for lo <= hi {
		mid := (lo + hi) / 2
		if ts[mid] <= target {
			ans = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return ans
}
