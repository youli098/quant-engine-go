package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
)

type Candle struct{ Ts int64; O, H, L, C float64 }
type Trade struct{ Dir string; Entry float64; PnLPct float64 }

func main() {
	useRegime := os.Getenv("REGIME") != "0" // 默认开过滤
	allCat := os.Getenv("ALLCAT") == "1"    // 默认只纯加密币

	okx := loadInstruments("C:/Users/YOULI/AppData/Local/Temp/okx_swap.json")
	cache5m := loadCache("scripts/.cache_5m_180d.json")

	targets := []string{"BTC-USDT-SWAP", "ETH-USDT-SWAP"}
	syms := make([]string, 0)
	for _, t := range targets {
		if len(cache5m[t]) >= 500 {
			syms = append(syms, t)
		} else {
			fmt.Printf("WARN: %s 数据不足 (%d bars)\n", t, len(cache5m[t]))
		}
	}
	_ = allCat
	_ = okx

	// 三段 walk-forward: 180天切成3个独立窗口, 每段 40天训练 + 20天验证
	// gStart 只看 BTC/ETH(不受其他币影响)
	var gStart int64 = 1 << 62
	for _, sym := range syms {
		c := cache5m[sym]
		if len(c) > 0 && c[0].Ts < gStart {
			gStart = c[0].Ts
		}
	}
	const day = int64(86400000)
	type Seg struct {
		name              string
		trStart, trEnd    int64
		vaStart, vaEnd    int64
	}
	segs := []Seg{
		{"S1", gStart, gStart + 40*day, gStart + 40*day, gStart + 60*day},
		{"S2", gStart + 60*day, gStart + 100*day, gStart + 100*day, gStart + 120*day},
		{"S3", gStart + 120*day, gStart + 160*day, gStart + 160*day, gStart + 180*day},
	}
	cache1h := loadCache1HFrom5M(cache5m)


	// 每段各自准备数据+regime
	type SegData struct {
		trBTC, vaBTC, trETH, vaETH []Candle
		rgTrBTC, rgVaBTC           []string
		rgTrETH, rgVaETH           []string
	}
	BTC, ETH := "BTC-USDT-SWAP", "ETH-USDT-SWAP"
	segData := make([]SegData, len(segs))
	for si, sg := range segs {
		var sd SegData
		sd.trBTC = filtTs(cache5m[BTC], sg.trStart, sg.trEnd)
		sd.vaBTC = filtTs(cache5m[BTC], sg.vaStart, sg.vaEnd)
		sd.trETH = filtTs(cache5m[ETH], sg.trStart, sg.trEnd)
		sd.vaETH = filtTs(cache5m[ETH], sg.vaStart, sg.vaEnd)
		if useRegime {
			if cR, ok := cache1h[BTC]; ok && len(cR) >= 50 {
				sd.rgTrBTC = computeRegimes(cR, sd.trBTC)
				sd.rgVaBTC = computeRegimes(cR, sd.vaBTC)
			}
			if cR, ok := cache1h[ETH]; ok && len(cR) >= 50 {
				sd.rgTrETH = computeRegimes(cR, sd.trETH)
				sd.rgVaETH = computeRegimes(cR, sd.vaETH)
			}
		}
		segData[si] = sd
		fmt.Printf("%s: BTC训%d/验%d根  ETH训%d/验%d根\n", sg.name,
			len(sd.trBTC), len(sd.vaBTC), len(sd.trETH), len(sd.vaETH))
	}
	fmt.Println()

	rt := "有1H regime过滤"
	if !useRegime {
		rt = "无过滤"
	}
	// 扫入场参数: dev倍数(偏离门槛) x RSI门槛 x 持仓时长
	// 六策略 x 各自参数范围 (只跑纯加密币)
	type SP struct {
		name string
		devs []float64
		rsis [][2]int
	}
	// BTC/ETH 是低波动大币: dev 要小(1.0-3.0), 持仓要长(30-240min)
	strats := []SP{
		{"MR", []float64{1.0, 1.5, 2.0, 2.5, 3.0}, [][2]int{{20, 80}, {25, 75}, {30, 70}, {35, 65}}},
		{"RSI_BB", []float64{1.5, 2.0, 2.5, 3.0}, [][2]int{{20, 80}, {25, 75}, {30, 70}}},
		{"MOM", []float64{0.5, 1.0, 2.0, 3.0}, [][2]int{{50, 50}}},
		{"TREND", []float64{0}, [][2]int{{45, 55}, {50, 50}, {55, 45}}},
		{"SR", []float64{0.3, 0.5, 1.0, 2.0}, [][2]int{{30, 70}, {35, 65}, {40, 60}}},
		{"OBI", []float64{1.0, 2.0, 3.0}, [][2]int{{50, 50}}},
	}
	holdList := []int{30, 60, 120, 240}

	total := 0
	for _, sp := range strats {
		total += len(sp.devs) * len(sp.rsis) * len(holdList)
	}
	fmt.Printf("=== BTC/ETH 专项参数扫描 (walk-forward, %s) ===\n", rt)
	fmt.Printf("目标: BTC + ETH | 训练40天->验证20天OOS | SL12/8 TP7 lev12x | 共%d组\n目标: 两币OOS PF都>=1.5\n\n", total)

	type Res struct {
		strat            string
		dev              float64
		rsiL, rsiS, hold int
		// 每段每币的 OOS PF
		btcPF [3]float64
		ethPF [3]float64
		btcN  [3]int
		ethN  [3]int
		// 汇总
		minAll  float64 // 6个PF(3段x2币)里最小的
		avgAll  float64 // 平均
		nPass   int     // 6个里>=1.5的个数
		totalN  int     // 总笔数
	}
	var results []Res

	done := 0
	for _, sp := range strats {
		for _, dev := range sp.devs {
			for _, rr := range sp.rsis {
				for _, hd := range holdList {
					var r Res
					r.strat, r.dev, r.rsiL, r.rsiS, r.hold = sp.name, dev, rr[0], rr[1], hd
					r.minAll = 1e9
					sum := 0.0
					for si := range segs {
						sd := segData[si]
						bv := runMR(sd.vaBTC, dev, dev, 12, 8, 7, rr[0], rr[1], hd, 5, 8, sd.rgVaBTC, sp.name)
						ev := runMR(sd.vaETH, dev, dev, 12, 8, 7, rr[0], rr[1], hd, 5, 8, sd.rgVaETH, sp.name)
						r.btcPF[si], r.ethPF[si] = pfOf(bv), pfOf(ev)
						r.btcN[si], r.ethN[si] = len(bv), len(ev)
						r.totalN += len(bv) + len(ev)
						for _, pf := range []float64{r.btcPF[si], r.ethPF[si]} {
							if pf < r.minAll {
								r.minAll = pf
							}
							sum += pf
							if pf >= 1.5 {
								r.nPass++
							}
						}
					}
					r.avgAll = sum / 6.0
					results = append(results, r)
					done++
					fmt.Fprintf(os.Stderr, "\r进度 %d/%d %s", done, total, sp.name)
				}
			}
		}
	}
	fmt.Fprintln(os.Stderr)

	// 排序: 优先看6个PF里最小的(木桶), 再看平均
	sort.Slice(results, func(i, j int) bool {
		if results[i].nPass != results[j].nPass {
			return results[i].nPass > results[j].nPass
		}
		return results[i].minAll > results[j].minAll
	})

	fmt.Printf("%-8s %-4s %-8s %-4s | %s | %s | %s | %5s %5s %4s %6s\n",
		"策略", "dev", "RSI", "持仓",
		"S1(BTC/ETH)", "S2(BTC/ETH)", "S3(BTC/ETH)",
		"最低", "平均", "达标", "总笔数")
	fmt.Println(strings.Repeat("-", 132))
	shown := 0
	for _, r := range results {
		if shown >= 35 {
			break
		}
		mark := ""
		if r.nPass == 6 {
			mark = " ★★★全段达标"
		} else if r.nPass >= 5 {
			mark = " ★★5/6"
		} else if r.nPass >= 4 {
			mark = " ★4/6"
		}
		fmt.Printf("%-8s %-4.1f %-8s %-4d | %5.2f/%5.2f | %5.2f/%5.2f | %5.2f/%5.2f | %5.2f %5.2f %d/6 %6d%s\n",
			r.strat, r.dev, fmt.Sprintf("%d/%d", r.rsiL, r.rsiS), r.hold,
			r.btcPF[0], r.ethPF[0], r.btcPF[1], r.ethPF[1], r.btcPF[2], r.ethPF[2],
			r.minAll, r.avgAll, r.nPass, r.totalN, mark)
		shown++
	}

	n6, n5, n4 := 0, 0, 0
	for _, r := range results {
		if r.nPass == 6 {
			n6++
		}
		if r.nPass >= 5 {
			n5++
		}
		if r.nPass >= 4 {
			n4++
		}
	}
	fmt.Printf("\n=== 稳定性统计 (6项 = 3段 x 2币, 每项要求OOS PF>=1.5) ===\n")
	fmt.Printf("6/6 全部达标: %d 组  <- 真正稳定的\n", n6)
	fmt.Printf(">=5/6 达标 : %d 组\n", n5)
	fmt.Printf(">=4/6 达标 : %d 组\n", n4)
	fmt.Printf("总参数组   : %d\n", len(results))

	if n6 == 0 {
		fmt.Printf("\n结论: 没有任何参数组能在3个独立时段让BTC和ETH都>=1.5\n")
		fmt.Printf("      => 之前60天单段测出的'达标'是行情红利, 非稳定alpha\n")
		best := results[0]
		fmt.Printf("\n最好的一组(%d/6达标): %s dev%.1f RSI%d/%d %dmin\n",
			best.nPass, best.strat, best.dev, best.rsiL, best.rsiS, best.hold)
		fmt.Printf("  S1 BTC%.2f ETH%.2f | S2 BTC%.2f ETH%.2f | S3 BTC%.2f ETH%.2f\n",
			best.btcPF[0], best.ethPF[0], best.btcPF[1], best.ethPF[1], best.btcPF[2], best.ethPF[2])
	} else {
		fmt.Printf("\n找到 %d 组在3个时段都稳定的参数!\n", n6)
	}
}

func runMR(c []Candle, devL, devS, slL, slS, tpM float64, rsiL, rsiS, maxH int, atrMax, tpCap float64, regimes []string, strat string) []Trade {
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
	maxHoldMin := float64(maxH)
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

		// ===== 入场 (多策略分派) =====
		if ema20[i] <= 0 || atrP[i] <= 0 {
			continue
		}
		if atrMax > 0 && atrP[i] > atrMax {
			continue
		}
		rsiV := rsi[i]
		var buyOK, sellOK bool

		switch strat {
		case "MR": // 均值回归: 偏离EMA20超过dev倍ATR + RSI极值
			dev := (c[i].C - ema20[i]) / ema20[i] * 100
			buyOK = dev < -devL*atrP[i] && rsiV < float64(rsiL)
			sellOK = dev > devS*atrP[i] && rsiV > float64(rsiS)

		case "RSI_BB": // RSI + 布林带破轨
			if i < 20 {
				continue
			}
			mean, sd := 0.0, 0.0
			for k := i - 19; k <= i; k++ {
				mean += cls[k]
			}
			mean /= 20
			for k := i - 19; k <= i; k++ {
				sd += (cls[k] - mean) * (cls[k] - mean)
			}
			sd = math.Sqrt(sd / 20)
			up, lo := mean+devL*sd, mean-devL*sd // devL 复用为 BB 倍数
			buyOK = c[i].C < lo && rsiV < float64(rsiL)
			sellOK = c[i].C > up && rsiV > float64(rsiS)

		case "MOM": // 动量: N根涨幅超阈值 + 站上均线
			look := 30
			if i < look {
				continue
			}
			mom := (cls[i]/cls[i-look] - 1) * 100
			buyOK = mom > devL && c[i].C > ema20[i]
			sellOK = mom < -devS && c[i].C < ema20[i]

		case "TREND": // 趋势跟随: 价格穿越EMA + RSI方向确认
			buyOK = c[i].C > ema20[i] && rsiV > float64(rsiL)
			sellOK = c[i].C < ema20[i] && rsiV < float64(rsiS)

		case "SR": // 支撑阻力反弹
			win := 50
			if i < win {
				continue
			}
			lo, hi := cls[i-win], cls[i-win]
			for k := i - win + 1; k < i; k++ {
				if cls[k] < lo {
					lo = cls[k]
				}
				if cls[k] > hi {
					hi = cls[k]
				}
			}
			reb := devL / 100.0
			buyOK = c[i].C <= lo*(1+reb) && rsiV < float64(rsiL)
			sellOK = c[i].C >= hi*(1-reb) && rsiV > float64(rsiS)

		case "OBI": // 盘口压力代理: (close-open)/(high-low) 均值
			win := 20
			if i < win {
				continue
			}
			sum, cnt := 0.0, 0
			for k := i - win + 1; k <= i; k++ {
				if c[k].H > c[k].L {
					sum += (c[k].C - c[k].O) / (c[k].H - c[k].L)
					cnt++
				}
			}
			if cnt == 0 {
				continue
			}
			obi := sum / float64(cnt)
			th := devL / 10.0 // devL 复用: 3.0 -> 0.3
			buyOK = obi > th
			sellOK = obi < -th
		}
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

// statsOf 计算胜率/最大回撤/夏普/平均盈亏
// 回撤: 按交易序列累计PnL构建权益曲线, 取最大峰谷回撤(百分点)
// 夏普: 单笔收益均值/标准差 * sqrt(每年交易笔数), 年化按20天样本外推
func statsOf(tr []Trade) (winR, maxDD, sharpe, avgW, avgL float64) {
	if len(tr) == 0 {
		return
	}
	wins, sumW, sumL := 0, 0.0, 0.0
	cum, peak := 0.0, 0.0
	var rets []float64
	for _, t := range tr {
		if t.PnLPct > 0 {
			wins++
			sumW += t.PnLPct
		} else {
			sumL += -t.PnLPct
		}
		cum += t.PnLPct
		if cum > peak {
			peak = cum
		}
		if dd := peak - cum; dd > maxDD {
			maxDD = dd
		}
		rets = append(rets, t.PnLPct)
	}
	winR = float64(wins) / float64(len(tr)) * 100
	if wins > 0 {
		avgW = sumW / float64(wins)
	}
	if len(tr)-wins > 0 {
		avgL = sumL / float64(len(tr)-wins)
	}
	// 夏普
	mean := 0.0
	for _, r := range rets {
		mean += r
	}
	mean /= float64(len(rets))
	varSum := 0.0
	for _, r := range rets {
		varSum += (r - mean) * (r - mean)
	}
	if len(rets) > 1 {
		sd := math.Sqrt(varSum / float64(len(rets)-1))
		if sd > 0 {
			tradesPerYear := float64(len(tr)) / 20.0 * 365.0
			sharpe = mean / sd * math.Sqrt(tradesPerYear)
		}
	}
	return
}

func safeDiv(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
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
