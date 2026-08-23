package main

// MR均值回归参数寻优 (60天, 当前160币白名单)
// 基线 = 引擎实盘参数: dev2.5 / RSI15-60 / SL12x8xATR(floor3) / TP7xATR(cap8) / 30min / ATR>5不进 / 1H regime挡逆势
// 未来函数已修: regime只用已收盘1H K线
// 验证: 前40天训练 / 后20天OOS, 双期PF>=1.4为稳健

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
	Name     string
	DevL     float64
	DevS     float64
	SlL      float64
	SlS      float64
	TpM      float64
	TpCap    float64
	RsiL     int
	RsiS     int
	MaxH     int // 分钟
	AtrMax   float64
	UseReg   bool
	IsBase   bool
}

type CoinRes struct {
	sym                string
	wFull, lFull       float64
	wTrain, lTrain     float64
	wOos, lOos         float64
	trainPF, oosPF, fullPF float64
	nTrain, nOos, nFull    int
}

type Indicators struct {
	candles []Candle
	ema20   []float64
	rsi     []float64
	atrP    []float64
	regimes []string
}

const lev = 12.0
const fee = 0.04

func main() {
	cache5m := loadCache("scripts/.cache_5m_60d.json")
	cache1h := loadCache1HFrom5M(cache5m)

	// 当前160币白名单 (今天前端trend160分类 = MR选出)
	wl := loadWhitelist("scripts/trend160_whitelist.txt")

	syms := make([]string, 0)
	for _, s := range wl {
		full := s + "-USDT-SWAP"
		if c, ok := cache5m[full]; ok && len(c) >= 500 {
			syms = append(syms, full)
		}
	}
	sort.Strings(syms)

	var gStart int64 = 1 << 62
	for _, s := range syms {
		if c := cache5m[s]; len(c) > 0 && c[0].Ts < gStart {
			gStart = c[0].Ts
		}
	}
	cutoff := gStart + 40*86400000

	configs := buildConfigs()

	fmt.Printf("=== MR均值回归参数寻优 (60天, 当前白名单%d币, %d配置) ===\n", len(syms), len(configs))
	fmt.Printf("基线(引擎实盘): dev2.5 / RSI15-60 / SL12&8xATR(floor3) / TP7xATR(cap8) / 30min / regime挡逆势\n")
	fmt.Printf("入场: 偏离EMA20达dev x ATR%% 且 RSI超买超卖 | 杠%.0fx 费%.2f\n", lev, fee)
	fmt.Printf("训练: 前40天 | OOS: 后20天 | 稳健=双期PF>=1.4 (训练>=5笔,OOS>=3笔)\n")
	fmt.Printf("注意: 白名单本身是用MR全期选出的, 本表存在选择偏差, 双期稳健列更可信\n\n", )

	allRes := make([][]CoinRes, len(configs))

	for _, sym := range syms {
		ind := precompute(cache5m[sym], cache1h[sym])
		if ind == nil {
			continue
		}
		for ci, cfg := range configs {
			trades := runMR(ind, cfg)
			res := calcCoinRes(sym, trades, cutoff)
			allRes[ci] = append(allRes[ci], res)
		}
	}

	type Summary struct {
		ci          int
		overallPF   float64
		full14      int
		strict14    int
		totalTrades int
	}
	sums := make([]Summary, 0, len(configs))
	for ci := range configs {
		var w, l float64
		full14, strict14, total := 0, 0, 0
		for _, r := range allRes[ci] {
			w += r.wFull
			l += r.lFull
			total += r.nFull
			if r.fullPF >= 1.4 && r.nFull >= 5 {
				full14++
			}
			if r.trainPF >= 1.4 && r.oosPF >= 1.4 && r.nTrain >= 5 && r.nOos >= 3 {
				strict14++
			}
		}
		pf := 0.0
		if l > 0 {
			pf = w / l
		}
		sums = append(sums, Summary{ci, pf, full14, strict14, total})
	}

	// 基线指标
	for ci := range configs {
		if configs[ci].IsBase {
			s := sums[ci]
			fmt.Printf("[基线] %s: 整体PF=%.3f 总%d笔 PF>=1.4全期=%d币 双期稳健=%d币\n\n",
				configs[ci].Name, s.overallPF, s.totalTrades, s.full14, s.strict14)
		}
	}

	sorted := make([]Summary, len(sums))
	copy(sorted, sums)
	sort.Slice(sorted, func(a, b int) bool {
		if sorted[a].strict14 != sorted[b].strict14 {
			return sorted[a].strict14 > sorted[b].strict14
		}
		if sorted[a].full14 != sorted[b].full14 {
			return sorted[a].full14 > sorted[b].full14
		}
		return sorted[a].overallPF > sorted[b].overallPF
	})

	fmt.Printf("%-52s %8s %7s %8s %8s\n", "配置", "整体PF", "总笔数", "PF14全期", "双期稳健")
	fmt.Println(strings.Repeat("-", 98))
	for _, s := range sorted[:30] {
		mark := ""
		if configs[s.ci].IsBase {
			mark = " <--基线"
		}
		fmt.Printf("%-52s %8.3f %7d %8d %8d%s\n",
			configs[s.ci].Name, s.overallPF, s.totalTrades, s.full14, s.strict14, mark)
	}
	// 基线排名
	for rank, s := range sorted {
		if configs[s.ci].IsBase {
			fmt.Printf("基线排名: %d/%d\n", rank+1, len(sorted))
		}
	}

	// 最优配置明细
	best := sorted[0]
	bestCfg := configs[best.ci]
	res := allRes[best.ci]
	sort.Slice(res, func(a, b int) bool { return res[a].fullPF > res[b].fullPF })

	fmt.Printf("\n=== 最优配置: %s ===\n", bestCfg.Name)
	fmt.Printf("整体PF: %.3f | PF>=1.4(全期,>=5笔): %d币 | 双期稳健: %d币 | 总%d笔\n\n",
		best.overallPF, best.full14, best.strict14, best.totalTrades)

	fmt.Printf("%-4s %-22s %8s %8s %8s %5s %5s\n", "#", "币种", "全期PF", "训练PF", "OOS PF", "笔数", "OOS笔")
	limit := 30
	if len(res) < limit {
		limit = len(res)
	}
	for i := 0; i < limit; i++ {
		r := res[i]
		strict := ""
		if r.trainPF >= 1.4 && r.oosPF >= 1.4 && r.nTrain >= 5 && r.nOos >= 3 {
			strict = "★双期"
		}
		fmt.Printf("%-4d %-22s %8.3f %8.3f %8.3f %5d %5d %s\n",
			i+1, r.sym, r.fullPF, r.trainPF, r.oosPF, r.nFull, r.nOos, strict)
	}

	// 保存最优参数
	bestJSON, _ := json.MarshalIndent(map[string]interface{}{
		"name": bestCfg.Name, "devL": bestCfg.DevL, "devS": bestCfg.DevS,
		"slL": bestCfg.SlL, "slS": bestCfg.SlS, "tpM": bestCfg.TpM, "tpCap": bestCfg.TpCap,
		"rsiL": bestCfg.RsiL, "rsiS": bestCfg.RsiS, "maxHoldMin": bestCfg.MaxH,
		"atrMax": bestCfg.AtrMax, "regimeFilter": bestCfg.UseReg,
		"result": map[string]interface{}{"overallPF": best.overallPF, "full14": best.full14, "strict14": best.strict14},
	}, "", "  ")
	os.WriteFile("scripts/mr_opt_params.json", bestJSON, 0644)
	fmt.Printf("\n最优参数已保存: scripts/mr_opt_params.json\n")
}

func buildConfigs() []Config {
	var cfgs []Config
	base := Config{
		Name: "BASE引擎当前:dev2.5|RSI15-60|SL12/8|TP7cap8|30min|regime",
		DevL: 2.5, DevS: 2.5, SlL: 12, SlS: 8, TpM: 7, TpCap: 8,
		RsiL: 15, RsiS: 60, MaxH: 30, AtrMax: 5, UseReg: true, IsBase: true,
	}
	cfgs = append(cfgs, base)

	for _, dev := range []float64{2.0, 2.5, 3.0} {
		for _, rsiPair := range []struct{ l, s int }{{15, 60}, {20, 55}} {
			for _, sl := range []float64{8, 12} {
				for _, tp := range []float64{5, 7, 9} {
					for _, cap := range []float64{8, 12} {
						for _, hold := range []int{30, 60} {
							for _, reg := range []bool{true, false} {
								name := fmt.Sprintf("dev%.1f|RSI%d-%d|SL%.0f|TP%.0fcap%.0f|%dmin|%s",
									dev, rsiPair.l, rsiPair.s, sl, tp, cap, hold,
									map[bool]string{true: "regime", false: "无过滤"}[reg])
								cfgs = append(cfgs, Config{
									Name: name, DevL: dev, DevS: dev, SlL: sl, SlS: sl,
									TpM: tp, TpCap: cap, RsiL: rsiPair.l, RsiS: rsiPair.s,
									MaxH: hold, AtrMax: 5, UseReg: reg,
								})
							}
						}
					}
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
		ema20:   ema(cls, 20),
		rsi:     rsiF(cls, 14),
		atrP:    atrPct(c5m, 14),
	}
	if len(c1h) > 50 {
		ind.regimes = computeRegimes(c1h, c5m)
	}
	return ind
}

func runMR(ind *Indicators, cfg Config) []Trade {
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
			sl := ind.atrP[i] * cfg.SlL
			if pos.dir == "sell" {
				sl = ind.atrP[i] * cfg.SlS
			}
			if sl < 3 {
				sl = 3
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
					pnl = -sl*lev - fee
					tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
				if c[i].H >= pos.entry*(1.0+tp/100.0) {
					pnl = tp*lev - fee
					tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
			} else {
				if c[i].H >= pos.entry*(1.0+sl/100.0) {
					pnl = -sl*lev - fee
					tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
				if c[i].L <= pos.entry*(1.0-tp/100.0) {
					pnl = tp*lev - fee
					tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
					pos = nil
					continue
				}
			}
			if cfg.MaxH > 0 && (i-pos.entryIdx)*5 > cfg.MaxH {
				if pos.dir == "buy" {
					pnl = (c[i].C/pos.entry - 1.0) * 100.0 * lev
				} else {
					pnl = (1.0 - c[i].C/pos.entry) * 100.0 * lev
				}
				tr = append(tr, Trade{pos.dir, pos.entryTs, c[i].Ts, pnl})
				pos = nil
				continue
			}
			continue
		}
		if ind.ema20[i] <= 0 || ind.atrP[i] <= 0 {
			continue
		}
		if cfg.AtrMax > 0 && ind.atrP[i] > cfg.AtrMax {
			continue
		}
		dev := (c[i].C - ind.ema20[i]) / ind.ema20[i] * 100
		rsiV := ind.rsi[i]

		buyOK := dev < -cfg.DevL*ind.atrP[i] && rsiV < float64(cfg.RsiL)
		sellOK := dev > cfg.DevS*ind.atrP[i] && rsiV > float64(cfg.RsiS)

		if cfg.UseReg && len(ind.regimes) > i {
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

func calcCoinRes(sym string, trades []Trade, cutoff int64) CoinRes {
	res := CoinRes{sym: sym, trainPF: -1, oosPF: -1, fullPF: -1}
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

func loadWhitelist(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "无法读取白名单: %v\n", err)
		os.Exit(1)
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
