package main

// 引擎对齐回测: 复刻 calcDynamicLeverage + 动态保证金 + 不对称SL/TP + 固定入场SL/TP
// 对比: 当前原实盘参数 vs PF最优 vs 回撤最优 (全期 + 样本外20天)
// 未来函数防护: regime只用已收盘1H K线; SL/TP在入场bar一次性锁定; ADX索引对齐
// 过拟合提示: 129币名单本身是全期in-sample选出, 重点看OOS列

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
	Sym      string
	Dir      string
	EntryTs  int64
	ExitTs   int64
	MovePct  float64 // 纯价格变动%(不含杠杆), SL为负
	ExitType string   // "SL" / "TP" / "TIME"
}

type Params struct {
	Name        string
	Dev         float64
	RsiL        int
	RsiS        int
	SlLongMult  float64
	SlShortMult float64
	SlFloor     float64
	SlCap       float64
	TpMult      float64
	TpFloor     float64
	TpCap       float64
	MaxHold     int
}

type Indicators struct {
	candles []Candle
	ema20   []float64
	rsi     []float64
	atrP    []float64
	regimes []string
}

const (
	maxPos       = 4
	startEquity  = 10000.0
	marginPerPos = 0.35
	feeRate      = 0.0004
	score        = 0.8 // MR信号固定score
)

type Metric struct {
	pf, dd, winRate float64
}

func main() {
	cache5m := loadCache("scripts/.cache_5m_60d.json")
	cache1h := loadCache1HFrom5M(cache5m)
	wl := loadWhitelist("scripts/mr_pf14_all.txt")

	type CoinData struct {
		sym string
		ind *Indicators
	}
	var coins []CoinData
	for _, base := range wl {
		sym := base + "-USDT-SWAP"
		c5m, ok := cache5m[sym]
		if !ok || len(c5m) < 500 {
			continue
		}
		ind := precompute(c5m, cache1h[sym])
		if ind != nil {
			coins = append(coins, CoinData{sym, ind})
		}
	}

	params := []Params{
		{"当前原实盘 dev2.5/RSI15-60/TP7cap12/30min", 2.5, 15, 60, 12, 8, 3, 12, 7, 1.5, 12, 30},
		{"PF最优 dev2.5/RSI20-55/TP5cap8/60min", 2.5, 20, 55, 12, 8, 3, 12, 5, 1.5, 8, 60},
		{"回撤最优 dev3.0/RSI25-50/TP5cap5/60min", 3.0, 25, 50, 12, 8, 3, 12, 5, 1.5, 5, 60},
	}

	fmt.Printf("=== 引擎对齐回测 (129币白名单, 动态杠杆+动态保证金+不对称SL/TP) ===\n")
	fmt.Printf("复刻: calcDynamicLeverage(base15×余额×信号×持仓, clamp2-15) | 保证金=min(权益×0.35×1.6×余额, 权益/4×0.95)\n")
	fmt.Printf("做空SL=8×ATR / 做多SL=12×ATR (clamp3-12) | TP=clamp(tpMult×ATR, 1.5, cap) | 费%.2f%%双边 | 起始$%.0f\n\n", feeRate*100*2, startEquity)

	// 每币全期trades按参数生成
	allTrades := make([][]Trade, len(params))
	for _, cd := range coins {
		for pi, p := range params {
			allTrades[pi] = append(allTrades[pi], runMR(cd.ind, cd.sym, p)...)
		}
	}

	// 样本外切分点(前40天/后20天)
	var gStart int64 = 1 << 62
	for _, cd := range coins {
		for _, t := range allTrades[0] {
			if t.Sym == cd.sym && t.EntryTs < gStart {
				gStart = t.EntryTs
			}
		}
	}
	cutoff := gStart + 40*86400000

	fmt.Printf("%-42s %8s %9s %7s %8s %9s %7s\n", "参数配置", "全期PF", "全期回撤", "全期胜率", "OOS PF", "OOS回撤", "OOS胜率")
	fmt.Println(strings.Repeat("-", 96))

	for pi, p := range params {
		full := simulate(allTrades[pi], 15, 0.35) // 全期
		// OOS: 只取entry>=cutoff的交易, 权益重置
		var oosTrades []Trade
		for _, t := range allTrades[pi] {
			if t.EntryTs >= cutoff {
				oosTrades = append(oosTrades, t)
			}
		}
		oos := simulate(oosTrades, 15, 0.35)
		fmt.Printf("%-42s %8.3f %8.1f%% %6.1f%% %9.3f %8.1f%% %6.1f%%\n",
			p.Name, full.pf, full.dd*100, full.winRate, oos.pf, oos.dd*100, oos.winRate)
	}
	fmt.Println("\n注: OOS=后20天独立回测(权益重置$10000), 避开前40天in-sample污染")
	fmt.Println("过拟合风险: 129币名单本身用全期PF>=1.4选出, 全期列仍偏乐观; OOS列更能反映真实外推能力")

	// === 杠杆×仓位阶梯 (PF最优参数) ===
	bestTrades := allTrades[1] // PF最优: dev2.5/RSI20-55/TP5cap8/60min
	var bestOOS []Trade
	for _, t := range bestTrades {
		if t.EntryTs >= cutoff {
			bestOOS = append(bestOOS, t)
		}
	}
	fmt.Printf("\n\n=== 杠杆上限 × 保证金档位阶梯 (PF最优参数 dev2.5/RSI20-55/TP5cap8/60min) ===\n")
	fmt.Printf("%-8s %-10s %8s %9s %8s %9s %s\n", "杠杆上限", "保证金", "全期PF", "全期回撤", "OOS PF", "OOS回撤", "判定")
	fmt.Println(strings.Repeat("-", 72))
	leverCaps := []float64{15, 10, 8, 6, 4, 3}
	margins := []float64{0.35, 0.25, 0.15, 0.10}
	for _, lc := range leverCaps {
		for _, mp := range margins {
			full := simulate(bestTrades, lc, mp)
			oos := simulate(bestOOS, lc, mp)
			verdict := "✗"
			if full.dd <= 0.30 && oos.dd <= 0.30 && full.pf >= 1.1 && oos.pf >= 1.1 {
				verdict = "✓可扛"
			} else if full.dd <= 0.40 && full.pf >= 1.1 {
				verdict = "△偏险"
			}
			fmt.Printf("%-8.0fx %-9.0f%% %8.3f %8.1f%% %8.3f %8.1f%% %s\n",
				lc, mp*100, full.pf, full.dd*100, oos.pf, oos.dd*100, verdict)
		}
	}
}

func simulate(trades []Trade, leverCap, marginPct float64) Metric {
	if len(trades) == 0 {
		return Metric{0, 0, 0}
	}
	sort.Slice(trades, func(a, b int) bool { return trades[a].EntryTs < trades[b].EntryTs })

	equity := startEquity
	peak := equity
	maxDD := 0.0
	var ws, ls float64
	win, loss := 0, 0

	type OpenPos struct {
		exitTs   int64
		notional float64
		movePct  float64
	}
	var open []OpenPos

	settle := func(pnl float64) {
		equity += pnl
		if pnl > 0 {
			ws += pnl
			win++
		} else {
			ls += -pnl
			loss++
		}
		if equity > peak {
			peak = equity
		}
		if peak > 0 {
			dd := (peak - equity) / peak
			if dd > maxDD {
				maxDD = dd
			}
		}
	}

	for _, t := range trades {
		// 1. 结算已到期的持仓 (exitTs <= 当前entryTs)
		remaining := open[:0]
		for _, o := range open {
			if o.exitTs <= t.EntryTs {
				settle(o.notional*o.movePct/100.0 - o.notional*feeRate*2)
			} else {
				remaining = append(remaining, o)
			}
		}
		open = remaining
		// 2. 有仓位就开 (入场时权益只含已平仓单)
		if len(open) < maxPos {
			lever := calcDynamicLeverage(equity, len(open), leverCap)
			margin := min(equity*marginPct*(score/0.5)*balFactor(equity), equity/float64(maxPos)*0.95)
			if margin < 1.5 {
				margin = 1.5
			}
			notional := margin * lever
			open = append(open, OpenPos{t.ExitTs, notional, t.MovePct})
		}
	}
	// 3. 结束时结算剩余持仓
	for _, o := range open {
		settle(o.notional*o.movePct/100.0 - o.notional*feeRate*2)
	}

	pf := 0.0
	if ls > 0 {
		pf = ws / ls
	}
	winRate := 0.0
	if win+loss > 0 {
		winRate = float64(win) / float64(win+loss) * 100
	}
	return Metric{pf, maxDD, winRate}
}

func calcDynamicLeverage(balance float64, openPos int, leverCap float64) float64 {
	base := 15.0
	balFactor := 1.0
	if balance < 3 {
		balFactor = 0.6
	} else if balance < 30 {
		balFactor = 0.8
	} else if balance >= 200 {
		balFactor = 1.2
	}
	sigFactor := 0.5 + score*1.0
	posFactor := 1.0 - float64(openPos)*0.1
	if posFactor < 0.5 {
		posFactor = 0.5
	}
	lever := base * balFactor * sigFactor * posFactor
	if lever > leverCap {
		lever = leverCap
	}
	if lever < 2 {
		lever = 2
	}
	return lever
}

func balFactor(equity float64) float64 {
	if equity < 10 {
		return 0.8
	}
	if equity > 50 {
		return 1.2
	}
	return 1.0
}

func min(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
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

func runMR(ind *Indicators, sym string, p Params) []Trade {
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
		slPct    float64 // 入场时锁定的SL/TP
		tpPct    float64
	}
	var pos *Pos
	var tr []Trade
	for i := 20; i < n; i++ {
		if pos != nil {
			if ind.atrP[i] <= 0 {
				continue
			}
			if pos.dir == "buy" {
				if c[i].L <= pos.entry*(1.0-pos.slPct/100.0) {
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, -pos.slPct, "SL"})
					pos = nil
					continue
				}
				if c[i].H >= pos.entry*(1.0+pos.tpPct/100.0) {
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pos.tpPct, "TP"})
					pos = nil
					continue
				}
			} else {
				if c[i].H >= pos.entry*(1.0+pos.slPct/100.0) {
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, -pos.slPct, "SL"})
					pos = nil
					continue
				}
				if c[i].L <= pos.entry*(1.0-pos.tpPct/100.0) {
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pos.tpPct, "TP"})
					pos = nil
					continue
				}
			}
			if p.MaxHold > 0 && (i-pos.entryIdx)*5 > p.MaxHold {
				var move float64
				if pos.dir == "buy" {
					move = (c[i].C/pos.entry - 1.0) * 100.0
				} else {
					move = (1.0 - c[i].C/pos.entry) * 100.0
				}
				tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, move, "TIME"})
				pos = nil
				continue
			}
			continue
		}
		if ind.ema20[i] <= 0 || ind.atrP[i] <= 0 {
			continue
		}
		dev := (c[i].C - ind.ema20[i]) / ind.ema20[i] * 100
		rsiV := ind.rsi[i]

		buyOK := dev < -p.Dev*ind.atrP[i] && rsiV < float64(p.RsiL)
		sellOK := dev > p.Dev*ind.atrP[i] && rsiV > float64(p.RsiS)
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
			slPct := clamp(p.SlLongMult*ind.atrP[i], p.SlFloor, p.SlCap)
			tpPct := clamp(p.TpMult*ind.atrP[i], p.TpFloor, p.TpCap)
			pos = &Pos{"buy", c[i].C, i, c[i].Ts, slPct, tpPct}
		} else if sellOK {
			slPct := clamp(p.SlShortMult*ind.atrP[i], p.SlFloor, p.SlCap)
			tpPct := clamp(p.TpMult*ind.atrP[i], p.TpFloor, p.TpCap)
			pos = &Pos{"sell", c[i].C, i, c[i].Ts, slPct, tpPct}
		}
	}
	return tr
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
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
