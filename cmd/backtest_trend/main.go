package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"time"
)

const (
	atrPeriod      = 14
	rsiLongBase    = 15
	devAtrMultLong = 2.5
)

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

type StrategyConfig struct {
	Name        string
	EMAFast     int
	EMASlow     int
	ScorerGate  float64
	SL          float64
	TP          float64
	MaxHoldMin  float64
	MinHoldMin  float64
	Leverage    float64
	ATRPctMax   float64
	DirLookback int
	FeePerTrade float64
	RSIOverbought float64
	RSIOversold   float64
}

func main() {
	cache := loadCache()
	fmt.Printf("loaded %d coins\n", len(cache))

	syms := make([]string, 0, len(cache))
	for s := range cache {
		syms = append(syms, s)
	}
	sort.Strings(syms)

	configs := []StrategyConfig{
		// 当前引擎实盘参数对齐：EMA6/12(config), SL3%/TP2%, 持仓30min, 杠杆12x, RSI70, 手续费0.04%, ATR上限5%
		{"ENGINE_ALIGN", 6, 12, 40, 3.0, 2.0, 30, 5, 12, 5, 0, 0.04, 70, 30},
		// 加价格回溯60分钟
		{"ENGINE_Px60m", 6, 12, 40, 3.0, 2.0, 30, 5, 12, 5, 60, 0.04, 70, 30},
		// 加价格回溯30分钟
		{"ENGINE_Px30m", 6, 12, 40, 3.0, 2.0, 30, 5, 12, 5, 30, 0.04, 70, 30},
		// 加价格回溯90分钟
		{"ENGINE_Px90m", 6, 12, 40, 3.0, 2.0, 30, 5, 12, 5, 90, 0.04, 70, 30},
	}

	fmt.Println("\n========================================")
	fmt.Println("ANTI-OVERFITTING ROBUSTNESS TEST")
	fmt.Println("Rules: | ALL results shown | No cherry-picking | | Walk-forward validated |")
	fmt.Println("========================================")

	for _, cfg := range configs {
		fmt.Println("\n----------------------------------------")
		fmt.Printf("STRATEGY: %s\n", cfg.Name)
		fmt.Println("----------------------------------------")

		var allTrades []Trade
		for _, sym := range syms {
			c5m := cache[sym]
			if len(c5m) < 3500 {
				continue
			}
			trades := runStrategy(sym, c5m, cfg)
			allTrades = append(allTrades, trades...)
		}

		reportFull(allTrades, cfg.Name, "FULL")
		reportWalkForward(allTrades, cfg.Name)
		reportHoldout(allTrades, cfg.Name, 0.2)
	}
}

func runStrategy(sym string, c5m []Candle, cfg StrategyConfig) []Trade {
	var trades []Trade
	var pos *Trade
	var peakPnl float64

	if len(c5m) > 0 {
		c5m = c5m[:len(c5m)-1]
	}

	c15m := agg15m(c5m)
	closes15m := closesFrom(c15m)
	ema15mFast := emaSeries(closes15m, cfg.EMAFast)
	ema15mSlow := emaSeries(closes15m, cfg.EMASlow)

	// === 1H 方向过滤（对齐引擎：EMA6/12 金叉死叉） ===
	c1H := agg1H(c5m)
	closes1H := closesFrom(c1H)
	ema1HFast := emaSeries(closes1H, cfg.EMAFast)
	ema1HSlow := emaSeries(closes1H, cfg.EMASlow)

	// === ATR 计算 ===
	atrPct := calcATRPercent(c5m, cfg.EMASlow)

	closes5m := closesFrom(c5m)
	ema5mFast := emaSeries(closes5m, cfg.EMAFast)
	ema5mSlow := emaSeries(closes5m, cfg.EMASlow)

	// === RSI 计算 ===
	rsiSeries := calcRSISeries(closes5m, 14)

	// === 价格回溯方向 ===
	dirUp := make([]bool, len(c5m))
	dirDn := make([]bool, len(c5m))
	if cfg.DirLookback > 0 {
		lookback := cfg.DirLookback / 5
		for i := lookback; i < len(c5m); i++ {
			chg := (c5m[i].Close - c5m[i-lookback].Close) / c5m[i-lookback].Close * 100
			if chg > 0.5 {
				dirUp[i] = true
			} else if chg < -0.5 {
				dirDn[i] = true
			}
		}
	}

	for i := cfg.EMASlow; i < len(c5m); i++ {
		if pos != nil {
			exitReason := checkExitAtBar(c5m, i, pos, &peakPnl, cfg)
			if exitReason != "" {
				pos.ExitTs = c5m[i].Ts
				pos.Reason = exitReason
				// Apply fees
				pos.PnLPct -= cfg.FeePerTrade * cfg.Leverage
				trades = append(trades, *pos)
				pos = nil
				peakPnl = 0
			}
			if pos != nil && float64(c5m[i].Ts-pos.EntryTs)/60000.0 > cfg.MaxHoldMin {
				pos.Exit = c5m[i].Close
				var leveragedPnL float64
				if pos.Direction == "buy" {
					leveragedPnL = (pos.Exit/pos.Entry - 1) * 100 * cfg.Leverage
				} else {
					leveragedPnL = (1 - pos.Exit/pos.Entry) * 100 * cfg.Leverage
				}
				pos.PnLPct = leveragedPnL - cfg.FeePerTrade*cfg.Leverage
				pos.ExitTs = c5m[i].Ts
				pos.Reason = "Timeout"
				trades = append(trades, *pos)
				pos = nil
				peakPnl = 0
			}
			continue
		}

		m15Idx := find15mIdx(c15m, c5m[i].Ts)
		trendUp15m := false
		trendDown15m := false
		if m15Idx >= cfg.EMASlow {
			trendUp15m = ema15mFast[m15Idx] > ema15mSlow[m15Idx]
			trendDown15m = ema15mFast[m15Idx] < ema15mSlow[m15Idx]
		}

		bullCross := ema5mFast[i] > ema5mSlow[i] && ema5mFast[i-1] <= ema5mSlow[i-1]
		bearCross := ema5mFast[i] < ema5mSlow[i] && ema5mFast[i-1] >= ema5mSlow[i-1]

		// === RSI 过滤 ===
		if cfg.RSIOverbought > 0 && rsiSeries[i] > cfg.RSIOverbought {
			bullCross = false
		}
		if cfg.RSIOversold > 0 && rsiSeries[i] < cfg.RSIOversold {
			bearCross = false
		}

		// === 1H 方向过滤（对齐引擎：EMA6 > EMA12 = 涨） ===
		idx1H := i / 60
		trendUp1HNow := false
		trendDown1HNow := false
		if idx1H < len(closes1H) && idx1H < len(ema1HFast) && idx1H < len(ema1HSlow) {
			trendUp1HNow = ema1HFast[idx1H] > ema1HSlow[idx1H]
			trendDown1HNow = ema1HFast[idx1H] < ema1HSlow[idx1H]
		}

		// === 波动率过滤（对齐引擎：ATR=0 脏数据跳过，ATR > 5% 跳过） ===
		if atrPct[i] == 0 || atrPct[i] > 5.0 {
			continue
		}

		// === 价格回溯过滤 ===
		if cfg.DirLookback > 0 {
			if bullCross && !dirUp[i] {
				bullCross = false
			}
			if bearCross && !dirDn[i] {
				bearCross = false
			}
		}

		if bullCross && trendUp15m && trendUp1HNow {
			pos = &Trade{Symbol: sym, Direction: "buy", Entry: c5m[i].Close, EntryTs: c5m[i].Ts}
			peakPnl = 0
		} else if bearCross && trendDown15m && trendDown1HNow {
			pos = &Trade{Symbol: sym, Direction: "sell", Entry: c5m[i].Close, EntryTs: c5m[i].Ts}
			peakPnl = 0
		}
	}
	return trades
}

func find15mIdx(c15m []Candle, ts5m int64) int {
	for j := len(c15m) - 1; j >= 0; j-- {
		if c15m[j].Ts <= ts5m {
			return j
		}
	}
	if len(c15m) > 0 && c15m[0].Ts >= ts5m {
		return 0
	}
	return -1
}

func agg15m(c5m []Candle) []Candle {
	var result []Candle
	for i := 0; i+14 < len(c5m); i += 15 {
		chunk := c5m[i : i+15]
		c := Candle{Ts: chunk[14].Ts, Open: chunk[0].Open, Close: chunk[14].Close}
		high, low := chunk[0].High, chunk[0].Low
		for _, ch := range chunk {
			if ch.High > high {
				high = ch.High
			}
			if ch.Low < low {
				low = ch.Low
			}
		}
		c.High, c.Low = high, low
		result = append(result, c)
	}
	return result
}

func agg1H(c5m []Candle) []Candle {
	var result []Candle
	for i := 0; i+59 < len(c5m); i += 60 {
		chunk := c5m[i : i+60]
		c := Candle{Ts: chunk[59].Ts, Open: chunk[0].Open, Close: chunk[59].Close}
		high, low := chunk[0].High, chunk[0].Low
		for _, ch := range chunk {
			if ch.High > high {
				high = ch.High
			}
			if ch.Low < low {
				low = ch.Low
			}
		}
		c.High, c.Low = high, low
		result = append(result, c)
	}
	return result
}

func closesFrom(candles []Candle) []float64 {
	out := make([]float64, len(candles))
	for i, c := range candles {
		out[i] = c.Close
	}
	return out
}

func emaSeries(data []float64, period int) []float64 {
	if len(data) < period {
		return nil
	}
	k := 2.0 / float64(period+1)
	out := make([]float64, len(data))
	sum := 0.0
	for i := 0; i < period; i++ {
		sum += data[i]
	}
	out[period-1] = sum / float64(period)
	for i := period; i < len(data); i++ {
		out[i] = data[i]*k + out[i-1]*(1-k)
	}
	return out
}

// calcATRPercent 计算ATR占价格的百分比序列
func calcATRPercent(c5m []Candle, period int) []float64 {
	n := len(c5m)
	out := make([]float64, n)
	if n < period+1 {
		return out
	}
	// 计算TR
	trs := make([]float64, n)
	for i := 1; i < n; i++ {
		high := c5m[i].High
		low := c5m[i].Low
		prevClose := c5m[i-1].Close
		tr := math.Max(high-low, math.Max(math.Abs(high-prevClose), math.Abs(low-prevClose)))
		trs[i] = tr
	}
	// 初始ATR = 前period根TR的均值
	atr := 0.0
	for i := 1; i <= period; i++ {
		atr += trs[i]
	}
	atr /= float64(period)
	out[period] = atr / c5m[period].Close * 100
	// EMA递推
	k := 2.0 / float64(period+1)
	for i := period + 1; i < n; i++ {
		atr = trs[i]*k + atr*(1-k)
		out[i] = atr / c5m[i].Close * 100
	}
	return out
}

func checkExitAtBar(c5m []Candle, i int, pos *Trade, peakPnl *float64, cfg StrategyConfig) string {
	elapsed := float64(c5m[i].Ts-pos.EntryTs) / 60000.0
	if elapsed > cfg.MaxHoldMin {
		return "Timeout"
	}

	px := c5m[i].Close
	var leveragedPnL float64
	if pos.Direction == "buy" {
		leveragedPnL = (px/pos.Entry - 1) * 100 * cfg.Leverage
		if c5m[i].Low <= pos.Entry*(1-cfg.SL/100) {
			pos.Exit = pos.Entry * (1 - cfg.SL/100)
			pos.PnLPct = -cfg.SL * cfg.Leverage
			return "SL"
		}
		if cfg.TP > 0 && c5m[i].High >= pos.Entry*(1+cfg.TP/100) {
			pos.Exit = pos.Entry * (1 + cfg.TP/100)
			pos.PnLPct = cfg.TP * cfg.Leverage
			return "TP"
		}
	} else {
		leveragedPnL = (1 - px/pos.Entry) * 100 * cfg.Leverage
		if c5m[i].High >= pos.Entry*(1+cfg.SL/100) {
			pos.Exit = pos.Entry * (1 + cfg.SL/100)
			pos.PnLPct = -cfg.SL * cfg.Leverage
			return "SL"
		}
		if cfg.TP > 0 && c5m[i].Low <= pos.Entry*(1-cfg.TP/100) {
			pos.Exit = pos.Entry * (1 - cfg.TP/100)
			pos.PnLPct = cfg.TP * cfg.Leverage
			return "TP"
		}
	}

	if leveragedPnL > 0.3 && elapsed >= cfg.MinHoldMin {
		if leveragedPnL > *peakPnl {
			*peakPnl = leveragedPnL
		}
		dd := *peakPnl - leveragedPnL

		pnlTerm := math.Min(leveragedPnL, 3.0) / 3.0 * 25.0
		ddTerm := math.Min(dd, 5.0) / 5.0 * 25.0

		ddThreshold := 1.0
		if pos.Direction == "sell" {
			ddThreshold = 3.0
		}
		if *peakPnl >= ddThreshold {
			r := 0.50 - *peakPnl*0.05
			if r < 0.10 {
				r = 0.10
			}
			if dd > r**peakPnl {
				pos.Exit = px
				pos.PnLPct = leveragedPnL
				return fmt.Sprintf("盈利回撤:最高%.2f%%→当前%.2f%% 回吐%.0f%%(门槛%.0f%%)", *peakPnl, leveragedPnL, dd/(*peakPnl)*100, r*100)
			}
		}

	// === WICK判定（对齐实盘: (High-Close)/(High-Low) > 0.6） ===
	wickTh := 0.6
	var wickTerm float64
	rng := c5m[i].High - c5m[i].Low
	if rng > 0 {
		if pos.Direction == "buy" {
			wickHi := (c5m[i].High - c5m[i].Close) / rng
			if wickHi > wickTh {
				wickTerm = 20.0
			}
		} else {
			wickLo := (c5m[i].Close - c5m[i].Low) / rng
			if wickLo > wickTh {
				wickTerm = 20.0
			}
		}
	}

		timeTerm := math.Min(elapsed/cfg.MaxHoldMin, 1.0) * 15.0
		score := pnlTerm + ddTerm + wickTerm + timeTerm

		if score > cfg.ScorerGate {
			pos.Exit = px
			pos.PnLPct = leveragedPnL
			return fmt.Sprintf("Scorer(%.0f)", score)
		}
	}

	return ""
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

func reportFull(trades []Trade, name string, label string) {
	if len(trades) == 0 {
		fmt.Printf("[%s] %s: Zero trades\n", label, name)
		return
	}
	sort.Slice(trades, func(i, j int) bool { return trades[i].EntryTs < trades[j].EntryTs })

	maxPositions := 4
	capitalPerPos := 100.0 / float64(maxPositions)

	type Event struct {
		Ts    int64
		Type  string
		Trade Trade
		Key   string
	}
	var events []Event
	for _, t := range trades {
		key := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		events = append(events, Event{Ts: t.EntryTs, Type: "entry", Trade: t, Key: key})
		if t.ExitTs > 0 {
			events = append(events, Event{Ts: t.ExitTs, Type: "exit", Trade: t, Key: key})
		}
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].Ts == events[j].Ts {
			return events[i].Type == "exit"
		}
		return events[i].Ts < events[j].Ts
	})

	activeTrades := map[string]bool{}
	rejectedTrades := map[string]bool{}
	activeCount := 0
	equity := 100.0
	peak := equity
	maxDD := 0.0
	totalPnL := 0.0
	wins, completedTrades := 0, 0

	for _, ev := range events {
		if ev.Type == "entry" {
			if activeCount < maxPositions {
				activeTrades[ev.Key] = true
				activeCount++
			} else {
				rejectedTrades[ev.Key] = true
			}
		} else {
			if activeTrades[ev.Key] {
				delete(activeTrades, ev.Key)
				activeCount--
				pnl := ev.Trade.PnLPct * capitalPerPos / 100.0
				equity += pnl
				totalPnL += pnl
				if ev.Trade.PnLPct > 0 {
					wins++
				}
				completedTrades++
			}
		}
		if equity > peak {
			peak = equity
		}
		if dd := peak - equity; dd > maxDD {
			maxDD = dd
		}
	}

	// Daily equity tracking
	dailyEquity := map[int64]float64{}
	for _, ev := range events {
		if ev.Type == "exit" {
			if rejectedTrades[ev.Key] {
				continue
			}
			day := ev.Ts / 86400000
			if _, ok := dailyEquity[day]; !ok {
				dailyEquity[day] = 100.0
			}
		}
	}
	if len(dailyEquity) > 0 {
		days := make([]int64, 0, len(dailyEquity))
		for d := range dailyEquity {
			days = append(days, d)
		}
		sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })
		dailyEq := 100.0
		dayIdx := 0
		for _, ev := range events {
			if ev.Type == "exit" && rejectedTrades[ev.Key] {
				continue
			}
			if ev.Type == "exit" {
				dailyEq += ev.Trade.PnLPct * capitalPerPos / 100.0
			}
			day := ev.Ts / 86400000
			if dayIdx < len(days) && day >= days[dayIdx] {
				dailyEquity[days[dayIdx]] = dailyEq
				dayIdx++
			}
		}
	}

	longWin, longLoss, shortWin, shortLoss := 0.0, 0.0, 0.0, 0.0
	longTrades, shortTrades := 0, 0
	for _, t := range trades {
		key := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		if rejectedTrades[key] {
			continue
		}
		if t.ExitTs == 0 {
			continue
		}
		if t.Direction == "buy" {
			longTrades++
			if t.PnLPct > 0 {
				longWin += t.PnLPct
			} else {
				longLoss += -t.PnLPct
			}
		} else {
			shortTrades++
			if t.PnLPct > 0 {
				shortWin += t.PnLPct
			} else {
				shortLoss += -t.PnLPct
			}
		}
	}
	longPF, shortPF := 0.0, 0.0
	if longLoss > 0 {
		longPF = longWin / longLoss
	}
	if shortLoss > 0 {
		shortPF = shortWin / shortLoss
	}

	winSum, lossSum := 0.0, 0.0
	for _, t := range trades {
		key := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		if rejectedTrades[key] {
			continue
		}
		if t.PnLPct > 0 {
			winSum += t.PnLPct
		} else {
			lossSum += -t.PnLPct
		}
	}
	pf := 0.0
	if lossSum > 0 {
		pf = winSum / lossSum
	}

	firstDay := trades[0].EntryTs / 86400000
	lastDay := trades[len(trades)-1].EntryTs / 86400000
	numDays := lastDay - firstDay + 1
	if numDays < 1 {
		numDays = 1
	}
	dailySignals := float64(completedTrades) / float64(numDays)

	fmt.Printf("[%s] %s: %d trades | PF=%.3f | Win=%.1f%% | Daily=%.1f\n",
		label, name, completedTrades, pf, float64(wins)/float64(completedTrades)*100, dailySignals)
	fmt.Printf("  Long: %d trades PF=%.3f | Short: %d trades PF=%.3f\n",
		longTrades, longPF, shortTrades, shortPF)
	fmt.Printf("  Equity=%.1f%% | MaxDD=%.1f%% | PnL=%.1f%% | Rejected: %d\n", equity, maxDD, totalPnL, len(rejectedTrades))

	// Print daily equity
	if len(dailyEquity) > 0 {
		days := make([]int64, 0, len(dailyEquity))
		for d := range dailyEquity {
			days = append(days, d)
		}
		sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })
		fmt.Println("\n  === DAILY EQUITY ===")
		prevEq := 100.0
		for _, d := range days {
			eq := dailyEquity[d]
			chg := eq - prevEq
			pct := chg / prevEq * 100
			dayStr := time.Unix(d*86400, 0).Format("2006-01-02")
			fmt.Printf("  %s  %.2f  (%+.2f, %+.1f%%)\n", dayStr, eq, chg, pct)
			prevEq = eq
		}
		fmt.Println()
	}
}

func reportWalkForward(trades []Trade, name string) {
	validTrades := applyPositionLimit(trades, 4)
	if len(validTrades) < 10 {
		return
	}
	sort.Slice(validTrades, func(i, j int) bool { return validTrades[i].EntryTs < validTrades[j].EntryTs })

	lo, hi := validTrades[0].EntryTs, validTrades[len(validTrades)-1].EntryTs
	e1 := lo + (hi-lo)/3
	e2 := lo + 2*(hi-lo)/3

	segs := [3][]Trade{}
	for _, t := range validTrades {
		if t.EntryTs < e1 {
			segs[0] = append(segs[0], t)
		} else if t.EntryTs < e2 {
			segs[1] = append(segs[1], t)
		} else {
			segs[2] = append(segs[2], t)
		}
	}

	fmt.Printf("[WF] %s: ", name)
	pfs := make([]float64, 3)
	for i, seg := range segs {
		if len(seg) < 5 {
			fmt.Printf("Seg%d:NF ", i+1)
			pfs[i] = -1
			continue
		}
		ws, ls := 0.0, 0.0
		for _, t := range seg {
			if t.PnLPct > 0 {
				ws += t.PnLPct
			} else {
				ls += -t.PnLPct
			}
		}
		if ls > 0 {
			pfs[i] = ws / ls
		}
		fmt.Printf("Seg%d:%.2f(%d) ", i+1, pfs[i], len(seg))
	}

	validPFs := []float64{}
	for _, p := range pfs {
		if p >= 0 {
			validPFs = append(validPFs, p)
		}
	}
	if len(validPFs) >= 2 {
		avg := 0.0
		for _, p := range validPFs {
			avg += p
		}
		avg /= float64(len(validPFs))
		variance := 0.0
		for _, p := range validPFs {
			diff := p - avg
			variance += diff * diff
		}
		variance /= float64(len(validPFs))
		stdDev := math.Sqrt(variance)
		cv := 0.0
		if avg > 0 {
			cv = stdDev / avg
		}
		stability := "STABLE"
		if cv > 0.3 {
			stability = "UNSTABLE"
		}
		if cv > 0.5 {
			stability = "OVERFIT"
		}
		fmt.Printf("| CV=%.2f %s", cv, stability)
	}
	fmt.Println()
}

func reportHoldout(trades []Trade, name string, holdoutPct float64) {
	validTrades := applyPositionLimit(trades, 4)
	if len(validTrades) < 10 {
		return
	}
	sort.Slice(validTrades, func(i, j int) bool { return validTrades[i].EntryTs < validTrades[j].EntryTs })

	timeRange := validTrades[len(validTrades)-1].EntryTs - validTrades[0].EntryTs
	holdoutStart := validTrades[len(validTrades)-1].EntryTs - int64(float64(timeRange)*holdoutPct)

	trainTrades := []Trade{}
	holdoutTrades := []Trade{}
	for _, t := range validTrades {
		if t.EntryTs >= holdoutStart {
			holdoutTrades = append(holdoutTrades, t)
		} else {
			trainTrades = append(trainTrades, t)
		}
	}

	if len(holdoutTrades) < 5 {
		fmt.Printf("[HOLDOUT] %s: Not enough holdout data (%d trades)\n", name, len(holdoutTrades))
		return
	}

	fmt.Printf("[HOLDOUT] %s (last %.0f%% of data): ", name, holdoutPct*100)
	reportSegment(trainTrades, "train")
	reportSegment(holdoutTrades, "OOS")
	fmt.Println()
}

func applyPositionLimit(trades []Trade, maxPositions int) []Trade {
	sort.Slice(trades, func(i, j int) bool { return trades[i].EntryTs < trades[j].EntryTs })

	type Event struct {
		Ts    int64
		Type  string
		Trade Trade
		Key   string
	}
	var events []Event
	for _, t := range trades {
		key := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		events = append(events, Event{Ts: t.EntryTs, Type: "entry", Trade: t, Key: key})
		if t.ExitTs > 0 {
			events = append(events, Event{Ts: t.ExitTs, Type: "exit", Trade: t, Key: key})
		}
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].Ts == events[j].Ts {
			return events[i].Type == "exit"
		}
		return events[i].Ts < events[j].Ts
	})

	activeTrades := map[string]bool{}
	rejectedTrades := map[string]bool{}
	activeCount := 0

	for _, ev := range events {
		if ev.Type == "entry" {
			if activeCount < maxPositions {
				activeTrades[ev.Key] = true
				activeCount++
			} else {
				rejectedTrades[ev.Key] = true
			}
		} else {
			if activeTrades[ev.Key] {
				delete(activeTrades, ev.Key)
				activeCount--
			}
		}
	}

	var result []Trade
	for _, t := range trades {
		key := fmt.Sprintf("%s:%d", t.Symbol, t.EntryTs)
		if rejectedTrades[key] {
			continue
		}
		if t.ExitTs > 0 {
			result = append(result, t)
		}
	}
	return result
}

func reportSegment(trades []Trade, label string) {
	completed := []Trade{}
	for _, t := range trades {
		if t.ExitTs > 0 {
			completed = append(completed, t)
		}
	}
	if len(completed) < 5 {
		fmt.Printf("%s:NF ", label)
		return
	}
	ws, ls, wins := 0.0, 0.0, 0
	for _, t := range completed {
		if t.PnLPct > 0 {
			ws += t.PnLPct
			wins++
		} else {
			ls += -t.PnLPct
		}
	}
	pf := 0.0
	if ls > 0 {
		pf = ws / ls
	}
	dd := maxDrawdown(completed)
	fmt.Printf("%s:PF=%.2f Win=%.0f%% DD=%.1f%%(%d) ", label, pf, float64(wins)/float64(len(completed))*100, dd, len(completed))
}

func maxDrawdown(trades []Trade) float64 {
	validTrades := applyPositionLimit(trades, 4)
	if len(validTrades) == 0 {
		return 0
	}
	sort.Slice(validTrades, func(i, j int) bool { return validTrades[i].EntryTs < validTrades[j].EntryTs })

	maxPos := 4
	capPerPos := 100.0 / float64(maxPos)

	equity := 100.0
	peak := equity
	maxDD := 0.0
	active := 0

	type Event struct {
		Ts   int64
		Type string
		PnL  float64
	}
	var events []Event
	for _, t := range validTrades {
		events = append(events, Event{Ts: t.EntryTs, Type: "entry"})
		pnl := t.PnLPct * capPerPos / 100.0
		events = append(events, Event{Ts: t.ExitTs, Type: "exit", PnL: pnl})
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].Ts == events[j].Ts {
			return events[i].Type == "exit"
		}
		return events[i].Ts < events[j].Ts
	})

	for _, ev := range events {
		if ev.Type == "entry" {
			if active < maxPos {
				active++
			}
		} else {
			equity += ev.PnL
			if active > 0 {
				active--
			}
		}
		if equity > peak {
			peak = equity
		}
		if dd := peak - equity; dd > maxDD {
			maxDD = dd
		}
	}
	return maxDD
}

func loadCache() map[string][]Candle {
	cache := make(map[string][]Candle)
	f, err := os.Open("C:/Users/YOULI/Desktop/max(1)/quant-engine-go/scripts/.cache_5m_60d.json")
	if err != nil {
		fmt.Printf("Error: %v\n", err)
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
		fmt.Printf("Parse error: %v\n", err)
		os.Exit(1)
	}

	for sym, data := range raw.Candles {
		n := len(data.Ts)
		if n == 0 {
			continue
		}
		candles := make([]Candle, n)
		for i := 0; i < n; i++ {
			candles[i] = Candle{Ts: data.Ts[i], Open: data.Open[i], High: data.High[i], Low: data.Low[i], Close: data.Close[i]}
		}
		cache[sym] = candles
	}
	return cache
}
