package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
)

type Candle struct{ Ts int64; O, H, L, C float64 }
type Trade struct{ Dir string; Entry float64; PnLPct float64 }

func main() {
	useRegime := os.Getenv("REGIME") == "1"
	allCat := os.Getenv("ALLCAT") == "1"
	holdMin := 30
	if v := os.Getenv("HOLD"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			holdMin = n
		}
	}
	dev := 2.5
	if v := os.Getenv("DEV"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			dev = f
		}
	}
	rsiL, rsiS := 15, 60
	if v := os.Getenv("RSI_L"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			rsiL = n
		}
	}
	if v := os.Getenv("RSI_S"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			rsiS = n
		}
	}

	okx := loadInstruments("C:/Users/YOULI/AppData/Local/Temp/okx_swap.json")
	cache5m := loadCache("scripts/.cache_5m_60d.json")

	syms := make([]string, 0)
	for s := range cache5m {
		if len(cache5m[s]) < 500 {
			continue
		}
		if !allCat && okx[s] != "1" {
			continue
		}
		syms = append(syms, s)
	}
	sort.Strings(syms)

	var gStart int64 = 1 << 62
	for _, c := range cache5m {
		if len(c) > 0 && c[0].Ts < gStart {
			gStart = c[0].Ts
		}
	}
	trainEnd := gStart + 40*86400000
	cache1h := loadCache1HFrom5M(cache5m)

	rt := "无regime过滤"
	if useRegime {
		rt = "有1H regime过滤"
	}
	ct := "仅纯加密"
	if allCat {
		ct = "全类别418币"
	}
	fmt.Printf("=== Walk-Forward [%s | %s | dev%.1f RSI%d/%d 持仓%dmin] ===\n", rt, ct, dev, rsiL, rsiS, holdMin)
	fmt.Printf("纯加密币: %d | 训练期=前40天选币 | 验证期=后20天OOS\n\n", len(syms))

	// 训练期选币
	picked := make(map[string]bool)
	nTrain := 0
	for _, sym := range syms {
		tr := filtTs(cache5m[sym], 0, trainEnd)
		if len(tr) < 500 {
			continue
		}
		var rg []string
		if useRegime {
			if cReg, ok := cache1h[sym]; ok && len(cReg) >= 50 {
				rg = computeRegimes(cReg, tr)
			}
		}
		td := runMR(tr, dev, dev, 12, 8, 7, rsiL, rsiS, holdMin, 5, 8, rg)
		if len(td) < 5 {
			continue
		}
		nTrain++
		if pfOf(td) >= 1.4 {
			picked[sym] = true
		}
	}
	fmt.Printf("[训练期] 有效币 %d, 选中 PF>=1.4: %d 币\n", nTrain, len(picked))

	// 验证期 OOS
	var oosPicked, oosAll []Trade
	nAct := 0
	type coinPF struct {
		sym    string
		pf     float64
		n      int
		picked bool
	}
	var oosPerCoin []coinPF
	for _, sym := range syms {
		va := filtTs(cache5m[sym], trainEnd, 1<<62)
		if len(va) < 200 {
			continue
		}
		var rg []string
		if useRegime {
			if cReg, ok := cache1h[sym]; ok && len(cReg) >= 50 {
				rg = computeRegimes(cReg, va)
			}
		}
		td := runMR(va, dev, dev, 12, 8, 7, rsiL, rsiS, holdMin, 5, 8, rg)
		if len(td) == 0 {
			continue
		}
		oosAll = append(oosAll, td...)
		vpf := pfOf(td)
		if len(td) >= 5 {
			oosPerCoin = append(oosPerCoin, coinPF{sym, vpf, len(td), picked[sym]})
		}
		if picked[sym] {
			oosPicked = append(oosPicked, td...)
			nAct++
		}
	}

	pfP, pfA := pfOf(oosPicked), pfOf(oosAll)
	fmt.Printf("\n================ OOS 结果 ================\n")
	fmt.Printf("%-26s %8s %8s %8s\n", "组别", "PF", "笔数", "日均")
	fmt.Printf("%-26s %8.3f %8d %8.0f\n", "训练选中币->OOS", pfP, len(oosPicked), float64(len(oosPicked))/20.0)
	fmt.Printf("%-26s %8.3f %8d %8.0f\n", "全部币->OOS(对照)", pfA, len(oosAll), float64(len(oosAll))/20.0)
	fmt.Printf("\n选中币验证期有交易: %d/%d\n", nAct, len(picked))
	fmt.Printf("筛选增益: %+.3f PF\n\n", pfP-pfA)

	// 验证期(OOS)真实达标币统计
	sort.Slice(oosPerCoin, func(i, j int) bool { return oosPerCoin[i].pf > oosPerCoin[j].pf })
	var o14, o15, o16, o14picked int
	for _, c := range oosPerCoin {
		if c.pf >= 1.4 {
			o14++
			if c.picked {
				o14picked++
			}
		}
		if c.pf >= 1.5 {
			o15++
		}
		if c.pf >= 1.6 {
			o16++
		}
	}
	fmt.Printf("=== 验证期(OOS)真实达标 ===\n")
	fmt.Printf("有效币(>=5笔): %d\n", len(oosPerCoin))
	fmt.Printf("OOS PF>=1.4: %d 币 | >=1.5: %d | >=1.6: %d\n", o14, o15, o16)
	fmt.Printf("其中被训练期选中的: %d/%d (命中率%.1f%%)\n", o14picked, o14, float64(o14picked)/float64(o14)*100)
	fmt.Printf("训练期选中数: %d -> 验证期仍>=1.4: %d (存活率%.1f%%)\n\n",
		len(picked), o14picked, float64(o14picked)/float64(len(picked))*100)
	fmt.Printf("--- OOS PF>=1.4 前30币 ---\n")
	shown := 0
	for _, c := range oosPerCoin {
		if c.pf < 1.4 || shown >= 30 {
			break
		}
		tag := ""
		if c.picked {
			tag = " [训练期已选]"
		}
		fmt.Printf("%-22s OOS_PF=%.3f %4d笔%s\n", c.sym, c.pf, c.n, tag)
		shown++
	}
	fmt.Println()

	f, _ := os.Create("scripts/wf_oos_pf14.json")
	defer f.Close()
	minN := 20
	if v := os.Getenv("MIN_N"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			minN = n
		}
	}
	var list []string
	var lowSample int
	for _, c := range oosPerCoin {
		if c.pf >= 1.4 {
			if c.n < minN {
				lowSample++
				continue
			}
			list = append(list, c.sym)
		}
	}
	json.NewEncoder(f).Encode(list)
	fmt.Printf("OOS PF>=1.4 且样本>=%d笔: %d币 (剔除小样本%d币)\n", minN, len(list), lowSample)
	fmt.Printf("名单已存 scripts/wf_oos_pf14.json\n\n")
	fmt.Printf("--- 入选币明细 ---\n")
	for _, c := range oosPerCoin {
		if c.pf >= 1.4 && c.n >= minN {
			fmt.Printf("%-22s OOS_PF=%7.3f %4d笔\n", c.sym, c.pf, c.n)
		}
	}
	if pfP <= 1.0 {
		fmt.Printf("结论: OOS PF<=1, 训练期表现是过拟合\n")
	} else if pfP-pfA > 0.15 {
		fmt.Printf("结论: 筛选有实质增益\n")
	} else if pfP > pfA {
		fmt.Printf("结论: 筛选增益微弱(<0.15), 基本等于噪声\n")
	} else {
		fmt.Printf("结论: 筛选无增益甚至有害\n")
	}
}

func pfOf(tr []Trade) float64 {
	w, l := 0.0, 0.0
	for _, t := range tr {
		if t.PnLPct > 0 {
			w += t.PnLPct
		} else {
			l += -t.PnLPct
		}
	}
	if l <= 0 {
		return 0
	}
	return w / l
}


// runMR 完整出场版: SL/TP + 盈利回撤保护 + 评分器 + 超时硬平
// 对齐实盘 executor.go: ddThresholdLong=2.0 ddThresholdShort=3.0
// ddRatio=max(0.10, 0.50-peak*0.05), gate=40, minHold=5min, maxHold=60min
// 权重 W_PNL25/W_DD25/W_WICK20/W_MOM0/W_OBI15/W_TIME15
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

	const lev = 12.0
	const fee = 0.04
	const gate = 40.0
	const wPnl, wDd, wWick, wMom, wObi, wTime = 25.0, 25.0, 20.0, 0.0, 15.0, 15.0
	const ddThLong, ddThShort = 1.0, 3.0
	const minHoldMin = 5.0
	maxHoldMin := float64(maxH) // [修复] 同步 bt_fullexit: 之前写死60忽略传入参数
	const wickTh = 0.6

	type Pos struct {
		dir   string
		entry float64
		ts    int
		peak  float64
		sl    float64
		tp    float64
	}
	var pos *Pos
	var tr []Trade

	closeAt := func(px float64) {
		var pnl float64
		if pos.dir == "buy" {
			pnl = (px/pos.entry - 1.0) * 100.0 * lev
		} else {
			pnl = (1.0 - px/pos.entry) * 100.0 * lev
		}
		tr = append(tr, Trade{pos.dir, pos.entry, pnl - fee})
		pos = nil
	}

	for i := 20; i < n; i++ {
		if pos != nil {
			heldMin := float64(i-pos.ts) * 5.0

			// 1) SL/TP 硬线(OCO服务端, 最高优先)
			if pos.dir == "buy" {
				if c[i].L <= pos.entry*(1.0-pos.sl/100.0) {
					tr = append(tr, Trade{"buy", pos.entry, -pos.sl*lev - fee})
					pos = nil
					continue
				}
				if c[i].H >= pos.entry*(1.0+pos.tp/100.0) {
					tr = append(tr, Trade{"buy", pos.entry, pos.tp*lev - fee})
					pos = nil
					continue
				}
			} else {
				if c[i].H >= pos.entry*(1.0+pos.sl/100.0) {
					tr = append(tr, Trade{"sell", pos.entry, -pos.sl*lev - fee})
					pos = nil
					continue
				}
				if c[i].L <= pos.entry*(1.0-pos.tp/100.0) {
					tr = append(tr, Trade{"sell", pos.entry, pos.tp*lev - fee})
					pos = nil
					continue
				}
			}

			// 当前浮盈%(未杠杆, 对齐实盘pnlPct口径)
			var pnlPct float64
			if pos.dir == "buy" {
				pnlPct = (c[i].C/pos.entry - 1.0) * 100.0
			} else {
				pnlPct = (1.0 - c[i].C/pos.entry) * 100.0
			}
			if pnlPct > pos.peak {
				pos.peak = pnlPct
			}

			// 2) 盈利回撤保护(硬回撤, 不受minHold限制外的浮盈门槛约束)
			ddTh := ddThLong
			if pos.dir == "sell" {
				ddTh = ddThShort
			}
			if heldMin >= minHoldMin && pos.peak >= ddTh {
				ratio := 0.50 - pos.peak*0.05
				if ratio < 0.10 {
					ratio = 0.10
				}
				if pos.peak > 0 {
					retract := (pos.peak - pnlPct) / pos.peak
					if retract > ratio {
						closeAt(c[i].C)
						continue
					}
				}
			}

			// 3) 超时硬平 60min
			if heldMin >= maxHoldMin {
				closeAt(c[i].C)
				continue
			}

			// 4) 软评分器(需 heldMin>=5 且 pnlPct>=1)
			if heldMin >= minHoldMin && pnlPct >= 1.0 {
				pnlTerm := math.Min(pnlPct, 3.0) / 3.0 * wPnl
				if pnlTerm < 0 {
					pnlTerm = 0
				}
				ddTerm := 0.0
				if pos.peak > 0.5 {
					dd := (pos.peak - pnlPct) / pos.peak
					if dd < 0 {
						dd = 0
					}
					ddTerm = math.Min(dd, 1.0) * wDd
				}
				// wick: 用bar上下影线比例近似实盘RealtimeWickHi/Lo
				wickTerm := 0.0
				rng := c[i].H - c[i].L
				if rng > 0 {
					if pos.dir == "buy" {
						if (c[i].H-math.Max(c[i].O, c[i].C))/rng > wickTh {
							wickTerm = wWick
						}
					} else {
						if (math.Min(c[i].O, c[i].C)-c[i].L)/rng > wickTh {
							wickTerm = wWick
						}
					}
				}
				// mom权重实盘=0, obi回测无盘口数据(跳过, 对齐README已知局限)
				momTerm, obiTerm := 0.0, 0.0
				timeTerm := 0.0
				if heldMin >= 0.5 {
					timeTerm = math.Min(heldMin/maxHoldMin, 1.0) * wTime
				}
				score := pnlTerm + ddTerm + wickTerm + momTerm + obiTerm + timeTerm
				if score > gate {
					closeAt(c[i].C)
					continue
				}
			}
			continue
		}

		// ===== 入场 =====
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
		if buyOK || sellOK {
			dir := "buy"
			slMult := slL
			if sellOK {
				dir = "sell"
				slMult = slS
			}
			sl := slMult * atrP[i]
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
			pos = &Pos{dir: dir, entry: c[i].C, ts: i, peak: 0, sl: sl, tp: tp}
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
