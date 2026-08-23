package main

// 多空阈值再平衡: 做多信号太稀缺(RSI<20太严), 做空信号太泛滥(RSI>55太松)
// 方向: 放松做多(devL↓/rsiL↑) + 收紧做空(devS↑/rsiS↑), 看净PF和OOS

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
	MovePct float64
}

type Indicators struct {
	candles []Candle
	ema20   []float64
	rsi     []float64
	atrP    []float64
	regimes []string
}

type Case struct {
	Name  string
	DevL  float64
	RsiL  int
	DevS  float64
	RsiS  int
}

const (
	tpMult  = 5.0
	tpCap   = 8.0
	tpFloor = 1.5
	slFloor = 3.0
	slCap   = 12.0
	longSl  = 12.0
	shortSl = 8.0
	hold    = 60
)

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

	var gStart int64 = 1 << 62
	for _, cd := range coins {
		for _, c := range cd.ind.candles {
			if c.Ts < gStart {
				gStart = c.Ts
			}
		}
	}
	cutoff := gStart + 40*86400000

	cases := []Case{
		{"基线 多2.5/20 空2.5/55", 2.5, 20, 2.5, 55},
		{"多2.0/20 空2.5/55", 2.0, 20, 2.5, 55},
		{"多2.0/25 空2.5/55", 2.0, 25, 2.5, 55},
		{"多2.0/25 空3.0/60", 2.0, 25, 3.0, 60},
		{"多2.0/25 空3.0/65", 2.0, 25, 3.0, 65},
		{"多2.0/30 空3.0/60", 2.0, 30, 3.0, 60},
		{"多2.0/30 空3.0/65", 2.0, 30, 3.0, 65},
		{"多2.5/25 空3.0/60", 2.5, 25, 3.0, 60},
		{"多2.5/25 空3.0/65", 2.5, 25, 3.0, 65},
		{"多2.5/30 空3.0/65", 2.5, 30, 3.0, 65},
		{"多2.0/30 空3.5/65", 2.0, 30, 3.5, 65},
		{"只做多 2.0/30", 2.0, 30, 999, 999},
	}

	fmt.Printf("=== 多空阈值再平衡 (%d币, maker费0.04%%双边) ===\n", len(coins))
	fmt.Printf("TP=5xATR cap8 floor1.5 | SL多12空8 | 60min | regime挡逆势\n\n")
	fmt.Printf("%-24s %8s %8s %8s %7s %7s %7s\n",
		"配置", "毛PF", "净PF", "OOS净PF", "胜率", "多笔数", "空笔数")
	fmt.Println(strings.Repeat("-", 70))

	for _, cs := range cases {
		var fullTrades, oosTrades []Trade
		for _, cd := range coins {
			tr := runMR(cd.ind, cd.sym, cs)
			for _, t := range tr {
				if t.EntryTs < cutoff {
					fullTrades = append(fullTrades, t)
				} else {
					oosTrades = append(oosTrades, t)
				}
			}
		}
		all := append(append([]Trade{}, fullTrades...), oosTrades...)

		nL, nS := 0, 0
		for _, t := range all {
			if t.Dir == "buy" {
				nL++
			} else {
				nS++
			}
		}
		grossPF, _ := netStats(all, 0)
		netPF, netWR := netStats(all, 0.04)
		oosNetPF, _ := netStats(oosTrades, 0.04)

		fmt.Printf("%-24s %8.3f %8.3f %8.3f %6.1f%% %7d %7d\n",
			cs.Name, grossPF, netPF, oosNetPF, netWR*100, nL, nS)
	}
	fmt.Println("\n注: 只做多那行 RsiS=999 即关闭做空; 净PF扣maker费0.04%%双边")
}

func ratio(w, l float64) float64 {
	if l <= 0 {
		if w > 0 {
			return 99.0
		}
		return 0
	}
	return w / l
}

func netStats(trades []Trade, feePct float64) (pf, winRate float64) {
	var w, l float64
	win, loss := 0, 0
	for _, t := range trades {
		net := t.MovePct - feePct
		if net > 0 {
			w += net
			win++
		} else {
			l += -net
			loss++
		}
	}
	pf = ratio(w, l)
	if win+loss > 0 {
		winRate = float64(win) / float64(win+loss)
	}
	return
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

func runMR(ind *Indicators, sym string, cs Case) []Trade {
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
		slPct    float64
		tpPct    float64
	}
	var pos *Pos
	var tr []Trade
	for i := 20; i < n; i++ {
		if pos != nil {
			if pos.dir == "buy" {
				if c[i].L <= pos.entry*(1.0-pos.slPct/100.0) {
					tr = append(tr, Trade{sym, "buy", pos.entryTs, c[i].Ts, -pos.slPct})
					pos = nil
					continue
				}
				if c[i].H >= pos.entry*(1.0+pos.tpPct/100.0) {
					tr = append(tr, Trade{sym, "buy", pos.entryTs, c[i].Ts, pos.tpPct})
					pos = nil
					continue
				}
			} else {
				if c[i].H >= pos.entry*(1.0+pos.slPct/100.0) {
					tr = append(tr, Trade{sym, "sell", pos.entryTs, c[i].Ts, -pos.slPct})
					pos = nil
					continue
				}
				if c[i].L <= pos.entry*(1.0-pos.tpPct/100.0) {
					tr = append(tr, Trade{sym, "sell", pos.entryTs, c[i].Ts, pos.tpPct})
					pos = nil
					continue
				}
			}
			if (i-pos.entryIdx)*5 > hold {
				var move float64
				if pos.dir == "buy" {
					move = (c[i].C/pos.entry - 1.0) * 100.0
				} else {
					move = (1.0 - c[i].C/pos.entry) * 100.0
				}
				tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, move})
				pos = nil
				continue
			}
			continue
		}
		if ind.ema20[i] <= 0 || ind.atrP[i] <= 0 {
			continue
		}
		dv := (c[i].C - ind.ema20[i]) / ind.ema20[i] * 100
		rsiV := ind.rsi[i]

		buyOK := cs.DevL < 900 && dv < -cs.DevL*ind.atrP[i] && rsiV < float64(cs.RsiL)
		sellOK := cs.DevS < 900 && dv > cs.DevS*ind.atrP[i] && rsiV > float64(cs.RsiS)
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
			slPct := clamp(longSl*ind.atrP[i], slFloor, slCap)
			tpPct := clamp(tpMult*ind.atrP[i], tpFloor, tpCap)
			pos = &Pos{"buy", c[i].C, i, c[i].Ts, slPct, tpPct}
		} else if sellOK {
			slPct := clamp(shortSl*ind.atrP[i], slFloor, slCap)
			tpPct := clamp(tpMult*ind.atrP[i], tpFloor, tpCap)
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

var _ = sort.Strings
