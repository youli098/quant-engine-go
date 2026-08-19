package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
)

const feePerTrade = 0.02

type Candle struct {
	Ts    int64
	Open  float64
	High  float64
	Low   float64
	Close float64
}

type Trade struct {
	Symbol    string
	Direction string
	Entry     float64
	Exit      float64
	EntryTs   int64
	ExitTs    int64
	PnLPct    float64
	Reason    string
}

type Cfg struct {
	Name            string
	EMAFast         int
	EMASlow         int
	ScorerGate      float64
	SL              float64
	TP              float64
	MaxHoldMin      float64
	MinHoldMin      float64
	MaxPos          int
	WPnl, WDd, Wick, WTime float64
	DdThresholdLong  float64
	DdThresholdShort float64
	UseATR          bool
	SlAtrMult       float64
	TpAtrMult       float64
}

func main() {
	cache := loadCache()
	fmt.Printf("loaded %d coins\n", len(cache))

	syms := make([]string, 0, len(cache))
	for s := range cache {
		syms = append(syms, s)
	}
	sort.Strings(syms)

	base := Cfg{
		Name:            "FIXED_2_3",
		EMAFast:         10,
		EMASlow:         20,
		ScorerGate:      40,
		SL:              2.0,
		TP:              3.0,
		MaxHoldMin:      60,
		MinHoldMin:      5,
		MaxPos:          5,
		WPnl:            25,
		WDd:             25,
		Wick:            20,
		WTime:           15,
		DdThresholdLong:  1.0,
		DdThresholdShort: 3.0,
	}

	fmt.Println("\n========================================")
	fmt.Println("ATR vs FIXED SL/TP COMPARISON (157 coins, 60d)")
	fmt.Println("========================================")

	var allFixed []Trade
	for _, sym := range syms {
		c5m := cache[sym]
		if len(c5m) < 3500 { continue }
		allFixed = append(allFixed, runStrat(sym, c5m, base)...)
	}
	reportFull(allFixed, "FIXED_2_3", "FIXED")

	atrSl := []float64{4, 6, 8, 10, 12}
	atrTp := []float64{5, 7, 9, 11, 15}

	fmt.Println("\n--- ATR Adaptive Scan ---")
	fmt.Println("SLx  TPx  PF    Win%  DD%   Daily  WF1   WF2   WF3   OOS")
	for _, slM := range atrSl {
		for _, tpM := range atrTp {
			cfg := base
			cfg.UseATR = true
			cfg.SlAtrMult = slM
			cfg.TpAtrMult = tpM

			var all []Trade
			for _, sym := range syms {
				c5m := cache[sym]
				if len(c5m) < 3500 { continue }
				all = append(all, runStrat(sym, c5m, cfg)...)
			}
			pf, win, dd, daily, wf1, wf2, wf3, oos := quickStats(all)
			fmt.Printf("%-4.0f %-4.0f %-5.2f %-5.1f %-5.1f %-6.1f %-5.2f %-5.2f %-5.2f %-5.2f\n",
				slM, tpM, pf, win, dd, daily, wf1, wf2, wf3, oos)
		}
	}
}

func runStrat(sym string, c5m []Candle, cfg Cfg) []Trade {
	var trades []Trade
	var pos *Trade
	var peakPnl float64

	if len(c5m) > 0 {
		c5m = c5m[:len(c5m)-1]
	}

	c15m := agg15m(c5m)
	c15mCl := closesFrom(c15m)
	ema15F := emaSeries(c15mCl, cfg.EMAFast)
	ema15S := emaSeries(c15mCl, cfg.EMASlow)

	c5mCl := closesFrom(c5m)
	ema5F := emaSeries(c5mCl, cfg.EMAFast)
	ema5S := emaSeries(c5mCl, cfg.EMASlow)

	// Pre-compute ATR series if needed
	var atrSeq []float64
	if cfg.UseATR {
		atrSeq = calcATREfficient(highs(c5m), lows(c5m), c5mCl, 14)
	}

	for i := cfg.EMASlow; i < len(c5m); i++ {
		if pos != nil {
			reason := exitCheck(c5m, i, pos, &peakPnl, cfg, atrSeq, i)
			if reason != "" {
				pos.ExitTs = c5m[i].Ts
				pos.Reason = reason
				trades = append(trades, *pos)
				pos = nil
				peakPnl = 0
			}
			if pos != nil && float64(c5m[i].Ts-pos.EntryTs)/60000.0 > cfg.MaxHoldMin {
				pos.Exit = c5m[i].Close
				if pos.Direction == "buy" {
					pos.PnLPct = (pos.Exit/pos.Entry-1)*100 - feePerTrade*2
				} else {
					pos.PnLPct = (1-pos.Exit/pos.Entry)*100 - feePerTrade*2
				}
				pos.ExitTs = c5m[i].Ts
				pos.Reason = "Timeout"
				trades = append(trades, *pos)
				pos = nil
				peakPnl = 0
			}
			continue
		}

		m15 := find15mIdx(c15m, c5m[i].Ts)
		trendUp := false
		trendDn := false
		if m15 >= cfg.EMASlow {
			trendUp = ema15F[m15] > ema15S[m15]
			trendDn = ema15F[m15] < ema15S[m15]
		}

		bull := ema5F[i] > ema5S[i] && ema5F[i-1] <= ema5S[i-1]
		bear := ema5F[i] < ema5S[i] && ema5F[i-1] >= ema5S[i-1]

		if bull && trendUp {
			pos = &Trade{Symbol: sym, Direction: "buy", Entry: c5m[i].Close, EntryTs: c5m[i].Ts}
			peakPnl = 0
		} else if bear && trendDn {
			pos = &Trade{Symbol: sym, Direction: "sell", Entry: c5m[i].Close, EntryTs: c5m[i].Ts}
			peakPnl = 0
		}
	}
	return trades
}

func exitCheck(c5m []Candle, i int, pos *Trade, peakPnl *float64, cfg Cfg, atrSeq []float64, atrIdx int) string {
	elapsed := float64(c5m[i].Ts-pos.EntryTs) / 60000.0
	if elapsed > cfg.MaxHoldMin {
		return "Timeout"
	}

	px := c5m[i].Close
	var pnlPct float64
	if pos.Direction == "buy" {
		pnlPct = (px/pos.Entry - 1) * 100
	} else {
		pnlPct = (1 - px/pos.Entry) * 100
	}

	// Determine SL/TP
	sl := cfg.SL
	tp := cfg.TP
	if cfg.UseATR && atrIdx >= 0 && atrIdx < len(atrSeq) && atrSeq[atrIdx] > 0 && pos.Entry > 0 {
		atrPct := atrSeq[atrIdx] / pos.Entry * 100
		if atrPct > 0.1 {
			sl = atrPct * cfg.SlAtrMult
			tp = atrPct * cfg.TpAtrMult
			if sl < 1.0 { sl = 1.0 }
			if tp < 1.0 { tp = 1.0 }
			if sl > 15.0 { sl = 15.0 }
			if tp > 20.0 { tp = 20.0 }
		}
	}

	if pos.Direction == "buy" {
		if c5m[i].Low <= pos.Entry*(1-sl/100) {
			pos.Exit = pos.Entry * (1 - sl/100)
			pos.PnLPct = -sl - feePerTrade*2
			return fmt.Sprintf("SL(%.1f%%)", sl)
		}
		if tp > 0 && c5m[i].High >= pos.Entry*(1+tp/100) {
			pos.Exit = pos.Entry * (1 + tp/100)
			pos.PnLPct = tp - feePerTrade*2
			return fmt.Sprintf("TP(%.1f%%)", tp)
		}
	} else {
		if c5m[i].High >= pos.Entry*(1+sl/100) {
			pos.Exit = pos.Entry * (1 + sl/100)
			pos.PnLPct = -sl - feePerTrade*2
			return fmt.Sprintf("SL(%.1f%%)", sl)
		}
		if tp > 0 && c5m[i].Low <= pos.Entry*(1-tp/100) {
			pos.Exit = pos.Entry * (1 - tp/100)
			pos.PnLPct = tp - feePerTrade*2
			return fmt.Sprintf("TP(%.1f%%)", tp)
		}
	}

	if pnlPct > 0.3 && elapsed >= cfg.MinHoldMin {
		if pnlPct > *peakPnl {
			*peakPnl = pnlPct
		}
		dd := *peakPnl - pnlPct

		pnlTerm := math.Min(pnlPct, 3.0) / 3.0 * cfg.WPnl
		ddTerm := math.Min(dd/100, 1.0) * cfg.WDd

		ddTh := cfg.DdThresholdLong
		if pos.Direction == "sell" {
			ddTh = cfg.DdThresholdShort
		}
		if *peakPnl >= ddTh {
			r := 0.50 - *peakPnl*0.05
			if r < 0.10 {
				r = 0.10
			}
			if dd/100 > r {
				pos.Exit = px
				pos.PnLPct = pnlPct - feePerTrade*2
				return fmt.Sprintf("DD:%.1f%%->%.1f%%", *peakPnl, pnlPct)
			}
		}

		var wickTerm float64
		body := math.Abs(c5m[i].Close - c5m[i].Open)
		if body > 0 {
			if pos.Direction == "buy" {
				uw := c5m[i].High - math.Max(c5m[i].Close, c5m[i].Open)
				if uw/body > 0.6 {
					wickTerm = cfg.Wick
				}
			} else {
				lw := math.Min(c5m[i].Close, c5m[i].Open) - c5m[i].Low
				if lw/body > 0.6 {
					wickTerm = cfg.Wick
				}
			}
		}

		timeTerm := math.Min(elapsed/cfg.MaxHoldMin, 1.0) * cfg.WTime
		score := pnlTerm + ddTerm + wickTerm + timeTerm

		if score > cfg.ScorerGate {
			pos.Exit = px
			pos.PnLPct = pnlPct - feePerTrade*2
			return fmt.Sprintf("Scorer(%.0f)", score)
		}
	}

	return ""
}

func quickStats(trades []Trade) (pf, win, dd, daily, wf1, wf2, wf3, oos float64) {
	if len(trades) < 5 { return 0,0,0,0,0,0,0,0 }
	v := applyPL(trades, 5)
	if len(v) < 5 { return 0,0,0,0,0,0,0,0 }
	sort.Slice(v, func(i, j int) bool { return v[i].EntryTs < v[j].EntryTs })

	ws, ls, wins := 0.0, 0.0, 0
	for _, t := range v {
		if t.PnLPct > 0 { ws += t.PnLPct; wins++ } else { ls += -t.PnLPct }
	}
	if ls > 0 { pf = ws / ls }
	win = float64(wins) / float64(len(v)) * 100

	// DD
	eq, peak := 100.0, 100.0
	capPer := 100.0 / 5.0
	type Ev struct{ Ts int64; Type string; PnL float64 }
	var evs []Ev
	for _, t := range v {
		evs = append(evs, Ev{t.EntryTs, "entry", 0})
		evs = append(evs, Ev{t.ExitTs, "exit", t.PnLPct * capPer / 100.0})
	}
	sort.Slice(evs, func(i, j int) bool {
		if evs[i].Ts == evs[j].Ts { return evs[i].Type == "exit" }
		return evs[i].Ts < evs[j].Ts
	})
	ac := 0
	for _, e := range evs {
		if e.Type == "entry" { ac++ } else { eq += e.PnL; ac-- }
		if eq > peak { peak = eq }
		if d := peak - eq; d > dd { dd = d }
	}

	// Daily
	fDay := v[0].EntryTs / 86400000
	lDay := v[len(v)-1].EntryTs / 86400000
	nDays := lDay - fDay + 1
	if nDays < 1 { nDays = 1 }
	daily = float64(len(v)) / float64(nDays)

	// WF
	lo, hi := v[0].EntryTs, v[len(v)-1].EntryTs
	e1 := lo + (hi-lo)/3
	e2 := lo + 2*(hi-lo)/3
	segs := [3][]Trade{}
	for _, t := range v {
		if t.EntryTs < e1 {
			segs[0] = append(segs[0], t)
		} else if t.EntryTs < e2 {
			segs[1] = append(segs[1], t)
		} else {
			segs[2] = append(segs[2], t)
		}
	}
	wf := []float64{0,0,0}
	for i, seg := range segs {
		if len(seg) < 5 { continue }
		wsl, lsl := 0.0, 0.0
		for _, t := range seg {
			if t.PnLPct > 0 { wsl += t.PnLPct } else { lsl += -t.PnLPct }
		}
		if lsl > 0 { wf[i] = wsl / lsl }
	}
	wf1, wf2, wf3 = wf[0], wf[1], wf[2]

	// OOS
	rng := v[len(v)-1].EntryTs - v[0].EntryTs
	start := v[len(v)-1].EntryTs - int64(float64(rng)*0.2)
	tr, ho := []Trade{}, []Trade{}
	for _, t := range v {
		if t.EntryTs >= start { ho = append(ho, t) } else { tr = append(tr, t) }
	}
	if len(ho) >= 5 {
		wso, lso := 0.0, 0.0
		for _, t := range ho {
			if t.PnLPct > 0 { wso += t.PnLPct } else { lso += -t.PnLPct }
		}
		if lso > 0 { oos = wso / lso }
	}
	return
}

func find15mIdx(c15m []Candle, ts int64) int {
	for j := len(c15m) - 1; j >= 0; j-- {
		if c15m[j].Ts <= ts { return j }
	}
	if len(c15m) > 0 && c15m[0].Ts >= ts { return 0 }
	return -1
}

func agg15m(c5m []Candle) []Candle {
	var r []Candle
	for i := 0; i+14 < len(c5m); i += 15 {
		ch := c5m[i : i+15]
		c := Candle{Ts: ch[14].Ts, Open: ch[0].Open, Close: ch[14].Close}
		hi, lo := ch[0].High, ch[0].Low
		for _, x := range ch {
			if x.High > hi { hi = x.High }
			if x.Low < lo { lo = x.Low }
		}
		c.High, c.Low = hi, lo
		r = append(r, c)
	}
	return r
}

func closesFrom(c []Candle) []float64 {
	o := make([]float64, len(c))
	for i, x := range c { o[i] = x.Close }
	return o
}

func highs(c []Candle) []float64 {
	o := make([]float64, len(c))
	for i, x := range c { o[i] = x.High }
	return o
}

func lows(c []Candle) []float64 {
	o := make([]float64, len(c))
	for i, x := range c { o[i] = x.Low }
	return o
}

func emaSeries(d []float64, p int) []float64 {
	if len(d) < p { return nil }
	k := 2.0 / float64(p+1)
	o := make([]float64, len(d))
	s := 0.0
	for i := 0; i < p; i++ { s += d[i] }
	o[p-1] = s / float64(p)
	for i := p; i < len(d); i++ { o[i] = d[i]*k + o[i-1]*(1-k) }
	return o
}

func calcATREfficient(highs, lows, closes []float64, period int) []float64 {
	n := len(closes)
	atrSeq := make([]float64, n)
	if n < period+1 { return atrSeq }
	trs := make([]float64, n-1)
	for i := 1; i < n; i++ {
		trs[i-1] = math.Max(highs[i]-lows[i],
			math.Max(math.Abs(highs[i]-closes[i-1]), math.Abs(lows[i]-closes[i-1])))
	}
	if len(trs) < period { return atrSeq }
	atr := 0.0
	for i := 0; i < period; i++ { atr += trs[i] }
	atr /= float64(period)
	atrSeq[period] = atr
	k := 2.0 / float64(period+1)
	for i := period; i < len(trs); i++ {
		atr = trs[i]*k + atr*(1-k)
		atrSeq[i+1] = atr
	}
	return atrSeq
}

func reportFull(trades []Trade, name, label string) {
	if len(trades) == 0 { return }
	sort.Slice(trades, func(i, j int) bool { return trades[i].EntryTs < trades[j].EntryTs })
	maxPos := 5
	capPer := 100.0 / float64(maxPos)
	type Ev struct{ Ts int64; Type string; Trade; Key string }
	var evs []Ev
	for _, t := range trades {
		k := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		evs = append(evs, Ev{t.EntryTs, "entry", t, k})
		if t.ExitTs > 0 { evs = append(evs, Ev{t.ExitTs, "exit", t, k}) }
	}
	sort.Slice(evs, func(i, j int) bool {
		if evs[i].Ts == evs[j].Ts { return evs[i].Type == "exit" }
		return evs[i].Ts < evs[j].Ts
	})
	active := map[string]bool{}
	rejected := map[string]bool{}
	ac := 0
	eq, peak, maxDD, totPnL := 100.0, 100.0, 0.0, 0.0
	wins, comp := 0, 0
	for _, e := range evs {
		if e.Type == "entry" {
			if ac < maxPos { active[e.Key] = true; ac++ } else { rejected[e.Key] = true }
		} else {
			if active[e.Key] { delete(active, e.Key); ac--; pnl := e.Trade.PnLPct * capPer / 100.0; eq += pnl; totPnL += pnl; if e.Trade.PnLPct > 0 { wins++ }; comp++ }
		}
		if eq > peak { peak = eq }
		if dd := peak - eq; dd > maxDD { maxDD = dd }
	}
	lW, lL, sW, sL := 0.0, 0.0, 0.0, 0.0
	lN, sN := 0, 0
	for _, t := range trades {
		k := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		if rejected[k] || t.ExitTs == 0 { continue }
		if t.Direction == "buy" {
			lN++; if t.PnLPct > 0 { lW += t.PnLPct } else { lL += -t.PnLPct }
		} else {
			sN++; if t.PnLPct > 0 { sW += t.PnLPct } else { sL += -t.PnLPct }
		}
	}
	lPF, sPF := 0.0, 0.0
	if lL > 0 { lPF = lW / lL }
	if sL > 0 { sPF = sW / sL }
	wSum, lSum := 0.0, 0.0
	for _, t := range trades {
		k := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		if rejected[k] { continue }
		if t.PnLPct > 0 {
			wSum += t.PnLPct
		} else {
			lSum += -t.PnLPct
		}
	}
	pf := 0.0
	if lSum > 0 { pf = wSum / lSum }
	fDay := trades[0].EntryTs / 86400000
	lDay := trades[len(trades)-1].EntryTs / 86400000
	nDays := lDay - fDay + 1
	if nDays < 1 { nDays = 1 }
	daily := float64(comp) / float64(nDays)
	fmt.Printf("[%s] %s: %d trades | PF=%.3f | Win=%.1f%% | Daily=%.1f\n", label, name, comp, pf, float64(wins)/float64(comp)*100, daily)
	fmt.Printf("  Long: %d PF=%.3f | Short: %d PF=%.3f\n", lN, lPF, sN, sPF)
	fmt.Printf("  Equity=%.1f%% | MaxDD=%.1f%% | PnL=%.1f%% | Rejected: %d\n", eq, maxDD, totPnL, len(rejected))
}

func applyPL(trades []Trade, maxPos int) []Trade {
	sort.Slice(trades, func(i, j int) bool { return trades[i].EntryTs < trades[j].EntryTs })
	type Ev struct{ Ts int64; Type string; Key string }
	var evs []Ev
	for _, t := range trades {
		k := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		evs = append(evs, Ev{t.EntryTs, "entry", k})
		if t.ExitTs > 0 { evs = append(evs, Ev{t.ExitTs, "exit", k}) }
	}
	sort.Slice(evs, func(i, j int) bool {
		if evs[i].Ts == evs[j].Ts { return evs[i].Type == "exit" }
		return evs[i].Ts < evs[j].Ts
	})
	active := map[string]bool{}
	rejected := map[string]bool{}
	ac := 0
	for _, e := range evs {
		if e.Type == "entry" {
			if ac < maxPos { active[e.Key] = true; ac++ } else { rejected[e.Key] = true }
		} else {
			if active[e.Key] { delete(active, e.Key); ac-- }
		}
	}
	var r []Trade
	for _, t := range trades {
		k := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		if rejected[k] { continue }
		if t.ExitTs > 0 { r = append(r, t) }
	}
	return r
}

func loadCache() map[string][]Candle {
	cache := make(map[string][]Candle)
	f, err := os.Open("C:/Users/YOULI/Desktop/max(1)/quant-engine-go/scripts/.cache_5m_60d.json")
	if err != nil { fmt.Println("Error:", err); os.Exit(1) }
	defer f.Close()
	var raw struct {
		Candles map[string]struct {
			Ts []int64   `json:"ts"`
			O  []float64 `json:"o"`
			H  []float64 `json:"h"`
			L  []float64 `json:"l"`
			C  []float64 `json:"c"`
		} `json:"candles"`
	}
	if err := json.NewDecoder(f).Decode(&raw); err != nil { fmt.Println("Error:", err); os.Exit(1) }
	for sym, d := range raw.Candles {
		n := len(d.Ts)
		c := make([]Candle, n)
		for i := 0; i < n; i++ {
			c[i] = Candle{Ts: d.Ts[i], Open: d.O[i], High: d.H[i], Low: d.L[i], Close: d.C[i]}
		}
		cache[sym] = c
	}
	return cache
}
