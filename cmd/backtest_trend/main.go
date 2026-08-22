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

var TOP20 = map[string]bool{
	"F-USDT-SWAP": true, "COST-USDT-SWAP": true, "CGNX-USDT-SWAP": true,
	"AIXBT-USDT-SWAP": true, "CSCO-USDT-SWAP": true, "AXS-USDT-SWAP": true,
	"CRV-USDT-SWAP": true, "CFX-USDT-SWAP": true, "SUI-USDT-SWAP": true,
	"EWZ-USDT-SWAP": true, "HBAR-USDT-SWAP": true, "BOT-USDT-SWAP": true,
	"XRP-USDT-SWAP": true, "BX-USDT-SWAP": true, "AR-USDT-SWAP": true,
	"BRETT-USDT-SWAP": true, "DKNG-USDT-SWAP": true, "A-USDT-SWAP": true,
	"GME-USDT-SWAP": true, "DOOD-USDT-SWAP": true,
}

func main() {
	cache := loadCache()
	syms := make([]string, 0)
	for s := range cache {
		if TOP20[s] {
			syms = append(syms, s)
		}
	}
	sort.Strings(syms)

	var gStart int64 = 1<<62
	for _, c := range cache {
		if len(c) > 0 && c[0].Ts < gStart {
			gStart = c[0].Ts
		}
	}
	cutoff := gStart + 40*86400000

	// Test different TP cap values
	for _, tpCap := range []float64{4, 6, 8, 10, 12} {
		allTrades := []Trade{}
		totalLong, totalShort := 0, 0

		for _, sym := range syms {
			c := cache[sym]
			test := filtTs(c, cutoff, 1<<62)
			if len(test) < 500 {
				continue
			}
			trades := runMR(test, 2.5, 2.5, 12, 8, 7, 15, 60, 30, 5, tpCap)
			for _, t := range trades {
				if t.Dir == "buy" {
					totalLong++
				} else {
					totalShort++
				}
				allTrades = append(allTrades, t)
			}
		}

		// Calculate PF
		ws, ls := 0.0, 0.0
		for _, t := range allTrades {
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
		daily := float64(len(allTrades)) / 20.0

		fmt.Printf("TPcap=%.0f: 总交易=%d 日均=%.0f PF=%.3f (多=%d 空=%d)\n",
					tpCap, len(allTrades), daily, pf, totalLong, totalShort)
	}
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

func runMR(c []Candle, devL, devS, slL, slS, tpM float64, rsiL, rsiS, maxH int, atrMax, tpCap float64) []Trade {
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
		dir   string
		entry float64
		ts    int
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
					pnl = (c[i].C/pos.entry - 1.0) * 100.0
				} else {
					pnl = (1.0 - c[i].C/pos.entry) * 100.0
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

		if dev < -devL*atrP[i] && rsiV < float64(rsiL) {
			pos = &Pos{dir: "buy", entry: c[i].C, ts: i}
		} else if dev > devS*atrP[i] && rsiV > float64(rsiS) {
			pos = &Pos{dir: "sell", entry: c[i].C, ts: i}
		}
	}
	return tr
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

func loadCache() map[string][]Candle {
	cache := make(map[string][]Candle)
	f, _ := os.Open("scripts/.cache_5m_60d.json")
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
		if TOP20[sym] {
			n := len(d.Ts)
			cs := make([]Candle, n)
			for i := 0; i < n; i++ {
				cs[i] = Candle{Ts: d.Ts[i], O: d.Open[i], H: d.High[i], L: d.Low[i], C: d.Close[i]}
			}
			cache[sym] = cs
		}
	}
	return cache
}
