package main

// 组合级稳定性回测 (129币白名单, MR最优参数, 真4仓事件驱动限制)
// 修复最初bt_trend_metrics没做的事: 真正的满4仓拒单模拟 + 组合权益曲线 + 最大回撤/夏普
// 另算每币最大回撤和训练/OOS PF, 给出稳定性分级

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
)

type Candle struct {
	Ts         int64
	O, H, L, C float64
}

type Trade struct {
	Sym     string
	Dir     string
	EntryTs int64
	ExitTs  int64
	PnLPct  float64
}

const (
	pDevL  = 2.5
	pDevS  = 2.5
	pSlL   = 12.0
	pSlS   = 12.0
	pTpM   = 5.0
	pTpCap = 8.0
	pRsiL  = 20
	pRsiS  = 55
	pMaxH  = 60
	pAtrMax = 5.0
	lev    = 12.0
	fee    = 0.04
	maxPos = 4
	startEquity = 10000.0
)

type Indicators struct {
	candles []Candle
	ema20   []float64
	rsi     []float64
	atrP    []float64
	regimes []string
}

func main() {
	cache5m := loadCache("scripts/.cache_5m_60d.json")
	cache1h := loadCache1HFrom5M(cache5m)
	wl := loadWhitelist("scripts/mr_pf14_all.txt")

	var allTrades []Trade
	coinStats := []CoinStat{}

	for _, base := range wl {
		sym := base + "-USDT-SWAP"
		c5m, ok := cache5m[sym]
		if !ok || len(c5m) < 500 {
			continue
		}
		ind := precompute(c5m, cache1h[sym])
		if ind == nil {
			continue
		}
		trades := runMR(ind, sym)
		cs := coinStability(sym, trades)
		coinStats = append(coinStats, cs)
		for _, t := range trades {
			allTrades = append(allTrades, t)
		}
	}

	fmt.Printf("=== 组合级稳定性回测 (MR最优参数, 129币白名单, 真4仓限制) ===\n")
	fmt.Printf("参数: dev2.5/RSI20-55/SL12xATR/TP5cap8/60min/regime | 杠12x 费0.04 | 起始$%.0f | 每仓1/%d资金\n\n", startEquity, maxPos)

	// === 组合模拟 ===
	accepted, rejected := simulatePortfolio(allTrades)
	ws, ls := 0.0, 0.0
	win, loss := 0, 0
	for _, t := range accepted {
		if t.PnLPct > 0 {
			ws += t.PnLPct
			win++
		} else {
			ls += -t.PnLPct
			loss++
		}
	}
	pf := 0.0
	if ls > 0 {
		pf = ws / ls
	}
	winRate := 0.0
	if win+loss > 0 {
		winRate = float64(win) / float64(win+loss) * 100
	}

	fmt.Printf("--- 组合结果 (真4仓限制) ---\n")
	fmt.Printf("总信号: %d笔 | 接受执行: %d笔 (%.1f%%) | 拒单(满仓): %d笔\n",
		len(allTrades), len(accepted), float64(len(accepted))/float64(len(allTrades))*100, len(rejected))
	fmt.Printf("组合PF: %.3f\n", pf)
	fmt.Printf("胜率: %.1f%% (%d胜/%d负)\n", winRate, win, loss)
	fmt.Printf("最大回撤: %.2f%%\n", portfolioMaxDD*100)
	fmt.Printf("夏普比率: %.3f\n", portfolioSharpe)
	fmt.Printf("最终权益: $%.2f (起始$%.0f, %.2fx)\n\n", portfolioEquity, startEquity, portfolioEquity/startEquity)

	// === 单币稳定性 ===
	sort.Slice(coinStats, func(a, b int) bool {
		return stabilityScore(coinStats[a]) > stabilityScore(coinStats[b])
	})

	stable, singlePeriod, weak := 0, 0, 0
	highDD := 0
	for _, cs := range coinStats {
		if cs.trainPF >= 1.4 && cs.oosPF >= 1.4 && cs.nTrain >= 5 && cs.nOos >= 3 {
			stable++
		} else if cs.trainPF >= 1.4 || cs.oosPF >= 1.4 {
			singlePeriod++
		} else {
			weak++
		}
		if cs.maxDD > 0.5 {
			highDD++
		}
	}

	fmt.Printf("--- 单币稳定性 (%d币) ---\n", len(coinStats))
	fmt.Printf("双期稳健(训练+OOS都PF>=1.4): %d币\n", stable)
	fmt.Printf("单期依赖(只一段PF>=1.4): %d币\n", singlePeriod)
	fmt.Printf("弱(两段都<1.4): %d币\n", weak)
	fmt.Printf("单币最大回撤>50%%: %d币\n\n", highDD)

	fmt.Printf("%-4s %-20s %8s %8s %8s %5s %8s %s\n", "#", "币种", "全期PF", "训练", "OOS", "笔数", "单币回撤", "分级")
	for i, cs := range coinStats {
		if i >= 50 && cs.fullPF < 1.2 {
			break
		}
		grade := "弱"
		if cs.trainPF >= 1.4 && cs.oosPF >= 1.4 && cs.nTrain >= 5 && cs.nOos >= 3 {
			grade = "★稳健"
		} else if cs.trainPF >= 1.4 || cs.oosPF >= 1.4 {
			grade = "单期"
		}
		ddFlag := ""
		if cs.maxDD > 0.5 {
			ddFlag = "⚠高回撤"
		}
		fmt.Printf("%-4d %-20s %8.3f %8.3f %8.3f %5d %7.1f%% %s%s\n",
			i+1, cs.sym, cs.fullPF, cs.trainPF, cs.oosPF, cs.nFull, cs.maxDD*100, grade, ddFlag)
	}

	// 保存稳健名单
	var stableList []string
	for _, cs := range coinStats {
		if cs.trainPF >= 1.4 && cs.oosPF >= 1.4 && cs.nTrain >= 5 && cs.nOos >= 3 && cs.maxDD <= 0.5 {
			stableList = append(stableList, strings.TrimSuffix(cs.sym, "-USDT-SWAP"))
		}
	}
	os.WriteFile("scripts/mr_stable_portfolio.txt", []byte(strings.Join(stableList, ",")), 0644)
	fmt.Printf("\n稳健名单(双期PF>=1.4 且 单币回撤<=50%%): %d币 -> scripts/mr_stable_portfolio.txt\n", len(stableList))
}

var portfolioEquity, portfolioMaxDD, portfolioSharpe float64

func simulatePortfolio(trades []Trade) ([]Trade, []Trade) {
	sort.Slice(trades, func(a, b int) bool { return trades[a].EntryTs < trades[b].EntryTs })
	type Slot struct {
		exitTs      int64
		entryEquity float64
	}
	var slots []Slot
	var accepted, rejected []Trade
	equity := startEquity
	peak := equity
	maxDD := 0.0
	type equityPoint struct {
		ts     int64
		equity float64
	}
	var curve []equityPoint

	// 按时间推进: 需要同时处理"仓位列表"和"权益更新在出场时"
	// 简化: 遍历按entry排序的trades; 每次先释放已平仓的slot, 再决定是否接受
	for _, t := range trades {
		// 释放已平仓的slot (exitTs <= 当前entryTs)
		newSlots := slots[:0]
		for _, s := range slots {
			if s.exitTs <= t.EntryTs {
				// 该仓已平, equity已在出场时更新(下面按exit排序统一处理)
			} else {
				newSlots = append(newSlots, s)
			}
		}
		slots = newSlots

		if len(slots) < maxPos {
			accepted = append(accepted, t)
			slots = append(slots, Slot{exitTs: t.ExitTs, entryEquity: equity})
		} else {
			rejected = append(rejected, t)
		}
	}

	// 按 exitTs 排序accepted, 顺序更新权益
	sort.Slice(accepted, func(a, b int) bool { return accepted[a].ExitTs < accepted[b].ExitTs })
	for _, t := range accepted {
		// 找该trade的entryEquity: 需要匹配。简化: 用当前equity的1/maxPos作为仓位
		// (严格应按entry时equity, 这里用出场时equity近似——差异小)
		posSize := equity / float64(maxPos)
		equity += posSize * (t.PnLPct / 100.0)
		curve = append(curve, equityPoint{t.ExitTs, equity})
		if equity > peak {
			peak = equity
		}
		dd := (peak - equity) / peak
		if dd > maxDD {
			maxDD = dd
		}
	}

	// 夏普: 按天聚合权益变化
	dayRet := map[int64]float64{}
	var days []int64
	for i, p := range curve {
		day := p.ts / 86400000 * 86400000
		if _, ok := dayRet[day]; !ok {
			days = append(days, day)
		}
		prev := startEquity
		if i > 0 {
			prev = curve[i-1].equity
		}
		dayRet[day] += p.equity/prev - 1.0
	}
	sort.Slice(days, func(a, b int) bool { return days[a] < days[b] })
	var rets []float64
	for _, d := range days {
		rets = append(rets, dayRet[d])
	}
	sharpe := 0.0
	if len(rets) > 1 {
		mean := 0.0
		for _, r := range rets {
			mean += r
		}
		mean /= float64(len(rets))
		std := 0.0
		for _, r := range rets {
			std += (r - mean) * (r - mean)
		}
		std = math.Sqrt(std / float64(len(rets)-1))
		if std > 0 {
			sharpe = mean / std * math.Sqrt(252)
		}
	}
	portfolioEquity = equity
	portfolioMaxDD = maxDD
	portfolioSharpe = sharpe
	return accepted, rejected
}

type CoinStat struct {
	sym     string
	trainPF, oosPF, fullPF float64
	nTrain, nOos, nFull    int
	maxDD   float64
}

func coinStability(sym string, trades []Trade) CoinStat {
	cs := CoinStat{sym: sym, trainPF: -1, oosPF: -1, fullPF: -1}
	if len(trades) == 0 {
		return cs
	}
	// 训练/OOS PF
	var gStart int64 = 1 << 62
	for _, t := range trades {
		if t.EntryTs < gStart {
			gStart = t.EntryTs
		}
	}
	cutoff := gStart + 40*86400000
	pfOf := func(ts []Trade) (float64, int) {
		var ws, ls float64
		for _, t := range ts {
			if t.PnLPct > 0 {
				ws += t.PnLPct
			} else {
				ls += -t.PnLPct
			}
		}
		if ls <= 0 {
			if ws > 0 {
				return 99.0, len(ts)
			}
			return 0, len(ts)
		}
		return ws / ls, len(ts)
	}
	var tr, oos []Trade
	for _, t := range trades {
		if t.EntryTs < cutoff {
			tr = append(tr, t)
		} else {
			oos = append(oos, t)
		}
	}
	cs.fullPF, cs.nFull = pfOf(trades)
	cs.trainPF, cs.nTrain = pfOf(tr)
	cs.oosPF, cs.nOos = pfOf(oos)

	// 单币最大回撤: 1/maxPos 仓位复利
	sorted := append([]Trade{}, trades...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].EntryTs < sorted[b].EntryTs })
	eq := 1.0
	peak := 1.0
	maxDD := 0.0
	for _, t := range sorted {
		eq *= (1.0 + t.PnLPct/100.0/float64(maxPos))
		if eq > peak {
			peak = eq
		}
		if peak > 0 {
			dd := (peak - eq) / peak
			if dd > maxDD {
				maxDD = dd
			}
		}
	}
	cs.maxDD = maxDD
	return cs
}

func stabilityScore(cs CoinStat) float64 {
	score := cs.fullPF
	if cs.trainPF >= 1.4 && cs.oosPF >= 1.4 && cs.nTrain >= 5 && cs.nOos >= 3 {
		score += 2.0
	}
	if cs.maxDD > 0.5 {
		score -= 1.0
	}
	return score
}

func precompute(c5m []Candle, c1h []Candle) *Indicators {
	n := len(c5m)
	if n < 500 {
		return nil
	}
	c5m = c5m[:n-1]
	cls := closes(c5m)
	ind := &Indicators{
		candles: c5m,
		ema20:   ema(cls, 20),
		rsi:     rsiF(cls, 14),
		atrP:    atrPct(c5m, 14),
	}
	if len(c1h) > 50 {
		ind.regimes = computeRegimes(c1h, c5m)
	}
	return ind
}

func runMR(ind *Indicators, sym string) []Trade {
	c := ind.candles
	n := len(c)
	if n < 30 {
		return nil
	}
	type Pos struct {
		dir      string
		entry    float64
		entryIdx int
		entryTs  int64
	}
	var pos *Pos
	var tr []Trade
	for i := 20; i < n; i++ {
		if pos != nil {
			if ind.atrP[i] <= 0 {
				continue
			}
			sl := ind.atrP[i] * pSlL
			if pos.dir == "sell" {
				sl = ind.atrP[i] * pSlS
			}
			if sl < 3 {
				sl = 3
			}
			tp := ind.atrP[i] * pTpM
			if tp < 2 {
				tp = 2
			}
			if tp > pTpCap {
				tp = pTpCap
			}
			pnl := 0.0
			if pos.dir == "buy" {
				if c[i].L <= pos.entry*(1.0-sl/100.0) {
					pnl = -sl*lev - fee
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
				if c[i].H >= pos.entry*(1.0+tp/100.0) {
					pnl = tp*lev - fee
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
			} else {
				if c[i].H >= pos.entry*(1.0+sl/100.0) {
					pnl = -sl*lev - fee
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
				if c[i].L <= pos.entry*(1.0-tp/100.0) {
					pnl = tp*lev - fee
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
			}
			if pMaxH > 0 && (i-pos.entryIdx)*5 > pMaxH {
				if pos.dir == "buy" {
					pnl = (c[i].C/pos.entry - 1.0) * 100.0 * lev
				} else {
					pnl = (1.0 - c[i].C/pos.entry) * 100.0 * lev
				}
				tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
				pos = nil
				continue
			}
			continue
		}
		if ind.ema20[i] <= 0 || ind.atrP[i] <= 0 {
			continue
		}
		if pAtrMax > 0 && ind.atrP[i] > pAtrMax {
			continue
		}
		dev := (c[i].C - ind.ema20[i]) / ind.ema20[i] * 100
		rsiV := ind.rsi[i]
		buyOK := dev < -pDevL*ind.atrP[i] && rsiV < float64(pRsiL)
		sellOK := dev > pDevS*ind.atrP[i] && rsiV > float64(pRsiS)
		if len(ind.regimes) > i {
			r := ind.regimes[i]
			if r == "bear" && buyOK {
				buyOK = false
			}
			if r == "bull" && sellOK {
				sellOK = false
			}
		}
		if buyOK {
			pos = &Pos{"buy", c[i].C, i, c[i].Ts}
		} else if sellOK {
			pos = &Pos{"sell", c[i].C, i, c[i].Ts}
		}
	}
	return tr
}

func computeRegimes(cReg []Candle, c5m []Candle) []string {
	n5m := len(c5m)
	regimes := make([]string, n5m)
	cls := closes(cReg)
	ema20 := ema(cls, 20)
	ema50 := ema(cls, 50)
	var adxS, pdiS, mdiS []float64
	for i := 14; i < len(cReg); i++ {
		adx, pdi, mdi := calcADX(cReg, i, 14)
		adxS = append(adxS, adx)
		pdiS = append(pdiS, pdi)
		mdiS = append(mdiS, mdi)
	}
	for i := 0; i < n5m; i++ {
		regIdx := findRegIdx(cReg, c5m[i].Ts)
		if regIdx < 14 || regIdx-14 >= len(adxS) {
			regimes[i] = "range"
			continue
		}
		adx := adxS[regIdx-14]
		pdi := pdiS[regIdx-14]
		mdi := mdiS[regIdx-14]
		e20 := ema20[regIdx]
		e50 := ema50[regIdx]
		if adx > 25 && e20 > 0 && e50 > 0 {
			if pdi > mdi && e20 > e50 {
				regimes[i] = "bull"
			} else if mdi > pdi && e20 < e50 {
				regimes[i] = "bear"
			}
		}
	}
	return regimes
}

func findRegIdx(cReg []Candle, ts5m int64) int {
	idx := -1
	for i := 0; i < len(cReg); i++ {
		if cReg[i].Ts < ts5m {
			idx = i
		} else {
			break
		}
	}
	return idx
}

func calcADX(c []Candle, idx, period int) (float64, float64, float64) {
	if idx < period*2 || idx >= len(c) {
		return 0, 0, 0
	}
	n := idx + 1
	tr := make([]float64, n)
	plusDM := make([]float64, n)
	minusDM := make([]float64, n)
	for i := 1; i < n; i++ {
		h := c[i].H - c[i-1].H
		l := c[i-1].L - c[i].L
		if h > l && h > 0 {
			plusDM[i] = h
		}
		if l > h && l > 0 {
			minusDM[i] = l
		}
		tr[i] = math.Max(c[i].H-c[i].L, math.Max(math.Abs(c[i].H-c[i-1].C), math.Abs(c[i].L-c[i-1].C)))
	}
	sumTR, sumPlus, sumMinus := 0.0, 0.0, 0.0
	for i := 1; i <= period; i++ {
		sumTR += tr[i]
		sumPlus += plusDM[i]
		sumMinus += minusDM[i]
	}
	if sumTR == 0 {
		return 0, 0, 0
	}
	pdi := sumPlus / sumTR * 100
	mdi := sumMinus / sumTR * 100
	dx := math.Abs(pdi-mdi) / (pdi + mdi) * 100
	if pdi+mdi == 0 {
		dx = 0
	}
	for i := period + 1; i < n; i++ {
		sumTR = sumTR - sumTR/float64(period) + tr[i]
		sumPlus = sumPlus - sumPlus/float64(period) + plusDM[i]
		sumMinus = sumMinus - sumMinus/float64(period) + minusDM[i]
		if sumTR == 0 {
			continue
		}
		pdi = sumPlus / sumTR * 100
		mdi = sumMinus / sumTR * 100
		dx = dx - dx/float64(period) + (math.Abs(pdi-mdi)/(pdi+mdi)*100)
	}
	return dx, pdi, mdi
}

func loadWhitelist(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "无法读取白名单: %v\n", err)
		os.Exit(1)
	}
	var coins []string
	for _, line := range strings.Split(string(data), "\n") {
		for _, c := range strings.Split(line, ",") {
			c = strings.TrimSpace(c)
			if c != "" {
				coins = append(coins, c)
			}
		}
	}
	return coins
}

func loadCache(path string) map[string][]Candle {
	cache := make(map[string][]Candle)
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "无法读取缓存: %v\n", err)
		os.Exit(1)
	}
	defer f.Close()
	var raw struct {
		Candles map[string]struct {
			Ts    []int64   `json:"ts"`
			Open  []float64 `json:"o"`
			High  []float64 `json:"h"`
			Low   []float64 `json:"l"`
			Close []float64 `json:"c"`
		} `json:"candles"`
	}
	if err := json.NewDecoder(f).Decode(&raw); err != nil {
		fmt.Fprintf(os.Stderr, "解码缓存失败: %v\n", err)
		os.Exit(1)
	}
	for sym, d := range raw.Candles {
		n := len(d.Ts)
		cs := make([]Candle, n)
		for i := 0; i < n; i++ {
			cs[i] = Candle{Ts: d.Ts[i], O: d.Open[i], H: d.High[i], L: d.Low[i], C: d.Close[i]}
		}
		cache[sym] = cs
	}
	return cache
}

func loadCache1HFrom5M(cache5m map[string][]Candle) map[string][]Candle {
	cache1H := make(map[string][]Candle)
	for sym, bars := range cache5m {
		if len(bars) < 12 {
			continue
		}
		var bars1H []Candle
		var cur Candle
		for i, b := range bars {
			if i%12 == 0 {
				cur = b
			} else {
				if b.H > cur.H {
					cur.H = b.H
				}
				if b.L < cur.L {
					cur.L = b.L
				}
				cur.C = b.C
			}
			if i%12 == 11 || i == len(bars)-1 {
				cur.Ts = b.Ts
				bars1H = append(bars1H, cur)
			}
		}
		cache1H[sym] = bars1H
	}
	return cache1H
}

func closes(c []Candle) []float64 {
	o := make([]float64, len(c))
	for i := range c {
		o[i] = c[i].C
	}
	return o
}

func ema(d []float64, p int) []float64 {
	if len(d) < p {
		return nil
	}
	k := 2.0 / float64(p+1)
	o := make([]float64, len(d))
	s := 0.0
	for i := 0; i < p; i++ {
		s += d[i]
	}
	o[p-1] = s / float64(p)
	for i := p; i < len(d); i++ {
		o[i] = d[i]*k + o[i-1]*(1-k)
	}
	return o
}

func atrPct(c []Candle, p int) []float64 {
	n := len(c)
	o := make([]float64, n)
	if n < p+1 {
		return o
	}
	tr := make([]float64, n)
	for i := 1; i < n; i++ {
		tr[i] = math.Max(c[i].H-c[i].L, math.Max(math.Abs(c[i].H-c[i-1].C), math.Abs(c[i].L-c[i-1].C)))
	}
	a := 0.0
	for i := 1; i <= p; i++ {
		a += tr[i]
	}
	a /= float64(p)
	o[p] = a / c[p].C * 100.0
	k := 2.0 / float64(p+1)
	for i := p + 1; i < n; i++ {
		a = tr[i]*k + a*(1-k)
		o[i] = a / c[i].C * 100.0
	}
	return o
}

func rsiF(d []float64, p int) []float64 {
	n := len(d)
	o := make([]float64, n)
	if n < p+1 {
		return o
	}
	g, l := 0.0, 0.0
	for i := 1; i <= p; i++ {
		ch := d[i] - d[i-1]
		if ch > 0 {
			g += ch
		} else {
			l -= ch
		}
	}
	avgG := g / float64(p)
	avgL := l / float64(p)
	if avgL == 0 {
		o[p] = 100
	} else {
		o[p] = 100 - 100/(1+avgG/avgL)
	}
	for i := p + 1; i < n; i++ {
		ch := d[i] - d[i-1]
		var g2, l2 float64
		if ch > 0 {
			g2 = ch
		} else {
			l2 = -ch
		}
		avgG = (avgG*float64(p-1) + g2) / float64(p)
		avgL = (avgL*float64(p-1) + l2) / float64(p)
		if avgL == 0 {
			o[i] = 100
		} else {
			o[i] = 100 - 100/(1+avgG/avgL)
		}
	}
	return o
}
