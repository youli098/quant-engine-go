package lr_short

// lr_feature.go — mtf7b 7 维特征计算 (exp172/exp165 路径的 Go 实现)
// [2026-09-21] 逐行对齐 quant-v2 features/exp007_zrev.py + mtf_prep2.py:
//   - RSI/ATR 的预热与平滑方式必须与 Python 完全一致 (parity 校验覆盖)
//   - z24/z96: 过去 N 根(含当前)收盘的均值与总体标准差(ddof=0)
//   - atr_ratio = atr_pct(14)/atr_pct(56), atr_pct = Wilder ATR / close * 100
//   - mom4/24/72: 4H bar 收盘动量(1/6/18 根), 每时点减全池中位数(横截面去 β)
//   - 只用已收盘 4H bar: 开盘时间 <= now-4h

import (
	"math"

	"quant-engine/internal/contract"
)

// momLags 三个跨度对应的 4H bar 根数
var momLags = [3]int{1, 6, 18} // 4h / 24h / 72h

// ExtractLRFeatures 从 5m 与 4H K 线提取 7 维特征
//   - c5m: 5m K 线(升序, 最后一根为最新已收盘 bar), 长度 ≥ 120
//   - c4H: 4H K 线(升序), 长度 ≥ 19
//   - nowMs: 当前 5m bar 收盘时间戳(ms)。4H 动量只用开盘 <= nowMs-4h 的已收盘 bar
//   - poolMomMed: 全池中位动量 [mom4, mom24, mom72](由引擎跨 419 币聚合, nanmedian 语义)
//
// 任一前置数据不足时返回 ok=false (调用方跳过该币本 bar, 等同回测中 warmup 缺失)。
func ExtractLRFeatures(c5m []contract.OHLC, c4H []contract.OHLC, nowMs int64,
	poolMomMed [3]float64) (feats [7]float64, ok bool) {

	n := len(c5m)
	if n < 120 {
		return feats, false
	}
	c := make([]float64, n)
	h := make([]float64, n)
	l := make([]float64, n)
	for i, x := range c5m {
		c[i] = x.Close
		h[i] = x.High
		l[i] = x.Low
	}
	// [P1-③ 毒值校验] NaN/Inf 一律判 invalid(fail-closed)。
	//   NaN 不满足任何大小比较, 旧 `v <= 0` 完全拦不住: 一根 NaN 收盘价会进
	//   Wilder RSI/ATR 递推把 ag/al/ATR 永久毒化 → 该币此后所有 bar 静默 0 信号;
	//   NaN/Inf High/Low 同样毒化 ATR。Inf 则让 zscore/动量产出"看似正常"的极值特征。
	//   口径与 signal/lr_feature.go(=parity 基准实现)一致, 毒值返回 invalid(ok=false)。
	//   parity 对拍: cmd/lrparity(特征层逐值对拍) + signal/golden_parity_test.go
	//   TestGoldenLRParity(推理层 golden 门禁) —— 改本文件必须过这两处。
	for i := 0; i < n; i++ {
		if !(c[i] > 0) || math.IsInf(c[i], 0) ||
			math.IsNaN(h[i]) || math.IsInf(h[i], 0) ||
			math.IsNaN(l[i]) || math.IsInf(l[i], 0) {
			return feats, false // 训练端 fail-closed: 非正/NaN/Inf 收盘价或脏高低价直接弃用
		}
	}

	i := n - 1

	// ---- z24 / z96: 滚动均值与总体标准差 (ddof=0, 窗口含当前) ----
	z24, ok24 := zscore(c, 24, i)
	z96, ok96 := zscore(c, 96, i)
	if !ok24 || !ok96 {
		return feats, false
	}
	feats[0] = z24
	feats[1] = z96

	// ---- rsi14: 对齐 exp007_zrev._rsi (自定义预热) ----
	feats[2] = rsiZrev(c, 14)

	// ---- atr_ratio = atr_pct(14) / atr_pct(56) ----
	a14 := atrPctAt(h, l, c, 14, i)
	a56 := atrPctAt(h, l, c, 56, i)
	if a56 > 1e-8 && a14 > 0 {
		feats[3] = a14 / a56
	} else {
		return feats, false // nan → 该 bar 不可用(训练端同口径)
	}

	// ---- mom4/24/72: 已收盘 4H bar 动量 − 全池中位 ----
	if len(c4H) < 19 {
		return feats, false
	}
	cut := nowMs - 4*3600000 // 只允许开盘 <= now-4h 的 4H bar
	j := -1
	for k := len(c4H) - 1; k >= 0; k-- {
		if c4H[k].Ts <= cut {
			j = k
			break
		}
	}
	if j < 18 {
		return feats, false
	}
	cl := make([]float64, j+1)
	for k := 0; k <= j; k++ {
		cl[k] = c4H[k].Close
		if cl[k] <= 0 {
			return feats, false
		}
	}
	for pi, lag := range momLags {
		if cl[j-lag] <= 0 {
			return feats, false
		}
		mom := (cl[j]/cl[j-lag] - 1.0) * 100.0
		feats[4+pi] = mom - poolMomMed[pi]
	}
	// [P1-③ 出口兜底] 任一特征 NaN/Inf(如 poolMomMed 毒值)一律判 invalid,
	//   绝不把脏特征喂给 LR 推理 —— 静默 0 信号比拒开更难排查。
	for fi := range feats {
		if math.IsNaN(feats[fi]) || math.IsInf(feats[fi], 0) {
			return feats, false
		}
	}
	return feats, true
}

// zscore 滚动 Z 分数 (窗口含当前, 总体标准差 ddof=0)
// 两遍法 (先均值后方差), 与 LGB rollStdAt / Python np.std 同构,
// 避免 E[x²]-E[x]² 一遍法在大价格量级下的消去误差。
// [P1-③ 修复] 原一遍法与 signal/lr_feature.go(=parity 基准)分叉, 大价格量级下
//   有消去误差, 逐值对拍过不了 cmd/lrparity; 现与基准实现逐字对齐。
func zscore(c []float64, win, i int) (float64, bool) {
	if i+1 < win {
		return 0, false
	}
	sum := 0.0
	for k := i - win + 1; k <= i; k++ {
		sum += c[k]
	}
	mean := sum / float64(win)
	var2 := 0.0
	for k := i - win + 1; k <= i; k++ {
		d := c[k] - mean
		var2 += d * d
	}
	sd := math.Sqrt(var2 / float64(win))
	if sd <= 1e-12 {
		return 0, false // 训练端: sd<=1e-12 → nan → 该 bar 弃用
	}
	return (c[i] - mean) / sd, true
}

// rsiZrev 对齐 exp007_zrev._rsi:
//   - i<=n: ag = mean(前 i 个差分中的正部), al = mean(负部绝对值)
//   - i>n: Wilder 平滑 ag = (ag*(n-1)+up)/n
//   - al<1e-12 → 100
func rsiZrev(c []float64, n int) float64 {
	m := len(c)
	if m < n+1 {
		return 50
	}
	// ★ parity 修正 (2026-09-21): Python np.diff 的 d[0]=c[1]-c[0],
	//   循环 i 的 up/dn 用 d[i-1]=c[i]-c[i-1] ⇒ Go 用 d[i] (非 d[i-1]).
	//   预热 d[:i] = diff 前 i 个 = Go d[1..i]. 错位一根 bar 曾致 rsi14 差 4~6 点.
	d := make([]float64, m)
	for i := 1; i < m; i++ {
		d[i] = c[i] - c[i-1]
	}
	ag := make([]float64, m)
	al := make([]float64, m)
	out := make([]float64, m)
	for i := 0; i < m; i++ {
		out[i] = 50
	}
	for i := 1; i < m; i++ {
		up := math.Max(d[i], 0)
		dn := math.Max(-d[i], 0)
		if i <= n {
			// Python: np.mean(d[:i][d[:i]>0]) — diff 前 i 个 = Go d[1..i] 的正部
			sg, sl, cg, cl2 := 0.0, 0.0, 0, 0
			for k := 1; k <= i; k++ {
				if d[k] > 0 {
					sg += d[k]
					cg++
				} else if d[k] < 0 {
					sl += -d[k]
					cl2++
				}
			}
			if cg > 0 {
				ag[i] = sg / float64(cg)
			}
			if cl2 > 0 {
				al[i] = sl / float64(cl2)
			}
		} else {
			ag[i] = (ag[i-1]*float64(n-1) + up) / float64(n)
			al[i] = (al[i-1]*float64(n-1) + dn) / float64(n)
		}
		if al[i] < 1e-12 {
			out[i] = 100.0
		} else {
			out[i] = 100.0 - 100.0/(1.0+ag[i]/al[i])
		}
	}
	return out[m-1]
}

// atrPctZrev 对齐 exp007_zrev._atr_pct: Wilder ATR / close * 100
// 初值 = tr[1..n] 的平均(注意 tr[0]=h[0]-l[0] 不参与均值), 从 i=n 起输出
func atrPctZrev(h, l, c []float64, n int) float64 {
	m := len(c)
	if m < n+1 {
		return 0
	}
	tr := make([]float64, m)
	tr[0] = h[0] - l[0]
	for i := 1; i < m; i++ {
		tr[i] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
	}
	a := 0.0
	for i := 1; i <= n; i++ {
		a += tr[i]
	}
	a /= float64(n)
	out := 0.0
	if c[n] > 0 {
		out = a / c[n] * 100.0
	}
	if m > n {
		// 若调用点在 n 之后, 递推到 i (与训练端逐点输出一致)
		return out
	}
	return out
}

// atrPctAt 递推到下标 at (>=n), 返回该点 atr_pct — parity 用
func atrPctAt(h, l, c []float64, n, at int) float64 {
	m := len(c)
	if m < n+1 || at < n || at >= m {
		return 0
	}
	tr := make([]float64, m)
	tr[0] = h[0] - l[0]
	for i := 1; i < m; i++ {
		tr[i] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
	}
	a := 0.0
	for i := 1; i <= n; i++ {
		a += tr[i]
	}
	a /= float64(n)
	out := 0.0
	if c[n] > 0 {
		out = a / c[n] * 100.0
	}
	for i := n + 1; i <= at; i++ {
		a = (a*float64(n-1) + tr[i]) / float64(n)
		if c[i] > 0 {
			out = a / c[i] * 100.0
		}
	}
	return out
}

// rsiAt 递推到下标 at — parity 用
func rsiAt(c []float64, n, at int) float64 {
	return rsiZrev(c[:at+1], n)
}

// zAt 下标 at 的 z 分数 — parity 用
func zAt(c []float64, win, at int) (float64, bool) {
	return zscore(c, win, at)
}
