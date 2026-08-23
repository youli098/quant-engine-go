package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
)

type Candle struct {
	Ts int64
	O, H, L, C float64
}

type Trade struct {
	Symbol  string
	EntryTs int64
	ExitTs  int64
	Dir     string
	PnLPct  float64
}

func main() {
	cache5m := loadCache("scripts/.cache_5m_60d.json")
	cache1h := loadCache1HFrom5M(cache5m)

	trend160 := loadWhitelist("scripts/trend160_whitelist.txt")

	var allTrades []Trade
	totalCoins := 0

	for _, sym := range trend160 {
		symFull := sym + "-USDT-SWAP"
		c5m, ok := cache5m[symFull]
		if !ok || len(c5m) < 500 {
			continue
		}
		c1h, ok := cache1h[symFull]
		if !ok || len(c1h) < 50 {
			continue
		}

		trades := runTrend(c5m, c1h)
		for _, t := range trades {
			allTrades = append(allTrades, Trade{
				Symbol:  sym,
				EntryTs: t.EntryTs,
				ExitTs:  t.ExitTs,
				Dir:     t.Dir,
				PnLPct:  t.PnLPct,
			})
		}
		totalCoins++
	}

	// 按入场时间排序
	sort.Slice(allTrades, func(i, j int) bool {
		return allTrades[i].EntryTs < allTrades[j].EntryTs
	})

	// 输出CSV
	w := csv.NewWriter(os.Stdout)
	w.Write([]string{"symbol", "entry_ts", "exit_ts", "dir", "pnl_pct"})
	for _, t := range allTrades {
		w.Write([]string{
			t.Symbol,
			strconv.FormatInt(t.EntryTs, 10),
			strconv.FormatInt(t.ExitTs, 10),
			t.Dir,
			fmt.Sprintf("%.4f", t.PnLPct),
		})
	}
	w.Flush()

	// 计算合并回撤/夏普
	calcMetrics(allTrades, totalCoins)
}

func runTrend(c5m, c1h []Candle) []Trade {
	n := len(c5m)
	if n < 30 {
		return nil
	}
	c5m = c5m[:n-1]
	n = len(c5m)

	cls := closes(c5m)
	atrP := atrPct(c5m, 14)
	ema20 := ema(cls, 20)
	rsi := rsiF(cls, 14)

	c1hCls := closes(c1h)
	c1hEma20 := ema(c1hCls, 20)
	c1hEma50 := ema(c1hCls, 50)
	c1hAdx := adxSeries(c1h, 14)
	c1hPdi := pdiSeries(c1h, 14)
	c1hMdi := mdiSeries(c1h, 14)

	type Pos struct {
		dir      string
		entry    float64
		entryTs  int64
		startIdx int
	}
	var pos *Pos
	var tr []Trade

	for i := 20; i < n; i++ {
		if pos != nil {
			if atrP[i] <= 0 {
				continue
			}
			sl := 3.0
			tp := 8.0

			pnl := 0.0
			if pos.dir == "buy" {
				if c5m[i].L <= pos.entry*(1.0-sl/100.0) {
					pnl = -sl*12.0 - 0.04
					tr = append(tr, Trade{EntryTs: pos.entryTs, ExitTs: c5m[i].Ts, Dir: "buy", PnLPct: pnl})
					pos = nil
					continue
				}
				if c5m[i].H >= pos.entry*(1.0+tp/100.0) {
					pnl = tp*12.0 - 0.04
					tr = append(tr, Trade{EntryTs: pos.entryTs, ExitTs: c5m[i].Ts, Dir: "buy", PnLPct: pnl})
					pos = nil
					continue
				}
			} else {
				if c5m[i].H >= pos.entry*(1.0+sl/100.0) {
					pnl = -sl*12.0 - 0.04
					tr = append(tr, Trade{EntryTs: pos.entryTs, ExitTs: c5m[i].Ts, Dir: "sell", PnLPct: pnl})
					pos = nil
					continue
				}
				if c5m[i].L <= pos.entry*(1.0-tp/100.0) {
					pnl = tp*12.0 - 0.04
					tr = append(tr, Trade{EntryTs: pos.entryTs, ExitTs: c5m[i].Ts, Dir: "sell", PnLPct: pnl})
					pos = nil
					continue
				}
			}
			if float64(i-pos.startIdx)*5 > 30 {
				if pos.dir == "buy" {
					pnl = (c5m[i].C/pos.entry - 1.0) * 100.0 * 12.0
				} else {
					pnl = (1.0 - c5m[i].C/pos.entry) * 100.0 * 12.0
				}
				tr = append(tr, Trade{EntryTs: pos.entryTs, ExitTs: c5m[i].Ts, Dir: pos.dir, PnLPct: pnl})
				pos = nil
				continue
			}
			continue
		}
		if ema20[i] <= 0 || atrP[i] <= 0 {
			continue
		}

		// 1H regime过滤
		regime := getRegime(c1h, c5m[i].Ts, c1hEma20, c1hEma50, c1hAdx, c1hPdi, c1hMdi)
		if regime == "bear" {
			continue
		}
		if regime == "bull" {
			continue
		}

		price := c5m[i].C
		rsiV := rsi[i]

		buyOK := price > ema20[i] && rsiV > 50
		sellOK := price < ema20[i] && rsiV < 50

		if buyOK {
			pos = &Pos{dir: "buy", entry: price, entryTs: c5m[i].Ts, startIdx: i}
		} else if sellOK {
			pos = &Pos{dir: "sell", entry: price, entryTs: c5m[i].Ts, startIdx: i}
		}
	}
	return tr
}

// calcMetrics 计算合并回撤/夏普（4仓限制对齐实盘）
func calcMetrics(trades []Trade, totalCoins int) {
	if len(trades) == 0 {
		return
	}

	const maxPos = 4
	const startEquity = 10000.0

	// 按天聚合PnL（每仓1/4资金）
	dailyPnL := make(map[int64]float64)
	ws, ls := 0.0, 0.0
	winCount, lossCount := 0, 0

	for _, t := range trades {
		day := t.ExitTs / 86400000 * 86400000
		// 每仓分配 1/maxPos 资金
		dailyPnL[day] += t.PnLPct / 100.0 / float64(maxPos)

		if t.PnLPct > 0 {
			ws += t.PnLPct
			winCount++
		} else {
			ls += -t.PnLPct
			lossCount++
		}
	}

	// 按天排序
	var days []int64
	for d := range dailyPnL {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })

	// 构建权益曲线
	equity := startEquity
	peak := equity
	maxDD := 0.0
	var dailyRet []float64

	for _, d := range days {
		ret := dailyPnL[d]
		equity *= (1 + ret)
		dailyRet = append(dailyRet, ret)

		if equity > peak {
			peak = equity
		}
		dd := (peak - equity) / peak
		if dd > maxDD {
			maxDD = dd
		}
	}

	// 计算夏普
	sharpe := 0.0
	if len(dailyRet) > 1 {
		meanRet := 0.0
		for _, r := range dailyRet {
			meanRet += r
		}
		meanRet /= float64(len(dailyRet))

		stdRet := 0.0
		for _, r := range dailyRet {
			stdRet += (r - meanRet) * (r - meanRet)
		}
		stdRet = math.Sqrt(stdRet / float64(len(dailyRet)-1))

		if stdRet > 0 {
			sharpe = meanRet / stdRet * math.Sqrt(252)
		}
	}

	pf := 0.0
	if ls > 0 {
		pf = ws / ls
	}

	winRate := 0.0
	if winCount+lossCount > 0 {
		winRate = float64(winCount) / float64(winCount+lossCount) * 100
	}

	fmt.Fprintf(os.Stderr, "\n=== 合并回撤/夏普 (%d币, %d笔交易, %d仓限制) ===\n",
		totalCoins, len(trades), maxPos)
	fmt.Fprintf(os.Stderr, "合并PF: %.3f\n", pf)
	fmt.Fprintf(os.Stderr, "胜率: %.1f%% (%d胜/%d负)\n", winRate, winCount, lossCount)
	fmt.Fprintf(os.Stderr, "最大回撤: %.2f%%\n", maxDD*100)
	fmt.Fprintf(os.Stderr, "夏普比率: %.3f\n", sharpe)
	fmt.Fprintf(os.Stderr, "最终权益: $%.2f (起始$%.0f, %.1fx)\n", equity, startEquity, equity/startEquity)
}

func getRegime(c1h []Candle, ts5m int64, ema20, ema50, adx, pdi, mdi []float64) string {
	idx := findRegIdx(c1h, ts5m)
	if idx < 14 || idx-14 >= len(adx) {
		return "range"
	}
	a := adx[idx-14]
	p := pdi[idx-14]
	m := mdi[idx-14]
	e20 := ema20[idx]
	e50 := ema50[idx]

	if a > 25 && e20 > 0 && e50 > 0 {
		if p > m && e20 > e50 {
			return "bull"
		}
		if m > p && e20 < e50 {
			return "bear"
		}
	}
	return "range"
}

func findRegIdx(cReg []Candle, ts5m int64) int {
	for i := 0; i < len(cReg); i++ {
		if cReg[i].Ts >= ts5m {
			return i
		}
	}
	return len(cReg) - 1
}

func adxSeries(c []Candle, period int) []float64 {
	var adx []float64
	for i := period * 2; i < len(c); i++ {
		a, _, _ := calcADX(c, i, period)
		adx = append(adx, a)
	}
	return adx
}

func pdiSeries(c []Candle, period int) []float64 {
	var pdi []float64
	for i := period * 2; i < len(c); i++ {
		_, p, _ := calcADX(c, i, period)
		pdi = append(pdi, p)
	}
	return pdi
}

func mdiSeries(c []Candle, period int) []float64 {
	var mdi []float64
	for i := period * 2; i < len(c); i++ {
		_, _, m := calcADX(c, i, period)
		mdi = append(mdi, m)
	}
	return mdi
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
		plusDM[i] = 0.0
		minusDM[i] = 0.0
		if h > l && h > 0 {
			plusDM[i] = h
		}
		if l > h && l > 0 {
			minusDM[i] = l
		}
		tr[i] = math.Max(c[i].H-c[i].L, math.Max(math.Abs(c[i].H-c[i-1].C), math.Abs(c[i].L-c[i-1].C)))
	}
	sumTR := 0.0
	sumPlus := 0.0
	sumMinus := 0.0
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
		return nil
	}
	var coins []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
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
	f, _ := os.Open(path)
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
	json.NewDecoder(f).Decode(&raw)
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
		g2, l2 := 0.0, 0.0
		if ch > 0 {
			g2 = ch
		} else {
			l2 = -ch
		}
		avgG = (avgG*float64(p-1)+g2) / float64(p)
		avgL = (avgL*float64(p-1)+l2) / float64(p)
		if avgL == 0 {
			o[i] = 100
		} else {
			o[i] = 100 - 100/(1+avgG/avgL)
		}
	}
	return o
}
