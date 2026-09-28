package signal

// [2026-09-05] z1 从零特征集 (对齐训练端 feat_zero, FAM="T5,M5,V5,F5,H1,H4,CS,CTX,FUND" 34维)
// 注: 训练默认 FAM 含 S5 (37维); Go 端当前实现 34 维 (无 S5), 与 FAM 不含 S5 的模型对齐。
// 全部因果: 5m 指标只用 <=当前bar; H1/H4/CS/CTX/FUND 只用已收盘 bar(开盘t+周期<=信号ts)。
// 布局: T5[0..7] M5[8..11] V5[12..14] F5[15..16] H1[17..22] H4[23..25] CS[26..28] CTX[29..31] FUND[32..33]
// 引擎侧 evalCandles 已剔除未收盘5m bar(multi_strategy evaluateML), 与训练"bar收盘定信号"一致。

import (
	"math"

	"quant-engine/okx"
)

const ZeroFeatureCount = 34

type MLFeatureVectorZero [ZeroFeatureCount]float64

func (v *MLFeatureVectorZero) ToSlice() []float64 {
	s := make([]float64, ZeroFeatureCount)
	for i := range s {
		s[i] = v[i]
	}
	return s
}

func lastMean(a []float64, k int) float64 {
	n := len(a)
	if k <= 0 || n < k {
		return 0
	}
	s := 0.0
	for i := n - k; i < n; i++ {
		s += a[i]
	}
	return s / float64(k)
}

func lastStd(a []float64, k int) float64 {
	n := len(a)
	if k <= 0 || n < k {
		return 0
	}
	m := lastMean(a, k)
	s2 := 0.0
	for i := n - k; i < n; i++ {
		d := a[i] - m
		s2 += d * d
	}
	return sqrtGo(s2 / float64(k))
}

func lastMax(a []float64, k int) float64 {
	n := len(a)
	if k <= 0 || n < k {
		return 0
	}
	m := a[n-1]
	for i := n - k; i < n; i++ {
		if a[i] > m {
			m = a[i]
		}
	}
	return m
}

func lastMin(a []float64, k int) float64 {
	n := len(a)
	if k <= 0 || n < k {
		return 0
	}
	m := a[n-1]
	for i := n - k; i < n; i++ {
		if a[i] < m {
			m = a[i]
		}
	}
	return m
}

func sqrtGo(x float64) float64 {
	if x <= 0 {
		return 0
	}
	return math.Sqrt(x)
}

// ExtractMLFeaturesZero 从K线提取 34 维 z1 特征 (最后一根bar)
func ExtractMLFeaturesZero(candles []okx.Candle, c1H, c4H []okx.Candle, sym string) *MLFeatureVectorZero {
	n := len(candles)
	if n < 80 {
		return nil
	}
	i := n - 1
	c := candleCloses(candles)
	h := candleHighs(candles)
	l := candleLows(candles)
	tss := candleTs(candles)
	vv := make([]float64, n)
	for k, cd := range candles {
		vv[k] = cd.Volume
	}
	var f MLFeatureVectorZero

	// === T5 (8) 5m趋势 ===
	for bi, k := range []int{1, 3, 6, 12, 288} {
		base := i - k
		if base < 0 {
			f[bi] = 0
		} else if c[base] > 0 {
			f[bi] = (c[i]/c[base] - 1) * 100
		}
	}
	e20 := emaSeries(c, 20)
	e50 := emaSeries(c, 50)
	if e20[i] > 0 {
		f[5] = (c[i] - e20[i]) / e20[i] * 100
	}
	if e50[i] > 0 {
		f[6] = (c[i] - e50[i]) / e50[i] * 100
	}
	b3 := i - 3
	if b3 >= 0 && e20[b3] != 0 {
		f[7] = (e20[i]/e20[b3] - 1) * 100
	}

	// === M5 (4) 均值回归 ===
	if n >= 24 {
		sd24 := lastStd(c, 24)
		if sd24 > 0 {
			f[8] = (c[i] - lastMean(c, 24)) / maxF(sd24, 1e-12)
		}
	}
	if n >= 96 {
		sd96 := lastStd(c, 96)
		if sd96 > 0 {
			f[9] = (c[i] - lastMean(c, 96)) / maxF(sd96, 1e-12)
		}
	}
	rs := rsiSeries(c, 14)
	f[10] = rs[i]
	if n >= 14 {
		hh := lastMax(h, 14)
		ll := lastMin(l, 14)
		if hh > ll {
			f[11] = (c[i] - ll) / (hh - ll) * 100
		} else {
			f[11] = 50
		}
	} else {
		f[11] = 50
	}

	// === V5 (3) 波动 ===
	a14 := atrPctSeries(h, l, c, 14)
	f[12] = a14[i]
	if n >= 56 {
		a56 := atrPctSeries(h, l, c, 56)
		if a56[i] > 0 {
			f[13] = a14[i] / a56[i]
		} else {
			f[13] = 1.0
		}
	} else {
		f[13] = 1.0
	}
	if n >= 24 && c[i] > 0 {
		f[14] = 4 * lastStd(c, 24) / c[i] * 100
	}

	// === F5 (2) 量能 ===
	if n >= 40 {
		m40 := lastMean(vv, 40)
		if m40 > 0 {
			f[15] = (vv[i]/m40 - 1) * 100
		}
	}
	if n >= 96 {
		m6 := lastMean(vv, 6)
		m96 := lastMean(vv, 96)
		if m96 > 0 {
			f[16] = (m6/m96 - 1) * 100
		}
	}

	// === H1 (6) 1H 已收盘对齐 ===
	if len(c1H) > 30 {
		c1 := candleCloses(c1H)
		h1 := candleHighs(c1H)
		l1 := candleLows(c1H)
		t1 := candleTs(c1H)
		j := lastIndexLE(t1, tss[i]-3600000)
		if j < 0 {
			j = 0
		}
		if j > len(c1)-1 {
			j = len(c1) - 1
		}
		if j >= 1 && c1[j-1] > 0 {
			f[17] = (c1[j]/c1[j-1] - 1) * 100
		}
		if j >= 3 && c1[j-3] > 0 {
			f[18] = (c1[j]/c1[j-3] - 1) * 100
		}
		e1 := emaSeries(c1, 20)
		e1b := emaSeries(c1, 50)
		if c1[j] > 0 {
			f[19] = (e1[j] - c1[j]) / c1[j] * 100
		}
		r1s := rsiSeries(c1, 14)
		f[20] = r1s[j]
		a1 := atrPctSeries(h1, l1, c1, 14)
		f[21] = a1[j]
		if e1b[j] > 0 {
			f[22] = (e1[j] - e1b[j]) / e1b[j] * 100
		}
	}

	// === H4 (3) 4H 已收盘对齐 (j<1 全零, 对齐训练端 j0 掩码) ===
	if len(c4H) > 30 {
		c4 := candleCloses(c4H)
		t4 := candleTs(c4H)
		j := lastIndexLE(t4, tss[i]-14400000)
		if j < 0 {
			j = 0
		}
		if j > len(c4)-1 {
			j = len(c4) - 1
		}
		if j >= 1 {
			if c4[j-1] > 0 {
				f[23] = (c4[j]/c4[j-1] - 1) * 100
			}
			if c4[j] > 0 {
				e4 := emaSeries(c4, 20)
				f[24] = (e4[j] - c4[j]) / c4[j] * 100
			}
			r4s := rsiSeries(c4, 14)
			f[25] = r4s[j]
		}
	}

	// === CS (3) 截面排名 + CTX (3) 市场背景 ===
	// 时间口径对齐训练端: 用5m bar开盘ts, 已收盘1H列 = floor((ts-1h)/1h)
	csArr, ctxArr := GetCSCTX(sym, tss[i])
	f[26], f[27], f[28] = csArr[0], csArr[1], csArr[2]
	f[29], f[30], f[31] = ctxArr[0], ctxArr[1], ctxArr[2]

	// === FUND (2) 资金费 (bps) ===
	f[32], f[33] = FundingDims(sym, tss[i])

	return &f
}

func maxF(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
