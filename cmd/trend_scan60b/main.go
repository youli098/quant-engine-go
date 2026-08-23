package main

// 趋势跟随参数扫描 v2 (60天, 418币)
// 与v1的区别 — 更地道的趋势跟随:
//  1. 入场: 唐奇安通道突破(don24/don48) / EMA9-21趋势状态(emaX) / 动量(mom)
//  2. 出场: 纯吊灯移动止损不设EMA破位(trailNoEma, 让利润奔跑) / 3R/4R大止盈
//  3. 持仓最长拉到24小时(1440min)
//  4. 全部带顺势regime过滤(v1证明过滤优于无过滤)
// 验证: 前40天训练 / 后20天OOS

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
	Dir     string
	EntryTs int64
	ExitTs  int64
	PnLPct  float64
}

type Config struct {
	Name    string
	Entry   string  // "mom" | "don24" | "don48" | "emaX"
	SlATR   float64
	Exit    string  // "trail" | "trailNoEma" | "tp2r" | "tp3r" | "tp4r"
	MaxHold int     // 分钟
}

type CoinRes struct {
	sym   string
	cat   string
	wFull, lFull, wTrain, lTrain, wOos, lOos         float64
	trainPF, oosPF, fullPF                           float64
	nTrain, nOos, nFull                              int
}

type Indicators struct {
	candles []Candle
	ema9    []float64
	ema21   []float64
	ema20   []float64
	rsi     []float64
	atrP    []float64
	hh24    []float64 // 前24根最高价(不含当前)
	ll24    []float64
	hh48    []float64
	ll48    []float64
	regimes []string
}

const lev = 12.0
const fee = 0.04

func main() {
	cache5m := loadCache("scripts/.cache_5m_60d.json")
	cache1h := loadCache1HFrom5M(cache5m)
	okx := loadInstruments("C:/Users/YOULI/AppData/Local/Temp/okx_swap.json")

	syms := make([]string, 0)
	for s := range cache5m {
		if len(cache5m[s]) >= 500 {
			syms = append(syms, s)
		}
	}
	sort.Strings(syms)

	var gStart int64 = 1 << 62
	for _, c := range cache5m {
		if len(c) > 0 && c[0].Ts < gStart {
			gStart = c[0].Ts
		}
	}
	cutoff := gStart + 40*86400000

	configs := buildConfigs()

	fmt.Printf("=== 趋势跟随参数扫描 v2 (60天全量, %d币, %d配置) ===\n", len(syms), len(configs))
	fmt.Printf("入场: 动量mom / 唐奇安突破don24/don48 / EMA9-21趋势状态emaX\n")
	fmt.Printf("止损: 1.5/2.5x ATR%% | 出场: 纯吊灯trailNoEma / 吊灯+EMA破位trail / 2R-4R固定止盈\n")
	fmt.Printf("持仓: 360/720/1440分钟 | 顺势regime过滤 | 杠%.0fx 费%.2f ATR%%>5不进场\n", lev, fee)
	fmt.Printf("训练: 前40天 | OOS: 后20天 | 稳健达标=双期PF>=1.4 (训练>=5笔,OOS>=3笔)\n\n")

	allRes := make([][]CoinRes, len(configs))

	for _, sym := range syms {
		ind := precompute(cache5m[sym], cache1h[sym])
		if ind == nil {
			continue
		}
		for ci, cfg := range configs {
			trades := runTrend(ind, cfg)
			res := calcCoinRes(sym, okx[sym], trades, cutoff)
			allRes[ci] = append(allRes[ci], res)
		}
	}

	type Summary struct {
		ci             int
		overallPF      float64
		full14         int
		full14Crypto   int
		strict14       int
		strict14Crypto int
		totalTrades    int
	}
	sums := make([]Summary, 0, len(configs))
	for ci := range configs {
		var w, l float64
		full14, full14c, strict14, strict14c, total := 0, 0, 0, 0, 0
		for _, r := range allRes[ci] {
			w += r.wFull
			l += r.lFull
			total += r.nFull
			if r.fullPF >= 1.4 && r.nFull >= 5 {
				full14++
				if r.cat == "1" {
					full14c++
				}
			}
			if r.trainPF >= 1.4 && r.oosPF >= 1.4 && r.nTrain >= 5 && r.nOos >= 3 {
				strict14++
				if r.cat == "1" {
					strict14c++
				}
			}
		}
		pf := 0.0
		if l > 0 {
			pf = w / l
		}
		sums = append(sums, Summary{ci, pf, full14, full14c, strict14, strict14c, total})
	}
	sort.Slice(sums, func(a, b int) bool {
		if sums[a].strict14 != sums[b].strict14 {
			return sums[a].strict14 > sums[b].strict14
		}
		if sums[a].full14 != sums[b].full14 {
			return sums[a].full14 > sums[b].full14
		}
		return sums[a].overallPF > sums[b].overallPF
	})

	fmt.Printf("%-40s %8s %7s %8s %8s %8s\n", "配置", "整体PF", "总笔数", "PF14全期", "PF14纯币", "双期稳健")
	fmt.Println(strings.Repeat("-", 86))
	for _, s := range sums {
		fmt.Printf("%-40s %8.3f %7d %8d %8d %8d\n",
			configs[s.ci].Name, s.overallPF, s.totalTrades, s.full14, s.full14Crypto, s.strict14)
	}

	best := sums[0]
	bestCfg := configs[best.ci]
	res := allRes[best.ci]
	sort.Slice(res, func(a, b int) bool { return res[a].fullPF > res[b].fullPF })

	fmt.Printf("\n=== 最优配置: %s ===\n", bestCfg.Name)
	fmt.Printf("整体PF: %.3f | PF>=1.4(全期,>=5笔): %d币 (纯加密%d) | 双期稳健PF>=1.4: %d币 (纯加密%d)\n\n",
		best.overallPF, best.full14, best.full14Crypto, best.strict14, best.strict14Crypto)

	fmt.Printf("%-4s %-22s %8s %8s %8s %5s %5s %s\n", "#", "币种", "全期PF", "训练PF", "OOS PF", "笔数", "OOS笔", "分类")
	limit := 40
	if len(res) < limit {
		limit = len(res)
	}
	var pf14List []string
	for i := 0; i < limit; i++ {
		r := res[i]
		strict := ""
		if r.trainPF >= 1.4 && r.oosPF >= 1.4 && r.nTrain >= 5 && r.nOos >= 3 {
			strict = "★双期"
		}
		fmt.Printf("%-4d %-22s %8.3f %8.3f %8.3f %5d %5d %s%s\n",
			i+1, r.sym, r.fullPF, r.trainPF, r.oosPF, r.nFull, r.nOos, catName(r.cat), strict)
	}

	fmt.Printf("\n=== 该配置全部 PF>=1.4 币种 (>=5笔) ===\n")
	for _, r := range res {
		if r.fullPF >= 1.4 && r.nFull >= 5 {
			strict := ""
			if r.trainPF >= 1.4 && r.oosPF >= 1.4 && r.nTrain >= 5 && r.nOos >= 3 {
				strict = " (双期稳健)"
			}
			fmt.Printf("%-22s PF=%.3f 训练=%.3f OOS=%.3f %d笔%s\n", r.sym, r.fullPF, r.trainPF, r.oosPF, r.nFull, strict)
			pf14List = append(pf14List, strings.TrimSuffix(r.sym, "-USDT-SWAP"))
		}
	}
	if len(pf14List) > 0 {
		out := strings.Join(pf14List, ",")
		if err := os.WriteFile("scripts/trend_pf14_60d_v2.txt", []byte(out), 0644); err == nil {
			fmt.Printf("\nPF>=1.4名单已保存: scripts/trend_pf14_60d_v2.txt (%d币)\n", len(pf14List))
		}
	}
}

func catName(c string) string {
	switch c {
	case "1":
		return "加密"
	case "3":
		return "美股"
	case "4":
		return "商品"
	default:
		return "其他"
	}
}

func buildConfigs() []Config {
	var cfgs []Config
	for _, entry := range []string{"mom", "don24", "don48", "emaX"} {
		for _, slATR := range []float64{1.5, 2.5} {
			for _, exit := range []string{"trail", "trailNoEma", "tp2r", "tp3r", "tp4r"} {
				for _, hold := range []int{360, 720, 1440} {
					name := fmt.Sprintf("%s|SL%.1fxATR|%s|%dmin",
						entry, slATR, exit, hold)
					cfgs = append(cfgs, Config{name, entry, slATR, exit, hold})
				}
			}
		}
	}
	return cfgs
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
		ema9:    ema(cls, 9),
		ema21:   ema(cls, 21),
		ema20:   ema(cls, 20),
		rsi:     rsiF(cls, 14),
		atrP:    atrPct(c5m, 14),
	}
	// 唐奇安通道: 前N根(不含当前)的最高/最低
	for _, n := range []int{24, 48} {
		hh := make([]float64, len(c5m))
		ll := make([]float64, len(c5m))
		for i := 0; i < len(c5m); i++ {
			if i < n {
				hh[i] = -1
				ll[i] = -1
				continue
			}
			hi, lo := -1.0, 1e18
			for j := i - n; j < i; j++ {
				if c5m[j].H > hi {
					hi = c5m[j].H
				}
				if c5m[j].L < lo {
					lo = c5m[j].L
				}
			}
			hh[i] = hi
			ll[i] = lo
		}
		if n == 24 {
			ind.hh24, ind.ll24 = hh, ll
		} else {
			ind.hh48, ind.ll48 = hh, ll
		}
	}
	if len(c1h) > 50 {
		ind.regimes = computeRegimes(c1h, c5m)
	}
	return ind
}

func runTrend(ind *Indicators, cfg Config) []Trade {
	c := ind.candles
	n := len(c)
	if n < 60 {
		return nil
	}
	tpMult := 0.0
	if cfg.Exit == "tp2r" {
		tpMult = 2.0
	} else if cfg.Exit == "tp3r" {
		tpMult = 3.0
	} else if cfg.Exit == "tp4r" {
		tpMult = 4.0
	}
	useEmaExit := cfg.Exit == "trail" || tpMult > 0

	type Pos struct {
		dir      string
		entry    float64
		entryIdx int
		entryTs  int64
		peak     float64
		trough   float64
	}
	var pos *Pos
	var tr []Trade
	start := 60

	for i := start; i < n; i++ {
		if pos != nil {
			if ind.atrP[i] <= 0 {
				continue
			}
			sl := cfg.SlATR * ind.atrP[i]
			if sl < 1.0 {
				sl = 1.0
			}
			if c[i].H > pos.peak {
				pos.peak = c[i].H
			}
			if c[i].L < pos.trough {
				pos.trough = c[i].L
			}

			if pos.dir == "buy" {
				var stop float64
				if tpMult > 0 {
					stop = pos.entry * (1.0 - sl/100.0)
				} else {
					stop = pos.peak * (1.0 - sl/100.0)
				}
				if c[i].L <= stop {
					pnl := (stop/pos.entry - 1.0) * 100.0 * lev - fee
					tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
				if tpMult > 0 {
					tp := tpMult * sl
					if c[i].H >= pos.entry*(1.0+tp/100.0) {
						pnl := tp * lev - fee
						tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
						pos = nil
						continue
					}
				}
				if useEmaExit && c[i].C < ind.ema20[i] {
					pnl := (c[i].C/pos.entry - 1.0) * 100.0 * lev
					tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
			} else {
				var stop float64
				if tpMult > 0 {
					stop = pos.entry * (1.0 + sl/100.0)
				} else {
					stop = pos.trough * (1.0 + sl/100.0)
				}
				if c[i].H >= stop {
					pnl := (pos.entry - stop) / pos.entry * 100.0 * lev - fee
					tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
				if tpMult > 0 {
					tp := tpMult * sl
					if c[i].L <= pos.entry*(1.0-tp/100.0) {
						pnl := tp * lev - fee
						tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
						pos = nil
						continue
					}
				}
				if useEmaExit && c[i].C > ind.ema20[i] {
					pnl := (1.0 - c[i].C/pos.entry) * 100.0 * lev
					tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
			}
			if (i-pos.entryIdx)*5 > cfg.MaxHold {
				var pnl float64
				if pos.dir == "buy" {
					pnl = (c[i].C/pos.entry - 1.0) * 100.0 * lev
				} else {
					pnl = (1.0 - c[i].C/pos.entry) * 100.0 * lev
				}
				tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
				pos = nil
			}
			continue
		}

		// === 入场 ===
		if ind.atrP[i] <= 0 || ind.atrP[i] > 5.0 {
			continue
		}
		var buyOK, sellOK bool
		switch cfg.Entry {
		case "mom":
			buyOK = c[i].C > ind.ema20[i] && ind.rsi[i] > 50
			sellOK = c[i].C < ind.ema20[i] && ind.rsi[i] < 50
		case "don24":
			buyOK = ind.hh24[i] > 0 && c[i].C > ind.hh24[i]
			sellOK = ind.ll24[i] > 0 && c[i].L > 0 && c[i].C < ind.ll24[i]
		case "don48":
			buyOK = ind.hh48[i] > 0 && c[i].C > ind.hh48[i]
			sellOK = ind.ll48[i] > 0 && c[i].C < ind.ll48[i]
		case "emaX":
			buyOK = ind.ema9[i] > ind.ema21[i] && c[i].C > ind.ema21[i]
			sellOK = ind.ema9[i] < ind.ema21[i] && c[i].C < ind.ema21[i]
		}
		// 顺势regime: bull只多 / bear只空 / range不交易
		if len(ind.regimes) > i {
			r := ind.regimes[i]
			if r != "bull" {
				buyOK = false
			}
			if r != "bear" {
				sellOK = false
			}
		} else {
			buyOK = false
			sellOK = false
		}
		if buyOK {
			pos = &Pos{"buy", c[i].C, i, c[i].Ts, c[i].C, c[i].C}
		} else if sellOK {
			pos = &Pos{"sell", c[i].C, i, c[i].Ts, c[i].C, c[i].C}
		}
	}
	return tr
}

func calcCoinRes(sym, cat string, trades []Trade, cutoff int64) CoinRes {
	res := CoinRes{sym: sym, cat: cat, trainPF: -1, oosPF: -1, fullPF: -1}
	if len(trades) == 0 {
		return res
	}
	var trTrain, trOOS []Trade
	for _, t := range trades {
		if t.EntryTs < cutoff {
			trTrain = append(trTrain, t)
		} else {
			trOOS = append(trOOS, t)
		}
	}
	acc := func(ts []Trade) (float64, float64, float64, int) {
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
				return ws, ls, 99.0, len(ts)
			}
			return ws, ls, 0, len(ts)
		}
		return ws, ls, ws / ls, len(ts)
	}
	res.wFull, res.lFull, res.fullPF, res.nFull = acc(trades)
	res.wTrain, res.lTrain, res.trainPF, res.nTrain = acc(trTrain)
	res.wOos, res.lOos, res.oosPF, res.nOos = acc(trOOS)
	return res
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

func loadInstruments(path string) map[string]string {
	m := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	var raw struct {
		Data []struct {
			InstId       string `json:"instId"`
			InstCategory string `json:"instCategory"`
		} `json:"data"`
	}
	json.NewDecoder(f).Decode(&raw)
	for _, e := range raw.Data {
		m[e.InstId] = e.InstCategory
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
