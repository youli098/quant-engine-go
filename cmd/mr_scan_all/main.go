package main

// 用寻优出的最优MR参数扫描全市场418币
// 参数: dev2.5 / RSI20-55 / SL12xATR(floor3) / TP5xATR(cap8) / 60min / ATR>5不进 / 1H regime挡逆势
// 输出: PF>=1.4币数(全期/双期稳健), 与旧160白名单的重合度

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

type CoinRes struct {
	sym                    string
	cat                    string
	inOld                  bool
	wFull, lFull           float64
	wTrain, lTrain         float64
	wOos, lOos             float64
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

// 最优参数 (来自mr_sweep160寻优)
const (
	pDevL  = 2.5
	pDevS  = 2.5
	pSlL   = 12.0
	pSlS   = 12.0
	pTpM   = 5.0
	pTpCap = 8.0
	pRsiL  = 20
	pRsiS  = 55
	pMaxH  = 60
	pAtrMax = 5.0
	lev    = 12.0
	fee    = 0.04
)

func main() {
	cache5m := loadCache("scripts/.cache_5m_60d.json")
	cache1h := loadCache1HFrom5M(cache5m)
	okx := loadInstruments("C:/Users/YOULI/AppData/Local/Temp/okx_swap.json")
	oldWL := loadWhitelistSet("scripts/trend160_whitelist.txt")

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

	fmt.Printf("=== 全市场MR扫描 (最优参数, 60天, %d币) ===\n", len(syms))
	fmt.Printf("参数: dev%.1f / RSI%d-%d / SL%.0fxATR(floor3) / TP%.0fxATR(cap%.0f) / %dmin / ATR>%.0f不进 / regime挡逆势 / 杠%.0fx费%.2f\n",
		pDevL, pRsiL, pRsiS, pSlL, pTpM, pTpCap, pMaxH, pAtrMax, lev, fee)
	fmt.Printf("训练: 前40天 | OOS: 后20天 | 稳健=双期PF>=1.4 (训练>=5笔,OOS>=3笔)\n\n")

	var all []CoinRes
	for _, sym := range syms {
		ind := precompute(cache5m[sym], cache1h[sym])
		if ind == nil {
			continue
		}
		trades := runMR(ind)
		res := calcCoinRes(sym, okx[sym], trades, cutoff)
		base := strings.TrimSuffix(sym, "-USDT-SWAP")
		res.inOld = oldWL[base]
		all = append(all, res)
	}

	var w, l float64
	full14, full14c, strict14, strict14c := 0, 0, 0, 0
	inOld14, inOldStrict, new14, newStrict := 0, 0, 0, 0
	for _, r := range all {
		w += r.wFull
		l += r.lFull
		if r.fullPF >= 1.4 && r.nFull >= 5 {
			full14++
			if r.cat == "1" {
				full14c++
			}
			if r.inOld {
				inOld14++
			} else {
				new14++
			}
		}
		if r.trainPF >= 1.4 && r.oosPF >= 1.4 && r.nTrain >= 5 && r.nOos >= 3 {
			strict14++
			if r.cat == "1" {
				strict14c++
			}
			if r.inOld {
				inOldStrict++
			} else {
				newStrict++
			}
		}
	}
	pf := 0.0
	if l > 0 {
		pf = w / l
	}

	fmt.Printf("整体PF: %.3f\n", pf)
	fmt.Printf("PF>=1.4 (全期,>=5笔): %d币 (纯加密%d, 美股代币为主其余)\n", full14, full14c)
	fmt.Printf("  其中在旧160名单内: %d币 | 名单外新增: %d币\n", inOld14, new14)
	fmt.Printf("双期稳健PF>=1.4: %d币 (纯加密%d)\n", strict14, strict14c)
	fmt.Printf("  其中在旧160名单内: %d币 | 名单外新增: %d币\n\n", inOldStrict, newStrict)

	sort.Slice(all, func(a, b int) bool { return all[a].fullPF > all[b].fullPF })

	fmt.Printf("%-4s %-22s %8s %8s %8s %5s %5s %-4s %s\n", "#", "币种", "全期PF", "训练PF", "OOS PF", "笔数", "OOS笔", "分类", "标记")
	limit := len(all)
	for i := 0; i < limit; i++ {
		r := all[i]
		if r.fullPF < 1.2 && i > 60 {
			break
		}
		strict := ""
		if r.trainPF >= 1.4 && r.oosPF >= 1.4 && r.nTrain >= 5 && r.nOos >= 3 {
			strict = "★双期"
		}
		oldMark := ""
		if !r.inOld {
			oldMark = "新"
		}
		fmt.Printf("%-4d %-22s %8.3f %8.3f %8.3f %5d %5d %-4s %s%s\n",
			i+1, r.sym, r.fullPF, r.trainPF, r.oosPF, r.nFull, r.nOos, catName(r.cat), strict, oldMark)
	}

	// 保存新名单
	var listAll, listStrict []string
	for _, r := range all {
		if r.fullPF >= 1.4 && r.nFull >= 5 {
			listAll = append(listAll, strings.TrimSuffix(r.sym, "-USDT-SWAP"))
		}
		if r.trainPF >= 1.4 && r.oosPF >= 1.4 && r.nTrain >= 5 && r.nOos >= 3 {
			listStrict = append(listStrict, strings.TrimSuffix(r.sym, "-USDT-SWAP"))
		}
	}
	os.WriteFile("scripts/mr_pf14_all.txt", []byte(strings.Join(listAll, ",")), 0644)
	os.WriteFile("scripts/mr_pf14_strict.txt", []byte(strings.Join(listStrict, ",")), 0644)
	fmt.Printf("\n已保存: scripts/mr_pf14_all.txt (%d币全期PF>=1.4)\n", len(listAll))
	fmt.Printf("已保存: scripts/mr_pf14_strict.txt (%d币双期稳健)\n", len(listStrict))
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

func runMR(ind *Indicators) []Trade {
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
			sl := ind.atrP[i] * pSlL
			if pos.dir == "sell" {
				sl = ind.atrP[i] * pSlS
			}
			if sl < 3 {
				sl = 3
			}
			tp := ind.atrP[i] * pTpM
			if tp < 2 {
				tp = 2
			}
			if tp > pTpCap {
				tp = pTpCap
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
			if pMaxH > 0 && (i-pos.entryIdx)*5 > pMaxH {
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
		if pAtrMax > 0 && ind.atrP[i] > pAtrMax {
			continue
		}
		dev := (c[i].C - ind.ema20[i]) / ind.ema20[i] * 100
		rsiV := ind.rsi[i]

		buyOK := dev < -pDevL*ind.atrP[i] && rsiV < float64(pRsiL)
		sellOK := dev > pDevS*ind.atrP[i] && rsiV > float64(pRsiS)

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
		return ws, ls, ws/ls, len(ts)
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

func loadWhitelistSet(path string) map[string]bool {
	m := make(map[string]bool)
	data, err := os.ReadFile(path)
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(data), "\n") {
		for _, c := range strings.Split(line, ",") {
			c = strings.TrimSpace(c)
			if c != "" {
				m[c] = true
			}
		}
	}
	return m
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
