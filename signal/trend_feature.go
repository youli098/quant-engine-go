package signal

import (
	"math"

	"quant-engine/okx"
)

// [2026-09-11 趋势模型落地 v5] trend 模型输入 62 维 = ExtractMLFeatures(46维) + 16 附加
// 附加 16 维逐位对齐 Python: trend_model/trend_features.py extra_features()
//
//	[46] dev        5m EMA20偏离%      = (close/ema20-1)*100
//	[47] ap         5m ATR%(14)        —— Wilder平滑(非简单均值)
//	[48] f_btc      BTC 4H regime      = +1(ema20>ema50) / -1 / 0
//	[49] dev8       8根5m累计%          (40min)
//	[50] r8h        96根5m累计%         (8h)
//	[51] a4abs      币4H 因果ATR14/币4H收盘*100
//	[52] trend_age  币4H收盘 连续同侧 币自身ema20 的根数(带符号)
//	[53] slope24    币4H近24根线性回归斜率*100
//	[54] hh_count   币4H近10根创20根新高次数
//	[55] vol_tilt   币4H近12根 阳线量/阴线量-1 (分母下限=均量5%)
//	[56] vol_slope  币4H近12根量斜率(按均量归一)
//	[57] beta8      币4H vs BTC4H 近30根逐根收益的 beta
//	[58] corr8      同上相关系数
//	[59] pos_range  币现价在币自身30根4H高低区间的位置
//	[60] ema_gap    (BTC ema20-ema50)/BTC价*100
//	[61] rsi4h      币4H 差分口径 RSI(近16根)
//
// 因果性: 4H 一律取"开盘+4h <= 信号ts"的已收盘bar, 币与BTC各自独立索引
const TrendFeatureCount = 62

// BuildTrendFeatures 构建趋势模型输入特征
func BuildTrendFeatures(candles, c1H, c4H, btc4H []okx.Candle) ([TrendFeatureCount]float64, bool) {
	var out [TrendFeatureCount]float64
	n := len(candles)
	if n < 100 || len(c4H) < 30 {
		return out, false
	}
	// ---- [0..45] 46维基底 ----
	mf := ExtractMLFeatures(candles, 0, 0, c1H, c4H)
	if mf == nil {
		return out, false
	}
	copy(out[:46], mf[:])

	cl5 := make([]float64, n)
	for i := 0; i < n; i++ {
		cl5[i] = candles[i].Close
	}
	cur := n - 1

	// [46] dev
	if e := calcEMA(cl5, 20); e > 0 {
		out[46] = (cl5[cur]/e - 1) * 100
	}
	// [47] ap: Wilder ATR%
	out[47] = calcATRPctWilder(candles, 14)
	// [49] dev8
	if cur >= 8 && cl5[cur-8] > 0 {
		out[49] = (cl5[cur]/cl5[cur-8] - 1) * 100
	}
	// [50] r8h
	if cur >= 96 && cl5[cur-96] > 0 {
		out[50] = (cl5[cur]/cl5[cur-96] - 1) * 100
	}

	last4 := candles[cur].Ts - 14400000 // 已收盘 4H 界限

	// ---- 币 4H ----
	j4 := findLastClosed(c4H, last4)
	if j4 < 15 {
		return out, false
	}
	n4 := j4 + 1
	c4 := make([]float64, n4)
	v4 := make([]float64, n4)
	h4 := make([]float64, n4)
	l4 := make([]float64, n4)
	for i := 0; i < n4; i++ {
		c4[i] = c4H[i].Close
		v4[i] = c4H[i].Volume
		h4[i] = c4H[i].High
		l4[i] = c4H[i].Low
	}
	// [51] a4abs
	atr := atrCausal(h4, l4, c4, 14)
	if j4 < len(atr) && c4[j4] > 0 {
		out[51] = atr[j4] / c4[j4] * 100
	}
	// 币 4H ema20 (trend_age 用)
	ce20 := emaSeries(c4, 20)
	// [52] trend_age: 连续同侧根数(带符号)
	{
		lim := j4 + 1
		if lim > 10 {
			lim = 10
		}
		if lim > 0 {
			last := c4[j4] > ce20[j4]
			cnt := 0
			for k := 0; k < lim; k++ {
				idx := j4 - k
				if (c4[idx] > ce20[idx]) == last {
					cnt++
				} else {
					break
				}
			}
			if last {
				out[52] = float64(cnt)
			} else {
				out[52] = -float64(cnt)
			}
		}
	}
	// [53] slope24 (24根: j4-23 .. j4)
	if j4 >= 23 && c4[j4-23] > 0 {
		w := make([]float64, 24)
		for k := 0; k < 24; k++ {
			w[k] = c4[j4-23+k]/c4[j4-23] - 1
		}
		out[53] = linSlope(w) * 100
	}
	// [54] hh_count
	if j4 >= 30 {
		cnt := 0
		for k := j4 - 9; k <= j4; k++ {
			if k-20 < 0 {
				continue
			}
			mx := c4[k-20]
			for m := k - 19; m < k; m++ {
				if c4[m] > mx {
					mx = c4[m]
				}
			}
			if c4[k] >= mx {
				cnt++
			}
		}
		out[54] = float64(cnt)
	}
	// [55][56] 量能
	j0 := j4 - 11
	if j0 < 1 {
		j0 = 1
	}
	if j4-j0+1 >= 2 {
		m := j4 - j0 + 1
		vol := make([]float64, m)
		copy(vol, v4[j0:j4+1])
		var sum float64
		for _, v := range vol {
			sum += v
		}
		vm := sum / float64(m)
		if vm > 0 {
			var upSum, dnSum float64
			var upN, dnN int
			for k := j0; k <= j4; k++ {
				if c4[k] > c4[k-1] {
					upSum += v4[k]
					upN++
				} else {
					dnSum += v4[k]
					dnN++
				}
			}
			upM := 0.0
			if upN > 0 {
				upM = upSum / float64(upN)
			}
			dnM := 0.0
			if dnN > 0 {
				dnM = dnSum / float64(dnN)
			}
			floor := math.Max(math.Max(dnM, vm*0.05), 1e-12)
			if upN > 0 {
				vt := upM/floor - 1
				if vt > 9 {
					vt = 9
				}
				out[55] = vt
			}
			nv := make([]float64, m)
			for i := range vol {
				nv[i] = vol[i] / vm
			}
			out[56] = linSlope(nv)
		}
	}
	// [59] pos_range (币自身高低)
	if j4 >= 30 {
		lo, hi := math.MaxFloat64, -math.MaxFloat64
		for k := j4 - 30; k <= j4; k++ {
			if l4[k] < lo {
				lo = l4[k]
			}
			if h4[k] > hi {
				hi = h4[k]
			}
		}
		if hi > lo {
			out[59] = (c4[j4] - lo) / (hi - lo)
		}
	}
	// [61] rsi4h (差分口径, 近16根)
	if j4 >= 2 {
		s := j4 - 15
		if s < 0 {
			s = 0
		}
		out[61] = rsiDiff(c4[s : j4+1])
	}

	// ---- BTC 4H: [48] f_btc, [60] ema_gap, [57][58] beta8/corr8 ----
	jbl := findLastClosed(btc4H, last4)
	if jbl >= 30 {
		bcl := make([]float64, jbl+1)
		for i := 0; i <= jbl; i++ {
			bcl[i] = btc4H[i].Close
		}
		be20 := emaSeries(bcl, 20)
		be50 := emaSeries(bcl, 50)
		// [48]
		if be20[jbl] > be50[jbl] {
			out[48] = 1
		} else if be20[jbl] < be50[jbl] {
			out[48] = -1
		}
		// [60] ema_gap: 用 BTC 自身价格
		if bcl[jbl] > 0 {
			out[60] = (be20[jbl] - be50[jbl]) / bcl[jbl] * 100
		}
		// [57][58] beta8/corr8: 近30根逐根收益(尾部对齐)
		nn := 30
		if j4 < nn {
			nn = j4
		}
		if jbl < nn {
			nn = jbl
		}
		if nn >= 5 {
			br := make([]float64, nn)
			cr := make([]float64, nn)
			okAll := true
			for k := 0; k < nn; k++ {
				a0 := bcl[jbl-nn+k]
				a1 := bcl[jbl-nn+k+1]
				b0 := c4[j4-nn+k]
				b1 := c4[j4-nn+k+1]
				if a0 == 0 || b0 == 0 {
					okAll = false
					break
				}
				br[k] = a1/a0 - 1
				cr[k] = b1/b0 - 1
			}
			if okAll {
				out[57], out[58] = betaCorr(br, cr)
			}
		}
	}
	// NaN/Inf 清洗
	for i := range out {
		if math.IsNaN(out[i]) || math.IsInf(out[i], 0) {
			out[i] = 0
		}
	}
	return out, true
}

// findLastClosed 返回最后一个 ts <= limit 的索引
func findLastClosed(bars []okx.Candle, limit int64) int {
	lo, hi := 0, len(bars)-1
	res := -1
	for lo <= hi {
		mid := (lo + hi) / 2
		if bars[mid].Ts <= limit {
			res = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return res
}

// atrCausal 因果 ATR: out[i] = mean(TR[i-period+1..i]), 前段用可用窗口
func atrCausal(high, low, close []float64, period int) []float64 {
	n := len(close)
	out := make([]float64, n)
	if n < 2 {
		return out
	}
	tr := make([]float64, n)
	for i := 1; i < n; i++ {
		hl := high[i] - low[i]
		hc := math.Abs(high[i] - close[i-1])
		lc := math.Abs(low[i] - close[i-1])
		tr[i] = math.Max(hl, math.Max(hc, lc))
	}
	for i := 1; i < n; i++ {
		lo := i - period + 1
		if lo < 1 {
			lo = 1
		}
		s := 0.0
		for k := lo; k <= i; k++ {
			s += tr[k]
		}
		out[i] = s / float64(i-lo+1)
	}
	return out
}

// calcATRPctWilder Wilder 平滑 ATR% (对齐 Python ml_train_v6.calc_atr_pct)
func calcATRPctWilder(bars []okx.Candle, period int) float64 {
	n := len(bars)
	if n < period+1 {
		return 0
	}
	tr := make([]float64, n)
	for i := 1; i < n; i++ {
		hl := bars[i].High - bars[i].Low
		hc := math.Abs(bars[i].High - bars[i-1].Close)
		lc := math.Abs(bars[i].Low - bars[i-1].Close)
		tr[i] = math.Max(hl, math.Max(hc, lc))
	}
	a := make([]float64, n)
	s := 0.0
	for i := 1; i <= period; i++ {
		s += tr[i]
	}
	a[period] = s / float64(period)
	for i := period + 1; i < n; i++ {
		a[i] = (a[i-1]*float64(period-1) + tr[i]) / float64(period)
	}
	if bars[n-1].Close > 0 {
		return a[n-1] / bars[n-1].Close * 100
	}
	return 0
}

// rsiDiff 差分口径 RSI (对齐 Python: 涨均值/(涨均值+跌均值)*100)
func rsiDiff(x []float64) float64 {
	if len(x) < 3 {
		return 50
	}
	var up, dn float64
	var upN, dnN int
	for i := 1; i < len(x); i++ {
		d := x[i] - x[i-1]
		if d > 0 {
			up += d
			upN++
		} else if d < 0 {
			dn += -d
			dnN++
		}
	}
	var um, dm float64
	if upN > 0 {
		um = up / float64(upN)
	}
	if dnN > 0 {
		dm = dn / float64(dnN)
	} else {
		dm = 1e-12
	}
	return 100 * um / math.Max(um+dm, 1e-12)
}

// linSlope 序列的线性回归斜率 (x=0..n-1)
func linSlope(y []float64) float64 {
	n := len(y)
	if n < 2 {
		return 0
	}
	var sx, sy, sxy, sxx float64
	for i, v := range y {
		fi := float64(i)
		sx += fi
		sy += v
		sxy += fi * v
		sxx += fi * fi
	}
	fn := float64(n)
	den := fn*sxx - sx*sx
	if den == 0 {
		return 0
	}
	return (fn*sxy - sx*sy) / den
}

// betaCorr 收益序列的 beta 和相关系数
func betaCorr(bench, asset []float64) (float64, float64) {
	n := len(bench)
	if n < 2 || n != len(asset) {
		return 0, 0
	}
	var mb, ma float64
	for i := 0; i < n; i++ {
		mb += bench[i]
		ma += asset[i]
	}
	mb /= float64(n)
	ma /= float64(n)
	var cov, vb, va float64
	for i := 0; i < n; i++ {
		db := bench[i] - mb
		da := asset[i] - ma
		cov += db * da
		vb += db * db
		va += da * da
	}
	if vb == 0 {
		return 0, 0
	}
	// [v5 parity] Python 端 beta8 = np.cov(br,cr)[0,1] / br.var()
	// np.cov 默认 ddof=1(除 n-1) 而 np.var 默认 ddof=0(除 n) -> 比值带 n/(n-1) 因子
	// 这里按训练端口径复刻, 否则 Go 与模型看到的 beta 会差 n/(n-1)
	beta := cov / vb * float64(n) / float64(n-1)
	corr := 0.0
	if va > 0 {
		corr = cov / math.Sqrt(vb*va) // ddof 因子在分子分母抵消, 与 np.corrcoef 等价
	}
	return beta, corr
}
