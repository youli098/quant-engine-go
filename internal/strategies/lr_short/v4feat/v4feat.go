package v4feat

import (
	"math"
)

// V4 追加特征(7维) — 与 Python src_c/features/extra_feats.build_extra4 逐值同口径
//
//	0 hi_ratio  = max(high,288)/close - 1        再 288 根滚动 z(ddof=1)
//	1 lo_ratio  = close/min(low,288) - 1         同上
//	2 vchg      = vol/mean(vol,12)               同上
//	3 vol_dir   = (vol/mean(vol,288))*sign(ret1) 同上
//	4 wick_net  = (close-low)/(high-low)         同上
//	5 adx14     = Wilder(14) DX 序列             同上
//	6 bbw       = 4*std20(close)/ma20(close)     同上
//
// 量口径: Python 训练用 OKX 第 8 列 volCcyQuote(成交额)。本实现用 Volume*Close,
// 两者的比值只差常数 ctVal, 在 v/mean(v,*) 除法中完全抵消 → 比值特征逐位一致。
// 所有窗口 ≤288, 引擎 5m 缓存 ~1500 根, 无全历史递推风险(ADX 的 Wilder 递推
// 从缓存起点起算, 与全历史的差异 ~e^{-1500/14} ≈ 0, 远低于 1e-6)。
const WindowZ = 288

// Bar 最小输入(与 contract.OHLC 对齐)
type Bar struct {
	High, Low, Close, Volume float64
	QuoteVol                 float64 // 成交额(USDT); 0 时回退 Volume*Close
}

func mean(a []float64) float64 {
	s := 0.0
	for _, x := range a {
		s += x
	}
	return s / float64(len(a))
}

// stdDDof1 样本标准差(pandas rolling().std() 默认 ddof=1)
func stdDDof1(a []float64) float64 {
	if len(a) < 2 {
		return math.NaN()
	}
	m := mean(a)
	s := 0.0
	for _, x := range a {
		d := x - m
		s += d * d
	}
	return math.Sqrt(s / float64(len(a)-1))
}

// wilder 递推: out[0]=a[0]; out[i]=out[i-1]+(a[i]-out[i-1])/n
func wilder(a []float64, n int) []float64 {
	out := make([]float64, len(a))
	if len(a) == 0 {
		return out
	}
	out[0] = a[0]
	k := 1.0 / float64(n)
	for i := 1; i < len(a); i++ {
		out[i] = out[i-1] + k*(a[i]-out[i-1])
	}
	return out
}

// rawSeries 计算每个 bar 的 7 个原始(未 z)特征, 长度 = len(bars)
func rawSeries(bars []Bar) [7][]float64 {
	n := len(bars)
	var out [7][]float64
	for k := range out {
		out[k] = make([]float64, n)
	}
	// vq = 张数 * 收盘价 (比值特征中 ctVal 抵消)
	vq := make([]float64, n)
	for i := range bars {
		if bars[i].QuoteVol > 0 {
			vq[i] = bars[i].QuoteVol
		} else {
			vq[i] = bars[i].Volume * bars[i].Close
		}
	}
	// 1) hi_ratio / lo_ratio
	for i := 0; i < n; i++ {
		out[0][i] = math.NaN()
		out[1][i] = math.NaN()
		if i < WindowZ-1 {
			continue
		}
		hh, ll := bars[i].High, bars[i].Low
		for j := i - WindowZ + 1; j <= i; j++ {
			if bars[j].High > hh {
				hh = bars[j].High
			}
			if bars[j].Low < ll {
				ll = bars[j].Low
			}
		}
		out[0][i] = hh/bars[i].Close - 1
		out[1][i] = bars[i].Close/ll - 1
	}
	// 2) vchg
	for i := 0; i < n; i++ {
		out[2][i] = math.NaN()
		if i < 11 {
			continue
		}
		out[2][i] = vq[i] / math.Max(mean(vq[i-11:i+1]), 1e-9) // Python: np.maximum(v12,1e-9)
	}
	// 3) vol_dir
	for i := 0; i < n; i++ {
		out[3][i] = math.NaN()
		if i < WindowZ-1 || i < 1 {
			continue
		}
		m := math.Max(mean(vq[i-WindowZ+1:i+1]), 1e-9) // Python: np.maximum(v288,1e-9)
		ret := bars[i].Close/bars[i-1].Close - 1
		sg := 0.0
		if ret > 0 {
			sg = 1
		} else if ret < 0 {
			sg = -1
		}
		out[3][i] = (vq[i] / m) * sg
	}
	// 4) wick_net
	for i := 0; i < n; i++ {
		// Python: (c-l)/np.maximum(h-l,1e-12) → 平盘 bar (h==l) 得 0, 不是 NaN。
		// 旧实现返回 NaN 会毒化其后 288 根 z 窗口 → 43% 可交易币(低流动性)永久无信号。
		out[4][i] = (bars[i].Close - bars[i].Low) / math.Max(bars[i].High-bars[i].Low, 1e-12)
	}
	// 5) adx14
	tr := make([]float64, n)
	pdm := make([]float64, n)
	ndm := make([]float64, n)
	for i := 0; i < n; i++ {
		pc := bars[i].Close
		if i > 0 {
			pc = bars[i-1].Close
		}
		tr[i] = math.Max(bars[i].High-bars[i].Low, math.Max(math.Abs(bars[i].High-pc), math.Abs(bars[i].Low-pc)))
		var up, dn float64
		if i > 0 {
			up = bars[i].High - bars[i-1].High
			dn = bars[i-1].Low - bars[i].Low
		}
		if up > dn && up > 0 {
			pdm[i] = up
		}
		if dn > up && dn > 0 {
			ndm[i] = dn
		}
	}
	atr := wilder(tr, 14)
	wpd := wilder(pdm, 14)
	wnd := wilder(ndm, 14)
	dx := make([]float64, n)
	for i := 0; i < n; i++ {
		pdi := 100 * wpd[i] / math.Max(atr[i], 1e-12)
		ndi := 100 * wnd[i] / math.Max(atr[i], 1e-12)
		dx[i] = 100 * math.Abs(pdi-ndi) / math.Max(pdi+ndi, 1e-12)
	}
	out[5] = wilder(dx, 14)
	// 6) bbw
	for i := 0; i < n; i++ {
		out[6][i] = math.NaN()
		if i < 19 {
			continue
		}
		win := make([]float64, 20)
		for j := 0; j < 20; j++ {
			win[j] = bars[i-19+j].Close
		}
		ma := math.Max(mean(win), 1e-12) // Python: 4*sd20/np.maximum(ma20,1e-12)
		out[6][i] = 4 * stdDDof1(win) / ma
	}
	return out
}

// ExtractV4 返回最后一根的 7 维 z 特征。需要 len(bars) >= WindowZ+16。
func ExtractV4(bars []Bar) ([7]float64, bool) {
	var out [7]float64
	n := len(bars)
	if n < WindowZ+16 {
		return out, false
	}
	raw := rawSeries(bars)
	// z-roll: 对每个特征取最后 WindowZ 个 raw, 计算 (x-mean)/std(ddof=1)
	for k := 0; k < 7; k++ {
		win := make([]float64, WindowZ)
		copy(win, raw[k][n-WindowZ:])
		for _, x := range win {
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return out, false
			}
		}
		m := mean(win)
		// Python _zroll: (x-m)/np.maximum(sd,1e-12) → 常数窗口得 0, 不是 NaN
		out[k] = (raw[k][n-1] - m) / math.Max(stdDDof1(win), 1e-12)
	}
	return out, true
}
// ExtractV4Series 返回整条序列的 7 维 z 特征(用于对拍/回放)。NaN 行表示该 bar 不可用。
func ExtractV4Series(bars []Bar) ([7][]float64, []bool) {
	n := len(bars)
	var out [7][]float64
	ok := make([]bool, n)
	for k := range out {
		out[k] = make([]float64, n)
		for i := range out[k] {
			out[k][i] = math.NaN()
		}
	}
	if n < WindowZ+16 {
		return out, ok
	}
	raw := rawSeries(bars)
	for i := WindowZ - 1; i < n; i++ {
		good := true
		for k := 0; k < 7 && good; k++ {
			win := raw[k][i-WindowZ+1 : i+1]
			for _, x := range win {
				if math.IsNaN(x) || math.IsInf(x, 0) {
					good = false
					break
				}
			}
			if !good {
				break
			}
			m := mean(win)
			out[k][i] = (raw[k][i] - m) / math.Max(stdDDof1(win), 1e-12)
		}
		ok[i] = good
	}
	return out, ok
}
