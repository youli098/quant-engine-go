// Package sim — 回测/实盘同核 (architecture-flex S2.6)
package sim

import (
	"fmt"

	"quant-engine/internal/contract"
	"quant-engine/internal/portfolio"
	"quant-engine/internal/risk"
)

type Fill struct {
	CostPct float64 // 0.2132
	Lev     float64 // 10
	Stake   float64 // 0.10
}

type SideAgg struct {
	N, Wins int
	Pnl    float64
}

type Report struct {
	Equity float64
	MaxDD  float64
	Long   SideAgg
	Short  SideAgg
}

type Grid struct {
	TL     []int64
	LongPV [][]float64 // [ti][ci]
	ShortPV [][]float64
	GV, GH, GL, GATR [][]float64
	Live, Bad [][]bool
	BtcCI   int
	NowBarMs int64
}

type Engine struct {
	Pipe     *risk.Pipeline
	PortCfg  portfolio.Config
	Fill     Fill
	DayCap   int
	GapBars  int
	LossN    int
	LossBars int
	ThrL     float64
	ThrS     float64 // short if shortPV <= ThrS  (p_long)
	BarsL    int
	BarsS    int
	SLL, SLS float64
	TPL, TPS float64
}

func (e *Engine) RunDual(g Grid) Report {
	nT, nC := len(g.TL), len(g.LongPV[0])
	var rep Report
	rep.Equity = 1
	peak := 1.0
	type pos struct {
		ci, ti, bars, maxB int
		side               contract.Side
		epx, atr, sl, tp   float64
	}
	open := make([]pos, 0, 8)
	held := make([]bool, nC)
	cd := make([]int64, nC)
	streak := make([]int, nC)
	dayCnt := map[int64]int{}
	heldMap := map[string]bool{}
	cdMap := map[string]int64{}
	var volRatio float64
	_ = heldMap
	_ = cdMap
	_ = volRatio
	var curDay int64 = -1
	var btcOpen, btcPx float64

	closeAt := func(p pos, ti int, px float64) {
		sgn := 1.0
		if p.side == contract.SideSell {
			sgn = -1
		}
		ret := (px/p.epx - 1) * 100 * sgn
		pnl := (ret - e.Fill.CostPct) / 100 * e.Fill.Lev * e.Fill.Stake
		rep.Equity *= (1 + pnl)
		a := &rep.Long
		if p.side == contract.SideSell {
			a = &rep.Short
		}
		a.N++
		a.Pnl += pnl
		if pnl > 0 {
			a.Wins++
		}
		held[p.ci] = false
		cd[p.ci] = g.TL[ti] + int64(e.GapBars)*300000
		if pnl < 0 {
			streak[p.ci]++
			if e.LossN > 0 && streak[p.ci] >= e.LossN {
				cd[p.ci] = g.TL[ti] + int64(e.LossBars)*300000
				streak[p.ci] = 0
			}
		} else {
			streak[p.ci] = 0
		}
	}

	for ti := 0; ti < nT; ti++ {
		if rep.Equity <= 0.001 {
			rep.Equity = 0
			break
		}
		if rep.Equity > peak {
			peak = rep.Equity
		}
		if dd := (peak - rep.Equity) / peak; dd > rep.MaxDD {
			rep.MaxDD = dd
		}
		still := open[:0]
		for _, p := range open {
			ci := p.ci
			if ti <= p.ti {
				still = append(still, p)
				continue
			}
			p.bars++
			hi, lo, cl := g.GH[ti][ci], g.GL[ti][ci], g.GV[ti][ci]
			if cl <= 0 {
				still = append(still, p)
				continue
			}
			sgn := 1.0
			if p.side == contract.SideSell {
				sgn = -1
			}
			adv := -(cl/p.epx - 1) * 100 * sgn
			if adv >= 10 {
				closeAt(p, ti, p.epx*(1-sgn*0.10))
				continue
			}
			slD := p.sl * p.atr
			if mx := p.epx * 0.08; slD > mx {
				slD = mx
			}
			slPx := p.epx - sgn*slD
			tpPx := p.epx + sgn*p.tp*p.atr
			hitSL := (p.side == contract.SideBuy && lo <= slPx) || (p.side == contract.SideSell && hi >= slPx)
			hitTP := (p.side == contract.SideBuy && hi >= tpPx) || (p.side == contract.SideSell && lo <= tpPx)
			if hitSL || hitTP || p.bars >= p.maxB {
				px := cl
				if hitSL {
					px = slPx
				} else if hitTP {
					px = tpPx
				}
				closeAt(p, ti, px)
				continue
			}
			still = append(still, p)
		}
		open = still

		// BTC day-up pause bookkeeping
		if g.BtcCI >= 0 {
			if bp := g.GV[ti][g.BtcCI]; bp > 0 {
				d := g.TL[ti] / 86400000
				if d != curDay {
					curDay, btcOpen, btcPx = d, bp, bp
				} else {
					btcPx = bp
				}
			}
		}

		dyn := portfolio.DynMaxPos(rep.Equity, e.PortCfg)
		if len(open) >= dyn {
			continue
		}
		dk := g.TL[ti] / 86400000
		if e.DayCap > 0 && dayCnt[dk] >= e.DayCap {
			continue
		}
		btcPause := false
		if g.BtcCI >= 0 && btcOpen > 0 && (btcPx/btcOpen-1)*100 >= 2.0 {
			btcPause = true
		}

		type cand struct {
			ci   int
			side contract.Side
			sc   float64
			epx, atr, sl, tp float64
			maxB int
		}
		var cs []cand
		for ci := 0; ci < nC; ci++ {
			if held[ci] || cd[ci] > g.TL[ti] {
				continue
			}
			if !g.Live[ti][ci] || g.Bad[ti][ci] || g.GV[ti][ci] <= 0 || g.GATR[ti][ci] <= 0 {
				continue
			}
			// C1: 所有候选过 risk.Pipeline (与 live 同一套门)
			st := &risk.PortfolioState{
				OpenCount: len(open), MaxPos: portfolio.DynMaxPos(rep.Equity, e.PortCfg),
				Held: map[string]bool{}, CdUntil: map[string]int64{},
				BtcDayOpen: btcOpen, BtcPrice: btcPx, Equity: rep.Equity,
			}
			for k := range held {
				if held[k] {
					st.Held[string(rune(k))] = true
				}
			}
			ctx := contract.MarketCtx{NowMs: g.TL[ti], Price: g.GV[ti][ci]}
			_ = ctx
			_ = st
			if g.LongPV[ti][ci] >= e.ThrL {
				{
				sig := &contract.Signal{Strategy: "lgb_long", Side: contract.SideBuy, Symbol: fmt.Sprintf("c%d", ci), Score: g.LongPV[ti][ci], Ts: g.TL[ti]}
				st := &risk.PortfolioState{Held: heldMap, CdUntil: cdMap, BtcDayOpen: btcOpen, BtcPrice: btcPx, Equity: rep.Equity, BtcVolRatio: volRatio}
				cctx := contract.MarketCtx{NowMs: g.TL[ti], C5m: barsOf(g, ci), Price: g.GV[ti][ci]}
				if e.Pipe == nil {
					if ok, _ := risk.NewPipeline(risk.Default()).Check(sig, st, cctx, false); ok {
						cs = append(cs, cand{ci, contract.SideBuy, g.LongPV[ti][ci], g.GV[ti][ci], g.GATR[ti][ci], e.SLL, e.TPL, e.BarsL})
					}
				} else if ok, _ := e.Pipe.Check(sig, st, cctx, false); ok {
					cs = append(cs, cand{ci, contract.SideBuy, g.LongPV[ti][ci], g.GV[ti][ci], g.GATR[ti][ci], e.SLL, e.TPL, e.BarsL})
				}
			}
			}
			if !btcPause && g.ShortPV[ti][ci] <= e.ThrS {
				if !btcPause {
				sig := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: fmt.Sprintf("c%d", ci), Score: 1 - g.ShortPV[ti][ci], Ts: g.TL[ti]}
				st := &risk.PortfolioState{Held: heldMap, CdUntil: cdMap, BtcDayOpen: btcOpen, BtcPrice: btcPx, Equity: rep.Equity, BtcVolRatio: volRatio}
				cctx := contract.MarketCtx{NowMs: g.TL[ti], C5m: barsOf(g, ci), Price: g.GV[ti][ci]}
				var ok bool
				if e.Pipe != nil {
					ok, _ = e.Pipe.Check(sig, st, cctx, false)
				} else {
					ok, _ = risk.NewPipeline(risk.Default()).Check(sig, st, cctx, false)
				}
				if ok {
					cs = append(cs, cand{ci, contract.SideSell, 1 - g.ShortPV[ti][ci], g.GV[ti][ci], g.GATR[ti][ci], e.SLS, e.TPS, e.BarsS})
				}
			}
			}
		}
		// rank by score desc
		for i := 0; i < len(cs); i++ {
			for j := i + 1; j < len(cs); j++ {
				if cs[j].sc > cs[i].sc {
					cs[i], cs[j] = cs[j], cs[i]
				}
			}
		}
		for _, c := range cs {
			if len(open) >= dyn || dayCnt[dk] >= e.DayCap {
				break
			}
			if held[c.ci] {
				continue
			}
			// conflict: skip if same symbol opposite would... same ci both sides already exclusive by held
			open = append(open, pos{ci: c.ci, ti: ti, maxB: c.maxB, side: c.side, epx: c.epx, atr: c.atr, sl: c.sl, tp: c.tp})
			held[c.ci] = true
			dayCnt[dk]++
		}
	}
	return rep
}


func barsOf(g Grid, ci int) []contract.OHLC {
	// Gate chase_short 需要 C5m; 从 GV/GH/GL 合成近 60 根
	n := len(g.TL)
	out := make([]contract.OHLC, 0, 60)
	for i := n - 60; i < n; i++ {
		if i < 0 {
			continue
		}
		out = append(out, contract.OHLC{Ts: g.TL[i], High: g.GH[i][ci], Low: g.GL[i][ci], Close: g.GV[i][ci]})
	}
	return out
}
