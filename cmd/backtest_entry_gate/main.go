package main

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"time"
)

const feePerTrade = 0.02

type Candle struct {
	Ts int64
	Open, High, Low, Close float64
}

type Trade struct {
	Symbol, Direction string
	Entry, Exit       float64
	EntryTs, ExitTs   int64
	PnLPct            float64
	Reason            string
}

type Cfg struct {
	Name                              string
	Filter1H                          bool
	DirLookback                       int     // 0=不用价格回溯, 60=过去60分钟
	DirThreshold                      float64 // 最小变动%算方向
	RsiOverbought                     float64
	RsiOversold                       float64
	EMAFast, EMASlow                  int
	SL, TP                            float64
	MaxHoldMin                        float64
	MaxPos                            int
	NextEntry                         bool
}

func main() {
	start := time.Now()
	cache := loadCache()
	syms := make([]string, 0, len(cache))
	for s := range cache {
		syms = append(syms, s)
	}
	sort.Strings(syms)
	fmt.Printf("loaded %d coins, %d workers\n", cacheNumCoins(cache), runtime.NumCPU())

	c1H := make(map[string][]Candle)
	for sym, c5m := range cache {
		c1H[sym] = agg1H(c5m)
	}

	combos := []Cfg{
		{Name: "BASE_EMA6_1H", Filter1H: true, NextEntry: true, RsiOverbought: 70, RsiOversold: 30, EMAFast: 6, EMASlow: 12, SL: 3.0, TP: 2.0, MaxHoldMin: 30, MaxPos: 5},

		// 价格回溯法：当前价 vs N分钟前
		{Name: "Px60m", DirLookback: 60, NextEntry: true, RsiOverbought: 70, RsiOversold: 30, EMAFast: 6, EMASlow: 12, SL: 3.0, TP: 2.0, MaxHoldMin: 30, MaxPos: 5},
		{Name: "Px30m", DirLookback: 30, NextEntry: true, RsiOverbought: 70, RsiOversold: 30, EMAFast: 6, EMASlow: 12, SL: 3.0, TP: 2.0, MaxHoldMin: 30, MaxPos: 5},
		{Name: "Px90m", DirLookback: 90, NextEntry: true, RsiOverbought: 70, RsiOversold: 30, EMAFast: 6, EMASlow: 12, SL: 3.0, TP: 2.0, MaxHoldMin: 30, MaxPos: 5},

		// 价格回溯+1H EMA
		{Name: "Px60m_1H", DirLookback: 60, Filter1H: true, NextEntry: true, RsiOverbought: 70, RsiOversold: 30, EMAFast: 6, EMASlow: 12, SL: 3.0, TP: 2.0, MaxHoldMin: 30, MaxPos: 5},
		{Name: "Px30m_1H", DirLookback: 30, Filter1H: true, NextEntry: true, RsiOverbought: 70, RsiOversold: 30, EMAFast: 6, EMASlow: 12, SL: 3.0, TP: 2.0, MaxHoldMin: 30, MaxPos: 5},
	}

	fmt.Println("\n========== FULL PERIOD ==========")
	fmt.Println("Config                L-PF   S-PF   A-PF   L-Win S-Win L-DD  S-DD  A-DD  Daily Trades")
	fmt.Println("----------------------------------------------------------------------------------------")

	// All combos in parallel
	var wg sync.WaitGroup
	results := make([]string, len(combos))
	for ci, cfg := range combos {
		wg.Add(1)
		go func(idx int, c Cfg) {
			defer wg.Done()
			all := runCombo(cache, syms, c1H, c)
			lPF, sPF, aPF, lWin, sWin, lDD, sDD, aDD, daily := fullStats(all)
			results[idx] = fmt.Sprintf("%-21s %-6.2f %-6.2f %-6.2f %-5.1f %-6.1f %-5.1f %-5.1f %-5.1f %-5.1f %d (%.1fs)",
				c.Name, lPF, sPF, aPF, lWin, sWin, lDD, sDD, aDD, daily, len(all), time.Since(start).Seconds())
		}(ci, cfg)
	}
	wg.Wait()

	for _, r := range results {
		fmt.Println(r)
	}
	fmt.Printf("\nTotal time: %.1fs\n", time.Since(start).Seconds())
}

func cacheNumCoins(c map[string][]Candle) int {
	return len(c)
}

func runCombo(cache map[string][]Candle, syms []string, c1H map[string][]Candle, cfg Cfg) []Trade {
	var all []Trade
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, runtime.NumCPU()*2)
	for _, sym := range syms {
		c5m := cache[sym]
		if len(c5m) < 3500 {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(sym string, c5m, c1h []Candle) {
			defer func() { <-sem; wg.Done() }()
			trades := runStrat(sym, c5m, c1h, cfg)
			mu.Lock()
			all = append(all, trades...)
			mu.Unlock()
		}(sym, c5m, c1H[sym])
	}
	wg.Wait()
	close(sem)
	return all
}

func runStrat(sym string, c5m, c1h []Candle, cfg Cfg) []Trade {
	var trades []Trade
	var pos *Trade
	var peakPnl float64

	if len(c5m) > 0 {
		c5m = c5m[:len(c5m)-1]
	}

	c5mCl := closesFrom(c5m)
	ema5F := emaSeries(c5mCl, cfg.EMAFast)
	ema5S := emaSeries(c5mCl, cfg.EMASlow)
	c1hCl := closesFrom(c1h)
	ema1HF := emaSeries(c1hCl, cfg.EMAFast)
	ema1HS := emaSeries(c1hCl, cfg.EMASlow)
	rsiSeries := calcRSISeries(c5mCl, 14)

	// Precompute price lookback direction
	// dirUp[i] = true if price i is higher than price i-N
	dirUp := make([]bool, len(c5m))
	dirDn := make([]bool, len(c5m))
	if cfg.DirLookback > 0 {
		lookback := cfg.DirLookback / 5 // 5m candles
		for i := lookback; i < len(c5m); i++ {
			chg := (c5m[i].Close - c5m[i-lookback].Close) / c5m[i-lookback].Close * 100
			if chg > cfg.DirThreshold {
				dirUp[i] = true
			} else if chg < -cfg.DirThreshold {
				dirDn[i] = true
			}
		}
	}

	for i := cfg.EMASlow + 1; i < len(c5m); i++ {
		if pos != nil {
			reason := exitCheck(c5m, i, pos, &peakPnl, cfg)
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

		bull := ema5F[i] > ema5S[i] && ema5F[i-1] <= ema5S[i-1]
		bear := ema5F[i] < ema5S[i] && ema5F[i-1] >= ema5S[i-1]

		if cfg.RsiOverbought > 0 && rsiSeries[i] > cfg.RsiOverbought {
			bull = false
		}
		if cfg.RsiOversold > 0 && rsiSeries[i] < cfg.RsiOversold {
			bear = false
		}

		if !bull && !bear {
			continue
		}

		// Direction filter
		trendUp := true
		trendDn := true

		// Price lookback direction
		if cfg.DirLookback > 0 {
			trendUp = dirUp[i]
			trendDn = dirDn[i]
		}

		// 1H EMA direction
		if cfg.Filter1H {
			h1 := find1HIdx(c1h, c5m[i].Ts)
			if h1 >= cfg.EMASlow+1 {
				trendUp = trendUp && (ema1HF[h1-1] > ema1HS[h1-1])
				trendDn = trendDn && (ema1HF[h1-1] < ema1HS[h1-1])
			}
		}

		entryPrice := c5m[i].Close
		entryTs := c5m[i].Ts
		if cfg.NextEntry && i+1 < len(c5m) {
			entryPrice = c5m[i+1].Open
			entryTs = c5m[i+1].Ts
		}

		if bull && trendUp {
			pos = &Trade{Symbol: sym, Direction: "buy", Entry: entryPrice, EntryTs: entryTs}
			peakPnl = 0
		} else if bear && trendDn {
			pos = &Trade{Symbol: sym, Direction: "sell", Entry: entryPrice, EntryTs: entryTs}
			peakPnl = 0
		}
	}
	return trades
}

// --- Helpers ---

func loadCache() map[string][]Candle {
	data, err := os.ReadFile("scripts/.cache_5m_60d.json")
	if err != nil {
		panic(err)
	}
	var raw struct {
		Candles map[string]struct {
			Ts []int64   `json:"ts"`
			O  []float64 `json:"o"`
			H  []float64 `json:"h"`
			L  []float64 `json:"l"`
			C  []float64 `json:"c"`
			V  []float64 `json:"v"`
		} `json:"candles"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		panic(err)
	}
	fmt.Printf("Parsed Candles: %d\n", len(raw.Candles))
	cache := make(map[string][]Candle)
	for sym, c := range raw.Candles {
		n := len(c.O)
		if n == 0 || len(c.H) < n || len(c.L) < n || len(c.C) < n {
			continue
		}
		// Limit to ~60 days of 5m candles (17280)
		if n > 17280 { n = 17280 }
		if n == 0 { continue }
		// Take LAST n entries, generate synthetic 5m timestamps
		start := len(c.O) - n
		candles := make([]Candle, n)
		for i := 0; i < n; i++ {
			candles[i] = Candle{Ts: int64(i) * 300000, Open: c.O[start+i], High: c.H[start+i], Low: c.L[start+i], Close: c.C[start+i]}
		}
		cache[sym] = candles
	}
	return cache
}

func agg1H(c5m []Candle) []Candle {
	var result []Candle
	var cur *Candle
	for _, c := range c5m {
		minuteOfDay := int((c.Ts / 60000) % (24 * 60))
		bucket := minuteOfDay / 60
		bucketStart := (c.Ts / 60000) - int64(minuteOfDay) + int64(bucket*60)
		bucketTs := bucketStart * 60000
		if cur == nil || cur.Ts != bucketTs {
			if cur != nil {
				result = append(result, *cur)
			}
			cur = &Candle{Ts: bucketTs, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close}
		} else {
			if c.High > cur.High {
				cur.High = c.High
			}
			if c.Low < cur.Low {
				cur.Low = c.Low
			}
			cur.Close = c.Close
		}
	}
	if cur != nil {
		result = append(result, *cur)
	}
	return result
}

func closesFrom(c []Candle) []float64 {
	out := make([]float64, len(c))
	for i := range c {
		out[i] = c[i].Close
	}
	return out
}

func emaSeries(data []float64, period int) []float64 {
	result := make([]float64, len(data))
	if len(data) < period {
		return result
	}
	k := 2.0 / float64(period+1)
	sma := 0.0
	for i := 0; i < period; i++ {
		sma += data[i]
	}
	sma /= float64(period)
	result[period-1] = sma
	for i := period; i < len(data); i++ {
		result[i] = data[i]*k + result[i-1]*(1-k)
	}
	return result
}

func find1HIdx(c1h []Candle, ts int64) int {
	for i, c := range c1h {
		if c.Ts > ts {
			return i - 1
		}
	}
	return len(c1h) - 1
}

func calcRSISeries(closes []float64, period int) []float64 {
	n := len(closes)
	rsi := make([]float64, n)
	if n < period+1 {
		return rsi
	}
	gains := 0.0
	losses := 0.0
	for i := 1; i <= period; i++ {
		diff := closes[i] - closes[i-1]
		if diff > 0 {
			gains += diff
		} else {
			losses -= diff
		}
	}
	avgGain := gains / float64(period)
	avgLoss := losses / float64(period)
	if avgLoss == 0 {
		rsi[period] = 100
	} else {
		rs := avgGain / avgLoss
		rsi[period] = 100 - 100/(1+rs)
	}
	for i := period + 1; i < n; i++ {
		diff := closes[i] - closes[i-1]
		gain := 0.0
		loss := 0.0
		if diff > 0 {
			gain = diff
		} else {
			loss = -diff
		}
		avgGain = (avgGain*float64(period-1) + gain) / float64(period)
		avgLoss = (avgLoss*float64(period-1) + loss) / float64(period)
		if avgLoss == 0 {
			rsi[i] = 100
		} else {
			rs := avgGain / avgLoss
			rsi[i] = 100 - 100/(1+rs)
		}
	}
	return rsi
}

func exitCheck(c5m []Candle, i int, pos *Trade, peakPnl *float64, cfg Cfg) string {
	if pos.Direction == "buy" {
		if c5m[i].Low <= pos.Entry*(1-cfg.SL/100) {
			return "SL"
		}
		if c5m[i].High >= pos.Entry*(1+cfg.TP/100) {
			return "TP"
		}
	} else {
		if c5m[i].High >= pos.Entry*(1+cfg.SL/100) {
			return "SL"
		}
		if c5m[i].Low <= pos.Entry*(1-cfg.TP/100) {
			return "TP"
		}
	}
	return ""
}

func fullStats(trades []Trade) (lPF, sPF, aPF, lWin, sWin, lDD, sDD, aDD, daily float64) {
	if len(trades) < 5 {
		return 0, 0, 0, 0, 0, 0, 0, 0, 0
	}
	v := applyPL(trades, 5)
	sort.Slice(v, func(i, j int) bool { return v[i].EntryTs < v[j].EntryTs })

	var longs, shorts []Trade
	for _, t := range v {
		if t.Direction == "buy" {
			longs = append(longs, t)
		} else {
			shorts = append(shorts, t)
		}
	}

	lPF = calcPF(longs)
	sPF = calcPF(shorts)
	aPF = calcPF(v)
	lWin = calcWin(longs)
	sWin = calcWin(shorts)
	lDD = calcDD(longs)
	sDD = calcDD(shorts)
	aDD = calcDD(v)

	if len(v) > 0 {
		fDay := v[0].EntryTs / 86400000
		lDay := v[len(v)-1].EntryTs / 86400000
		nDays := lDay - fDay + 1
		if nDays < 1 {
			nDays = 1
		}
		daily = float64(len(v)) / float64(nDays)
	}
	return
}

func applyPL(trades []Trade, maxPos int) []Trade {
	var result []Trade
	sort.Slice(trades, func(i, j int) bool { return trades[i].EntryTs < trades[j].EntryTs })

	type slot struct {
		start, end int64
		trades     []Trade
	}
	var slots []slot
	for _, t := range trades {
		bucket := t.EntryTs / 300000 * 300000
		found := false
		for i := range slots {
			if slots[i].start == bucket {
				slots[i].trades = append(slots[i].trades, t)
				found = true
				break
			}
		}
		if !found {
			slots = append(slots, slot{start: bucket, trades: []Trade{t}})
		}
	}

	marginPerPos := 1.0 / float64(maxPos)
	for _, s := range slots {
		n := len(s.trades)
		if n > maxPos {
			n = maxPos
		}
		for i := 0; i < n; i++ {
			t := s.trades[i]
			t.PnLPct = t.PnLPct * marginPerPos
			result = append(result, t)
		}
	}
	return result
}

func calcPF(trades []Trade) float64 {
	if len(trades) == 0 {
		return 0
	}
	winSum := 0.0
	lossSum := 0.0
	wins := 0
	losses := 0
	for _, t := range trades {
		if t.PnLPct > 0 {
			winSum += t.PnLPct
			wins++
		} else {
			lossSum += -t.PnLPct
			losses++
		}
	}
	if losses == 0 {
		return 99.99
	}
	if lossSum == 0 {
		return 0
	}
	return winSum / lossSum
}

func calcWin(trades []Trade) float64 {
	if len(trades) == 0 {
		return 0
	}
	wins := 0
	for _, t := range trades {
		if t.PnLPct > 0 {
			wins++
		}
	}
	return float64(wins) / float64(len(trades)) * 100
}

func calcDD(trades []Trade) float64 {
	if len(trades) == 0 {
		return 0
	}
	peak := 0.0
	maxDD := 0.0
	cumPnl := 0.0
	for _, t := range trades {
		cumPnl += t.PnLPct
		if cumPnl > peak {
			peak = cumPnl
		}
		dd := peak - cumPnl
		if dd > maxDD {
			maxDD = dd
		}
	}
	return maxDD
}
