package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
)

type Candle struct{ Ts int64; O, H, L, C float64 }
type Trade struct{ Dir string; Entry float64; PnLPct float64 }

func main() {
	// OKX 官方分类: instCategory=1 加密货币, 3 美股代币, 4 大宗商品, '' 指数
	okx := loadInstruments("C:/Users/YOULI/AppData/Local/Temp/okx_swap.json")
	cache5m := loadCache("scripts/.cache_5m_60d.json")

	minTrades := 5 // 门槛已取消(用户要求): 只排除完全无交易的币

	// 只跑 config.json 白名单(190币 PF>=1.4), 对齐实盘扫描池
	whitelist := loadWhitelist("config.json")

	syms := make([]string, 0)
	for s := range cache5m {
		if len(cache5m[s]) < 500 {
			continue
		}
		cat := okx[s]
		if cat != "1" { // 只保留纯加密货币
			continue
		}
		if !whitelist[s] { // 只跑白名单内币
			continue
		}
		syms = append(syms, s)
	}
	sort.Strings(syms)

	fmt.Printf("=== MR回测 + 1H Regime过滤 + 白名单190币(对齐实盘参数 dev2.5/RSI15·60) ===\n")
	fmt.Printf("Cache总币: %d, 白名单内币(>=500bars): %d, 最小信号量门槛: %d笔\n\n", len(cache5m), len(syms), minTrades)

	var gStart int64 = 1 << 62
	for _, c := range cache5m {
		if len(c) > 0 && c[0].Ts < gStart {
			gStart = c[0].Ts
		}
	}
	cutoff := gStart + 40*86400000

	type CoinInfo struct {
		sym    string
		pf     float64
		n      int
		daily  float64
	}
	var coins []CoinInfo
	var oosAll []Trade

	cache1h := loadCache1HFrom5M(cache5m)

	for _, sym := range syms {
		c := cache5m[sym]
		oos := filtTs(c, cutoff, 1<<62)
		if len(oos) < 500 {
			continue
		}
		var regimes []string
		if cReg, ok := cache1h[sym]; ok && len(cReg) >= 50 {
			regimes = computeRegimes(cReg, oos)
		}
		trades := runMR(oos, 2.5, 2.5, 12, 8, 7, 15, 60, 30, 5, 8, regimes)
		if len(trades) < minTrades {
			continue
		}
		ws, ls := 0.0, 0.0
		for _, t := range trades {
			if t.PnLPct > 0 {
				ws += t.PnLPct
			} else {
				ls += -t.PnLPct
			}
		}
		pf := 0.0
		if ls > 0 {
			pf = ws / ls
		}
		coins = append(coins, CoinInfo{sym, pf, len(trades), float64(len(trades)) / 20.0})
		oosAll = append(oosAll, trades...)
	}

	sort.Slice(coins, func(i, j int) bool { return coins[i].pf > coins[j].pf })

	ws, ls := 0.0, 0.0
	for _, t := range oosAll {
		if t.PnLPct > 0 {
			ws += t.PnLPct
		} else {
			ls += -t.PnLPct
		}
	}
	totalPF := 0.0
	if ls > 0 {
		totalPF = ws / ls
	}
	totalDaily := float64(len(oosAll)) / 20.0
	fmt.Printf("Overall: %d coins OOS=%d trades daily%.0f PF=%.3f\n\n", len(coins), len(oosAll), totalDaily, totalPF)

	pass14, pass15, pass16 := 0, 0, 0
	for _, c := range coins {
		if c.pf >= 1.4 {
			pass14++
		}
		if c.pf >= 1.5 {
			pass15++
		}
		if c.pf >= 1.6 {
			pass16++
		}
	}
	fmt.Printf("PF>=1.4: %d  PF>=1.5: %d  PF>=1.6: %d\n\n", pass14, pass15, pass16)

	limit := 80
	if len(coins) < limit {
		limit = len(coins)
	}
	for i := 0; i < limit; i++ {
		c := coins[i]
		marker := ""
		if c.pf >= 1.5 {
			marker = "OK"
		} else if c.pf >= 1.4 {
			marker = "WARN"
		} else if c.pf >= 1.2 {
			marker = "LOW"
		} else {
			marker = "BAD"
		}
		fmt.Printf("%2d. %-22s PF=%.3f %3d trades(%.0f/day) %s\n", i+1, c.sym, c.pf, c.n, c.daily, marker)
	}
	fmt.Println()

	var pf14Crypto []string
	for _, c := range coins {
		if c.pf >= 1.4 {
			pf14Crypto = append(pf14Crypto, c.sym)
		}
	}
	f, _ := os.Create("scripts/pf14_nofilter_crypto.json")
	defer f.Close()
	json.NewEncoder(f).Encode(pf14Crypto)
	fmt.Printf("PF>=1.4 crypto-only saved to scripts/pf14_nofilter_crypto.json (%d coins)\n", len(pf14Crypto))
}

func runMR(c []Candle, devL, devS, slL, slS, tpM float64, rsiL, rsiS, maxH int, atrMax, tpCap float64, regimes []string) []Trade {
	n := len(c)
	c = c[:n-1]
	n = len(c)
	if n < 30 {
		return nil
	}
	cls := closes(c)
	atrP := atrPct(c, 14)
	ema20 := ema(cls, 20)
	rsi := rsiF(cls, 14)
	type Pos struct {
		dir string
		entry float64
		ts   int
	}
	var pos *Pos
	var tr []Trade
	for i := 20; i < n; i++ {
		if pos != nil {
			if atrP[i] <= 0 {
				continue
			}
			sl := slL * atrP[i]
			if sl < 3 {
				sl = 3
			}
			tp := tpM * atrP[i]
			if tp < 2 {
				tp = 2
			}
			if tp > tpCap {
				tp = tpCap
			}
			pnl := 0.0
			if pos.dir == "buy" {
				if c[i].L <= pos.entry*(1.0-sl/100.0) {
					pnl = -sl*12.0 - 0.04
					tr = append(tr, Trade{"buy", pos.entry, pnl})
					pos = nil
					continue
				}
				if c[i].H >= pos.entry*(1.0+tp/100.0) {
					pnl = tp*12.0 - 0.04
					tr = append(tr, Trade{"buy", pos.entry, pnl})
					pos = nil
					continue
				}
			} else {
				if c[i].H >= pos.entry*(1.0+sl/100.0) {
					pnl = -sl*12.0 - 0.04
					tr = append(tr, Trade{"sell", pos.entry, pnl})
					pos = nil
					continue
				}
				if c[i].L <= pos.entry*(1.0-tp/100.0) {
					pnl = tp*12.0 - 0.04
					tr = append(tr, Trade{"sell", pos.entry, pnl})
					pos = nil
					continue
				}
			}
			if maxH > 0 && float64(i-pos.ts)*5 > float64(maxH) {
				if pos.dir == "buy" {
					pnl = (c[i].C/pos.entry - 1.0) * 100.0 * 12.0
				} else {
					pnl = (1.0 - c[i].C/pos.entry) * 100.0 * 12.0
				}
				tr = append(tr, Trade{pos.dir, pos.entry, pnl})
				pos = nil
				continue
			}
			continue
		}
		if ema20[i] <= 0 || atrP[i] <= 0 {
			continue
		}
		if atrMax > 0 && atrP[i] > atrMax {
			continue
		}
		dev := (c[i].C - ema20[i]) / ema20[i] * 100
		rsiV := rsi[i]

		buyOK := dev < -devL*atrP[i] && rsiV < float64(rsiL)
		sellOK := dev > devS*atrP[i] && rsiV > float64(rsiS)

		if len(regimes) > i {
			r := regimes[i]
			if r == "bear" && buyOK {
				buyOK = false
			}
			if r == "bull" && sellOK {
				sellOK = false
			}
		}

		if buyOK {
			pos = &Pos{dir: "buy", entry: c[i].C, ts: i}
		} else if sellOK {
			pos = &Pos{dir: "sell", entry: c[i].C, ts: i}
		}
	}
	return tr
}

func filtTs(c []Candle, s, e int64) []Candle {
	var r []Candle
	for _, k := range c {
		if k.Ts >= s && k.Ts < e {
			r = append(r, k)
		}
	}
	return r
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
func loadInstruments(path string) map[string]string {
	m := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		fmt.Printf("WARN: cannot open %s: %v\n", path, err)
		return m
	}
	defer f.Close()
	var raw struct {
		Data []struct {
			InstId        string `json:"instId"`
			InstCategory  string `json:"instCategory"`
		} `json:"data"`
	}
	json.NewDecoder(f).Decode(&raw)
	for _, e := range raw.Data {
		m[e.InstId] = e.InstCategory
	}
	return m
}

func loadWhitelist(path string) map[string]bool {
	m := make(map[string]bool)
	f, err := os.Open(path)
	if err != nil {
		fmt.Printf("WARN: cannot open %s: %v\n", path, err)
		return m
	}
	defer f.Close()
	var raw struct {
		Symbols []string `json:"symbols"`
	}
	if err := json.NewDecoder(f).Decode(&raw); err != nil {
		fmt.Printf("WARN: decode %s failed: %v\n", path, err)
		return m
	}
	for _, s := range raw.Symbols {
		m[s] = true
	}
	return m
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

func computeRegimes(cReg []Candle, c5m []Candle) []string {
	n5m := len(c5m)
	regimes := make([]string, n5m)
	cls := closes(cReg)
	ema20 := ema(cls, 20)
	ema50 := ema(cls, 50)
	var adxSeries []float64
	var pdiSeries []float64
	var mdiSeries []float64
	for i := 14; i < len(cReg); i++ {
		adx, pdi, mdi := calcADX(cReg, i, 14)
		adxSeries = append(adxSeries, adx)
		pdiSeries = append(pdiSeries, pdi)
		mdiSeries = append(mdiSeries, mdi)
	}
	for i := 0; i < n5m; i++ {
		ts5m := c5m[i].Ts
		regIdx := findRegIdx(cReg, ts5m)
		if regIdx < 14 || regIdx-14 >= len(adxSeries) || regIdx < 0 {
			regimes[i] = "range"
			continue
		}
		adx := adxSeries[regIdx-14]
		pdi := pdiSeries[regIdx-14]
		mdi := mdiSeries[regIdx-14]
		e20 := ema20[regIdx]
		e50 := ema50[regIdx]

		// 对齐引擎 regime.go:113-125 (AdxMin=25)
		if adx > 25 {
			if pdi > mdi {
				regimes[i] = "bull"
			} else {
				regimes[i] = "bear"
			}
		} else if adx > 20 && e20 > 0 && e50 > 0 {
			trend := (e20 - e50) / e50 * 100
			if trend > 0 {
				regimes[i] = "bull"
			} else {
				regimes[i] = "bear"
			}
		} else {
			regimes[i] = "range"
		}
	}
	return regimes
}

// findRegIdx 返回「在 ts5m 之前已经收盘」的最后一根 regime K线索引。
// [未来函数修复] 1H K线的 Ts 是收盘时间; 若取 Ts>=ts5m 那根, 该K线在 ts5m 时刻
// 尚未形成(最多偷看未来55分钟数据)。必须取 Ts < ts5m 的最后一根(已收盘)。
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
	dx := math.Abs(pdi-mdi) / (pdi+mdi) * 100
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
