package main

// 以最大回撤为目标函数的MR参数寻优 (129币白名单, 真4仓事件驱动, 杠杆固定12x)
// 五维扫描: dev / RSI / tpM / tpCap / maxHold
// 每组跑组合模拟, 按最大回撤升序排名(要求PF>=1.3)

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

type Config struct {
	Name    string
	Dev     float64
	RsiL    int
	RsiS    int
	TpM     float64
	TpCap   float64
	MaxHold int
}

type Indicators struct {
	candles []Candle
	ema20   []float64
	rsi     []float64
	atrP    []float64
	regimes []string
}

const (
	lev     = 12.0
	slL     = 12.0
	slS     = 12.0
	slFloor = 3.0
	atrMax  = 5.0
	maxPos  = 4
	startEq = 10000.0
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
	fmt.Printf("=== 回撤优化参数扫描 (%d币白名单, 真4仓限制, 杠杆%.0fx) ===\n", len(coins), lev)
	fmt.Printf("目标: 最小化组合最大回撤 (要求PF>=1.3) | 五维: dev x RSI x tpM x tpCap x maxHold\n\n")

	configs := buildConfigs()

	type Result struct {
		cfg      Config
		pf       float64
		maxDD    float64
		winRate  float64
		accepted int
		rejected int
	}
	results := make([]Result, 0, len(configs))

	for ci, cfg := range configs {
		var allTrades []Trade
		for _, cd := range coins {
			allTrades = append(allTrades, runMR(cd.ind, cd.sym, cfg)...)
		}
		pf, maxDD, winRate, acc, rej := simulate(allTrades)
		results = append(results, Result{cfg, pf, maxDD, winRate, acc, rej})
		if ci%60 == 0 {
			fmt.Fprintf(os.Stderr, "  %d/%d\n", ci, len(configs))
		}
	}

	baseName := "dev2.5|RSI20-55|TP5cap8|60min"
	var baseRes *Result
	for i := range results {
		if results[i].cfg.Name == baseName {
			baseRes = &results[i]
		}
	}
	if baseRes != nil {
		fmt.Printf("[基线] %s: PF=%.3f 回撤=%.1f%% 胜率=%.1f%%\n\n",
			baseName, baseRes.pf, baseRes.maxDD*100, baseRes.winRate)
	}

	valid := make([]Result, 0)
	for _, r := range results {
		if r.pf >= 1.3 {
			valid = append(valid, r)
		}
	}
	sort.Slice(valid, func(a, b int) bool { return valid[a].maxDD < valid[b].maxDD })

	fmt.Printf("%-34s %8s %9s %7s %7s %7s\n", "配置", "PF", "最大回撤", "胜率", "执行", "拒单")
	fmt.Println(strings.Repeat("-", 78))
	for i, r := range valid {
		if i >= 25 {
			break
		}
		mark := ""
		if r.cfg.Name == baseName {
			mark = " <--基线"
		}
		fmt.Printf("%-34s %8.3f %8.1f%% %6.1f%% %7d %7d%s\n",
			r.cfg.Name, r.pf, r.maxDD*100, r.winRate, r.accepted, r.rejected, mark)
	}

	// 最优配置详情
	best := valid[0]
	fmt.Printf("\n=== 回撤最低配置: %s ===\n", best.cfg.Name)
	fmt.Printf("PF=%.3f 最大回撤=%.1f%% 胜率=%.1f%% 执行=%d 拒单=%d\n",
		best.pf, best.maxDD*100, best.winRate, best.accepted, best.rejected)

	// 保存最优参数
	out := map[string]interface{}{
		"name": best.cfg.Name, "dev": best.cfg.Dev, "rsiL": best.cfg.RsiL, "rsiS": best.cfg.RsiS,
		"tpM": best.cfg.TpM, "tpCap": best.cfg.TpCap, "maxHoldMin": best.cfg.MaxHold,
		"leverage": lev, "slFloorPct": slFloor,
		"result": map[string]interface{}{"pf": best.pf, "maxDD": best.maxDD * 100, "winRate": best.winRate * 100},
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	os.WriteFile("scripts/mr_dd_opt_params.json", b, 0644)
	fmt.Printf("最优参数已保存: scripts/mr_dd_opt_params.json\n")
}

func buildConfigs() []Config {
	var cfgs []Config
	for _, dev := range []float64{2.5, 3.0, 3.5} {
		for _, rsi := range []struct{ l, s int }{{15, 60}, {20, 55}, {25, 50}} {
			for _, tp := range []float64{3, 4, 5} {
				for _, cap := range []float64{5, 6, 8} {
					for _, hold := range []int{30, 45, 60} {
						name := fmt.Sprintf("dev%.1f|RSI%d-%d|TP%.0fcap%.0f|%dmin",
							dev, rsi.l, rsi.s, tp, cap, hold)
						cfgs = append(cfgs, Config{name, dev, rsi.l, rsi.s, tp, cap, hold})
					}
				}
			}
		}
	}
	return cfgs
}

func simulate(trades []Trade) (float64, float64, float64, int, int) {
	sort.Slice(trades, func(a, b int) bool { return trades[a].EntryTs < trades[b].EntryTs })
	type Slot struct{ exitTs int64 }
	var slots []Slot
	var accepted, rejected []Trade
	for _, t := range trades {
		newSlots := slots[:0]
		for _, s := range slots {
			if s.exitTs > t.EntryTs {
				newSlots = append(newSlots, s)
			}
		}
		slots = newSlots
		if len(slots) < maxPos {
			accepted = append(accepted, t)
			slots = append(slots, Slot{t.ExitTs})
		} else {
			rejected = append(rejected, t)
		}
	}

	sort.Slice(accepted, func(a, b int) bool { return accepted[a].ExitTs < accepted[b].ExitTs })
	equity := startEq
	peak := equity
	maxDD := 0.0
	ws, ls := 0.0, 0.0
	win, loss := 0, 0
	for _, t := range accepted {
		posSize := equity / float64(maxPos)
		equity += posSize * (t.PnLPct / 100.0)
		if t.PnLPct > 0 {
			ws += t.PnLPct
			win++
		} else {
			ls += -t.PnLPct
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
	pf := 0.0
	if ls > 0 {
		pf = ws / ls
	}
	winRate := 0.0
	if win+loss > 0 {
		winRate = float64(win) / float64(win+loss) * 100
	}
	return pf, maxDD, winRate, len(accepted), len(rejected)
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

func runMR(ind *Indicators, sym string, cfg Config) []Trade {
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
			sl := ind.atrP[i] * slL
			if pos.dir == "sell" {
				sl = ind.atrP[i] * slS
			}
			if sl < slFloor {
				sl = slFloor
			}
			tp := ind.atrP[i] * cfg.TpM
			if tp < 2 {
				tp = 2
			}
			if tp > cfg.TpCap {
				tp = cfg.TpCap
			}
			pnl := 0.0
			if pos.dir == "buy" {
				if c[i].L <= pos.entry*(1.0-sl/100.0) {
					pnl = -sl*lev - 0.04
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
				if c[i].H >= pos.entry*(1.0+tp/100.0) {
					pnl = tp*lev - 0.04
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
			} else {
				if c[i].H >= pos.entry*(1.0+sl/100.0) {
					pnl = -sl*lev - 0.04
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
				if c[i].L <= pos.entry*(1.0-tp/100.0) {
					pnl = tp*lev - 0.04
					tr = append(tr, Trade{sym, pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
			}
			if cfg.MaxHold > 0 && (i-pos.entryIdx)*5 > cfg.MaxHold {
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
		if atrMax > 0 && ind.atrP[i] > atrMax {
			continue
		}
		dev := (c[i].C - ind.ema20[i]) / ind.ema20[i] * 100
		rsiV := ind.rsi[i]
		buyOK := dev < -cfg.Dev*ind.atrP[i] && rsiV < float64(cfg.RsiL)
		sellOK := dev > cfg.Dev*ind.atrP[i] && rsiV > float64(cfg.RsiS)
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
