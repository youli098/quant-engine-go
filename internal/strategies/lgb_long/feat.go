package lgb_long

// lgb_long_feat.go — LGB 多头 34 维特征（与 f36 feats27+mom3 逐位对齐）
// 列序 (parity 基准 _train_lgb_pool_f36.py):
//  0-6  ret1,3,6,12,288,576,1152
//  7-9  e20d, e50d, slope(e20/3)
// 10-13 z24, z96, rsi14, stoch14
// 14-16 a14, a14/a56, bbw
// 17-18 vol/vma40-1 (*100), s6/s96v-1 (*100)
// 19-21 up, dn, body
// 22-27 H1: r1, r3, d20, rsi14@1h, atr14@1h, ema20/50 gap  (用 ts-1h 已收 bar)
// 28-30 H4: r1, d20, rsi14@4h                 (用 ts-4h 已收 bar)
// 31-33 mom4, mom24, mom72 (池化去 beta, 与 LR 相同 poolMom)

import (
	"math"

	"quant-engine/internal/contract"
)

// ExtractLGBLongFeatures 提取 34 维。任一必备历史不足 → ok=false（丢弃该 bar）.
func ExtractLGBLongFeatures(c5m, c1H, c4H []contract.OHLC, nowMs int64, poolMom [3]float64) (feats [34]float64, ok bool) {
	n := len(c5m)
	if n < 1200 { // 需 ret1152 + 预热
		return feats, false
	}
	c := make([]float64, n)
	h := make([]float64, n)
	l := make([]float64, n)
	v := make([]float64, n)
	o := make([]float64, n)
	// [2026-09-25 2-3] 五个字段全部校验，原来只校验了收盘价。
	//   OKX 的 K 线在合成/断线重连时偶发给出 NaN 或 Inf（JSON 里是 null 时被
	//   解析成 0，但某些路径会透传原始浮点）。只要 h/l/o/v 里有一个是 NaN：
	//     h 坏 → rng=NaN → feats[19..21](up/dn/body) 全 NaN
	//     l 坏 → 同上 + rollMaxMin 传出去 → stoch14 NaN
	//     o 坏 → body NaN
	//     v 坏 → vma40/s6/s96 NaN → feats[17..18] NaN
	//   34 维里带一个 NaN，LightGBM 会走 default_left 分支（不是报错），
	//   算出来的 p_long 看着正常、实际是错的 —— 这类信号最难排查。
	//   成交量允许为 0（真没成交），但不允许是 NaN/Inf/负数。
	for i, x := range c5m {
		c[i] = x.Close
		h[i] = x.High
		l[i] = x.Low
		o[i] = x.Open
		v[i] = x.Volume
		if !(c[i] > 0) || math.IsInf(c[i], 0) { // 收盘价: NaN/Inf/非正 拒绝
			return feats, false
		}
		if math.IsNaN(h[i]) || math.IsInf(h[i], 0) ||
			math.IsNaN(l[i]) || math.IsInf(l[i], 0) ||
			math.IsNaN(o[i]) || math.IsInf(o[i], 0) ||
			math.IsNaN(v[i]) || math.IsInf(v[i], 0) || v[i] < 0 {
			return feats, false
		}
	}
	i := n - 1
	// nowMs 仅用于 H1/H4 对齐 lastClosedIdx；5m 特征一律用 eval 最后一根

	// helper: past close at lag (含当前根的 ret = c[i]/c[i-k]-1)
	retAt := func(k int) float64 {
		if i-k < 0 {
			return 0
		}
		if c[i-k] <= 0 {
			return 0
		}
		return (c[i]/c[i-k] - 1) * 100
	}
	feats[0] = retAt(1)
	feats[1] = retAt(3)
	feats[2] = retAt(6)
	feats[3] = retAt(12)
	feats[4] = retAt(288)
	feats[5] = retAt(576)
	feats[6] = retAt(1152)

	e20 := emaAt(c, 20, i)
	e50 := emaAt(c, 50, i)
	if e20 <= 0 || e50 <= 0 {
		return feats, false
	}
	feats[7] = (c[i] - e20) / e20 * 100
	feats[8] = (c[i] - e50) / e50 * 100
	if i >= 3 {
		e20p := emaAt(c, 20, i-3)
		if e20p != 0 {
			feats[9] = (e20/e20p - 1) * 100
		}
	}

	ma24 := rollMeanAt(c, 24, i)
	sd24 := rollStdAt(c, 24, i)
	z24 := 0.0
	if i >= 23 && sd24 > 0 {
		z24 = (c[i] - ma24) / math.Max(sd24, 1e-12)
	}
	ma96 := rollMeanAt(c, 96, i)
	sd96 := rollStdAt(c, 96, i)
	z96 := 0.0
	if i >= 95 && sd96 > 0 {
		z96 = (c[i] - ma96) / math.Max(sd96, 1e-12)
	}
	feats[10] = z24
	feats[11] = z96
	feats[12] = rsiWilder(c, 14)
	// stoch14
	hh, ll := rollMaxMin(h, l, 14, i)
	st := 50.0
	if hh > ll && i >= 13 {
		st = (c[i] - ll) / (hh - ll) * 100
	}
	feats[13] = st

	a14 := atrPctAt(h, l, c, 14, i)
	a56 := atrPctAt(h, l, c, 56, i)
	feats[14] = a14
	if i >= 55 {
		if a56 > 0 {
			feats[15] = a14 / a56
		} else {
			feats[15] = 1.0
		}
	} else {
		feats[15] = 1.0
	}
	if i >= 23 && c[i] > 0 {
		feats[16] = 4 * sd24 / c[i] * 100
	}

	rng := h[i] - l[i]
	if rng < 1e-12 {
		rng = 1e-12
	}
	up := (h[i] - math.Max(c[i], o[i])) / rng * 100
	if up < 0 {
		up = 0
	} else if up > 100 {
		up = 100
	}
	dn := (math.Min(c[i], o[i]) - l[i]) / rng * 100
	if dn < 0 {
		dn = 0
	} else if dn > 100 {
		dn = 100
	}
	// 训练端: v/vma40-1 *100; s6/s96v-1 *100
	vma40 := rollMeanAt(v, 40, i)
	if vma40 > 0 {
		feats[17] = (v[i]/vma40 - 1) * 100
	}
	s6 := rollMeanAt(v, 6, i)
	s96 := rollMeanAt(v, 96, i)
	if s96 > 0 {
		feats[18] = (s6/s96 - 1) * 100
	}
	feats[19] = up
	feats[20] = dn
	feats[21] = (c[i] - o[i]) / rng * 100

	// H1: 使用开仓时刻 ts-1h 已收 bar（与训练 searchsorted(t1, ts-3600000) 一致）
	// 历史不足 → fail-closed 丢弃该 bar, 禁止静默填 0 推理
	j1 := lastClosedIdx(c1H, nowMs-3600000)
	if j1 < 49 { // ema50/atr14/rsi14 全窗口
		return feats, false
	}
	c1 := make([]float64, j1+1)
	h1 := make([]float64, j1+1)
	l1 := make([]float64, j1+1)
	for k := 0; k <= j1; k++ {
		c1[k] = c1H[k].Close
		h1[k] = c1H[k].High
		l1[k] = c1H[k].Low
		if c1[k] <= 0 {
			return feats, false
		}
	}
	feats[22] = (c1[j1]/c1[j1-1] - 1) * 100
	feats[23] = (c1[j1]/c1[j1-3] - 1) * 100
	e1 := emaAt(c1, 20, j1)
	e1b := emaAt(c1, 50, j1)
	if e1b <= 0 {
		return feats, false
	}
	feats[24] = (e1 - c1[j1]) / c1[j1] * 100
	feats[25] = rsiWilder(c1, 14)
	feats[26] = atrPctAt(h1, l1, c1, 14, j1)
	feats[27] = (e1 - e1b) / e1b * 100

	// H4: ts-4h 已收 bar; mom4/24/72 = 本币 4H 动量 − 全池中位 (与 lr_feature.go 相同去 β)
	j4 := lastClosedIdx(c4H, nowMs-14400000)
	if j4 < 19 { // ema20 全窗口 + mom 最长 lag=18
		return feats, false
	}
	c4 := make([]float64, j4+1)
	for k := 0; k <= j4; k++ {
		c4[k] = c4H[k].Close
		if c4[k] <= 0 {
			return feats, false
		}
	}
	feats[28] = (c4[j4]/c4[j4-1] - 1) * 100
	e4 := emaAt(c4, 20, j4)
	feats[29] = (e4 - c4[j4]) / c4[j4] * 100
	feats[30] = rsiWilder(c4, 14)
	for pi, lag := range momLags {
		if j4 < lag || c4[j4-lag] <= 0 {
			return feats, false
		}
		feats[31+pi] = (c4[j4]/c4[j4-lag]-1)*100 - poolMom[pi]
	}
	// [2026-09-25 2-3] 出口兜底：上面逐项校验难免有漏，这里做最后一道。
	//   宁可丢掉这一根 bar（该币本轮不出信号），也不能把 NaN/Inf 喂给模型 ——
	//   LightGBM 对 NaN 的处理是走 default_left，不会报错，只会静默给出错的分数。
	//   poolMom 为 NaN 也会在这里被拦下（强平距/除零等上游异常都会传导到这里）。
	for k := range feats {
		if math.IsNaN(feats[k]) || math.IsInf(feats[k], 0) {
			return feats, false
		}
	}
	return feats, true
}

// lastClosedIdx 开盘时间 <= t 的最大下标；无则 -1
func lastClosedIdx(cs []contract.OHLC, t int64) int {
	for k := len(cs) - 1; k >= 0; k-- {
		if cs[k].Ts <= t {
			return k
		}
	}
	return -1
}

func emaAt(c []float64, p, at int) float64 {
	if at < 0 || p <= 0 {
		return 0
	}
	a := 2.0 / (float64(p) + 1)
	out := c[0]
	for i := 1; i <= at && i < len(c); i++ {
		out = a*c[i] + (1-a)*out
	}
	return out
}

func rollMeanAt(a []float64, k, at int) float64 {
	if at+1 < k {
		return 0
	}
	s := 0.0
	for i := at - k + 1; i <= at; i++ {
		s += a[i]
	}
	return s / float64(k)
}

func rollStdAt(a []float64, k, at int) float64 {
	if at+1 < k {
		return 0
	}
	m := rollMeanAt(a, k, at)
	s := 0.0
	for i := at - k + 1; i <= at; i++ {
		d := a[i] - m
		s += d * d
	}
	return math.Sqrt(s / float64(k))
}

func rollMaxMin(h, l []float64, k, at int) (float64, float64) {
	if at < k-1 {
		return 0, 0
	}
	hh, ll := h[at], l[at]
	for i := at - k + 1; i < at; i++ {
		if h[i] > hh {
			hh = h[i]
		}
		if l[i] < ll {
			ll = l[i]
		}
	}
	return hh, ll
}

// rsiWilder 对齐 f36/_rsi: d=np.diff(c, prepend=c[0]); Wilder a=1/p from i=0
func rsiWilder(c []float64, p int) float64 {
	n := len(c)
	if n < p+1 {
		return 50
	}
	up := make([]float64, n)
	dn := make([]float64, n)
	for i := 1; i < n; i++ {
		d := c[i] - c[i-1]
		if d > 0 {
			up[i] = d
		} else if d < 0 {
			dn[i] = -d
		}
	}
	a := 1.0 / float64(p)
	au, ad := up[0], dn[0]
	for i := 1; i < n; i++ {
		au = a*up[i] + (1-a)*au
		ad = a*dn[i] + (1-a)*ad
	}
	if ad < 1e-12 {
		return 100
	}
	return 100 - 100/(1+au/ad)
}


// momLags 4h/24h/72h → 4H bar 数 (与 lr_feature 一致)
var momLags = [3]int{1, 6, 18}

// atrPctAt Wilder ATR% (exp007._atr_pct)
func atrPctAt(h, l, c []float64, n, at int) float64 {
	m := len(c)
	if m < n+1 || at < n || at >= m {
		return 0
	}
	tr := make([]float64, m)
	tr[0] = h[0] - l[0]
	for i := 1; i < m; i++ {
		d1 := h[i] - l[i]
		d2 := abs(h[i] - c[i-1])
		d3 := abs(l[i] - c[i-1])
		tr[i] = maxf(d1, maxf(d2, d3))
	}
	a := tr[0]
	k := 1.0 / float64(n)
	for i := 1; i <= at; i++ {
		a = k*tr[i] + (1-k)*a
	}
	if c[at] <= 0 {
		return 0
	}
	return a / c[at] * 100
}

// AtrPct 导出: 序列末根的 Wilder ATR%, 种子 tr[0] 与 Python _atr_pct / atrPctAt 同构。
// 供 v2_bridge 计算 SLPct/TPPct —— 禁止再引入 SMA 种子的第二套 ATR。
func AtrPct(h, l, c []float64, n int) float64 {
	if len(c) == 0 {
		return 0
	}
	return atrPctAt(h, l, c, n, len(c)-1)
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
