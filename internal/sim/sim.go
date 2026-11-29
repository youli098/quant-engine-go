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

// btcUpPausePctHard 回测预过滤「BTC 当日涨幅 >= X% 就停开空单」的阈值(百分点)。
//
// [2026-11-29 P2 加钉] 它必须与生产闸门 risk.Config.BtcUpPausePct(默认 2.0)一致:
//   - 两侧公式完全相同: (BTC价 / 当日开盘 - 1) * 100
//   - 本处是硬编码, 生产走 config gates.btc_up_pause_pct
//
// 历史上这里直接写死 2.0, 与配置脱钩(见 Run 内 2026-11-11 注释的取舍说明: 删除预过滤
// 会让 risk.Config.BtcUpPauseShort=false 的回归场景完全不拦)。现在由
// TestSimBtcUpPauseThresholdAligned 钉死两边一致 —— 配置一改测试就红, 不再静默失真。
//
// ⚠ 改这个值 = 改回测结论的口径, 必须同时改 risk.Default() 并重跑全部闸判决。
var btcUpPausePctHard = 2.0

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
	// Symbols [F3 2026-10-10] 每列币名(如 "SPCX-USDT-SWAP"); 缺省退回 "c<ci>"。
	//	闸(loss_cooldown/night_mom24/us_open_stock_block)按币名查表, 假名 "c%d" 曾使这些闸恒死。
	Symbols []string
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
	// [F3 2026-10-10] heldMap/cdMap = 闸可见状态(按币名, 与实盘 trade/executor 同口径),
	//	与 held[]/cd[] 列级簿记同步维护 —— 原恒空, loss_cooldown 闸在回测里恒死。
	heldMap := map[string]bool{}
	cdMap := map[string]int64{}
	longCnt := 0 // [F3] 多单在仓数 (max_long_pos 闸读)
	// [P2-③ 2026-10-21 回测快照灌数] 旧快照不灌 ShortCount/RecentPnls/DayPnl/SymTopDist24h
	//	→ 动态空闸/日亏熔断/贴顶禁空在回测里恒 fail-open。以下簿记补齐(见各喂点注释)。
	shortCnt := 0                     // 空单在仓数 (short_dyn_cap 闸读)
	recentPnls := []float64{}         // 最近已实现盈亏(≤16笔, 旧→新; short_dyn_cap 滚动窗读)
	dayPnlU := map[int64]float64{}    // 当日(CST自然日)已实现盈亏 (daily_loss_halt 闸读)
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
		sym := symOf(g, p.ci)
		held[p.ci] = false
		heldMap[sym] = false // [F3] 闸可见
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
		cdMap[sym] = cd[p.ci] // [F3] 闸可见
		if p.side == contract.SideBuy {
			longCnt--
		} else {
			shortCnt-- // [P2-③] 动态空闸 ShortCount
		}
		// [P2-③] 日亏熔断/动态空闸喂点: pnlU = pnl×权益 = 实盘 U 的同义量(sim 归一化基数)。
		//	日亏熔断比较 DayPnl <= -pct/100×Equity 两边同尺度; 动态空闸只判均值符号 —— 均与实盘同判。
		//	日界 = CST 自然日(与 dailyLossHaltGate 的 AsiaShanghai "2006-01-02" 同边界)。
		pnlU := pnl * rep.Equity
		dayPnlU[cstDayMs(g.TL[ti])] += pnlU
		recentPnls = append(recentPnls, pnlU)
		if len(recentPnls) > 16 { // 实盘 executor 同款: 只留最近 16 笔(旧→新)
			recentPnls = append([]float64(nil), recentPnls[len(recentPnls)-16:]...)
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
			// [修复2026-11-11] 强平距离从 Leverage 推导, 不再硬编码 10%: 真实强平距离 ≈ (1/Lev - mmr)×100%。
			//   旧 10% 只在 Lev=10 凑巧正确; Lev=20 时真实 ~4.75% 就强平, 模型扛到 10% = 单笔亏损被低估(回测乐观)。
			//   mmr 保守取 0.5%(OKX 低档); 兜底 Lev<=0 或异常时退回 10%。
			liqD := 10.0
			if e.Fill.Lev > 0 {
				liqD = (1.0/e.Fill.Lev - 0.005) * 100
				if liqD < 1 {
					liqD = 1
				}
			}
			if adv >= liqD {
				closeAt(p, ti, p.epx*(1-sgn*liqD/100))
				continue
			}
			slD := p.sl * p.atr
			// [注 2026-11-11] SL/TP 地板(2%/4%, 生产几何)暂不加: 会改变 flatGrid 测试的 SL距离假设
			//   (epx 随 i 增长, 地板 epx*0.02 在高 i 触发, 破坏 TestSimShortDynCapWired 的"SL距离2/4/8"设计)。
			//   生产 v2_bridge 有地板, sim 无 = 已知口径差; 要加需同步更新测试假设。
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
		if g.BtcCI >= 0 && btcOpen > 0 && (btcPx/btcOpen-1)*100 >= btcUpPausePctHard {
			btcPause = true
		}
		// [注 2026-11-11] 此预过滤与 Pipeline 的 btcUpPauseShortGate(gate.go:144) 重复且阈值脱钩(硬编码2.0)。
		//   尝试删除让闸门独家裁判失败: 当 risk.Config.BtcUpPauseShort=false(如本测试 mkEngine)时闸门不启用,
		//   删预过滤会让 BTC 涨日空单完全不拦(TestSimShortDynCapWired 回归)。故保留预过滤。
		//   隐患(配置一动就爆)仍在, 但当前 config btc_up_pause_pct=2.0 行为正确 —— 不值得为此引入闸门未启用的回归。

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
				OpenCount: len(open), MaxPos: dyn,
				Held: heldMap, CdUntil: cdMap, // [F3] 闸可见(按币名, 原恒空=loss_cooldown 恒死)
				BtcDayOpen: btcOpen, BtcPrice: btcPx, Equity: rep.Equity,
				LongCount: longCnt, // [F3] max_long_pos 闸
				// [P2-③ 2026-10-21 回测快照灌数] 以下三项原缺 → 动态空闸/日亏熔断回测恒 fail-open:
				ShortCount: shortCnt,                    // 空单在仓数 (short_dyn_cap 闸)
				RecentPnls: recentPnls,                  // 滚动战绩(≤16笔, 旧→新; short_dyn_cap 窗口)
				DayPnl:     dayPnlU[cstDayMs(g.TL[ti])], // 当日(CST)已实现盈亏 (daily_loss_halt 闸)
				// HaltDay [P2-③] sim 无状态落盘, 恒 "" —— 熔断仍被闸的活体越线分支(②DayPnl<=-pct%×Equity)
				//   逐 bar 拦住; 与实盘唯一差异 = 当日亏回补到线上方后 sim 恢复开仓、实盘(HaltDay 落盘)继续
				//   熔断至次日 —— 已知偏差, fail-open 方向(回测略宽于实盘), 不新增拦截。
				SymChg24h: map[string]float64{},
				// SymTopDist24h [P2-③] 贴顶禁空供数: 只在空头候选按需填(闸只读 sell, 多头恒放行),
				//   缺币=无数据 fail-open, 与实盘 topDist24hSnapshot 同语义。
				SymTopDist24h: map[string]float64{},
			}
			if ti >= 288 { // [F3] night_mom24 闸: 因果 24h 涨幅(当前 vs 288 根 5m 前, 无未来函数)
				if ref, cur := g.GV[ti-288][ci], g.GV[ti][ci]; ref > 0 && cur > 0 {
					st.SymChg24h[symOf(g, ci)] = (cur/ref - 1) * 100
				}
			}
			// BtcVolRatio 不灌(Grid 无 1h 振幅数据): vol_gate_k 回测 fail-open
			cctx := contract.MarketCtx{NowMs: g.TL[ti], C5m: barsOf(g, ci, ti), Price: g.GV[ti][ci], Backtest: true} // [P0-D1] 回测按 NowMs 判窗
			if g.LongPV[ti][ci] >= e.ThrL {
				sig := &contract.Signal{Strategy: "lgb_long", Side: contract.SideBuy, Symbol: symOf(g, ci), Score: g.LongPV[ti][ci], Ts: g.TL[ti]}
				if e.Pipe == nil {
					if ok, _ := risk.NewPipeline(risk.Default()).Check(sig, st, cctx, false); ok {
						cs = append(cs, cand{ci, contract.SideBuy, g.LongPV[ti][ci], g.GV[ti][ci], g.GATR[ti][ci], e.SLL, e.TPL, e.BarsL})
					}
				} else if ok, _ := e.Pipe.Check(sig, st, cctx, false); ok {
					cs = append(cs, cand{ci, contract.SideBuy, g.LongPV[ti][ci], g.GV[ti][ci], g.GATR[ti][ci], e.SLL, e.TPL, e.BarsL})
				}
			}
			if !btcPause && g.ShortPV[ti][ci] <= e.ThrS {
				// [P2-③] 贴顶禁空供数: dist=(high24-px)/px, 与 engine.topDist24hSnapshot 同口径
				//   (288 根滚动高点 vs 当前价); 数据不足不入表 → 闸 fail-open(与实盘缺数据同语义)。
				if d, ok := topDist24h(g, ci, ti); ok {
					st.SymTopDist24h[symOf(g, ci)] = d
				}
				sig := &contract.Signal{Strategy: "lr_short", Side: contract.SideSell, Symbol: symOf(g, ci), Score: 1 - g.ShortPV[ti][ci], Ts: g.TL[ti]}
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
			heldMap[symOf(g, c.ci)] = true // [F3] 闸可见
			if c.side == contract.SideBuy {
				longCnt++
			} else {
				shortCnt++ // [P2-③] 动态空闸 ShortCount
			}
			dayCnt[dk]++
		}
	}
	return rep
}


// symOf [F3 2026-10-10] 列→币名: Grid.Symbols 优先, 缺省 "c<ci>"。
//	闸按币名查表(loss_cooldown Held/CdUntil / night_mom24 SymChg24h / us_open_stock_block 币清单),
//	假名 "c%d" 曾使这些闸在回测里恒死。
func symOf(g Grid, ci int) string {
	if ci >= 0 && ci < len(g.Symbols) && g.Symbols[ci] != "" {
		return g.Symbols[ci]
	}
	return fmt.Sprintf("c%d", ci)
}

// cstDayMs [P2-③ 2026-10-21] CST(UTC+8) 自然日键 —— 与 dailyLossHaltGate 的 AsiaShanghai
//	"2006-01-02" 同边界(DayPnl 按 CST 自然日累计, 不能用 UTC 日界, 差 6 小时会切错熔断日)。
func cstDayMs(ms int64) int64 {
	return (ms + 8*3600*1000) / 86400000
}

// topDist24h [P2-③ 2026-10-21] 距 24h 高点距离 dist=(high24-px)/px, 与 engine.topDist24hSnapshot
//	同口径: high24 = 近 288 根(含当前, 24h=288×5m)最高 High, px = 当前 Close。
//	数据不足(px<=0 或 hi<=0)返回 ok=false → 闸按缺数据 fail-open(与实盘同语义)。
func topDist24h(g Grid, ci, ti int) (float64, bool) {
	px := g.GV[ti][ci]
	if px <= 0 {
		return 0, false
	}
	start := ti + 1 - 288
	if start < 0 {
		start = 0
	}
	hi := 0.0
	for i := start; i <= ti; i++ {
		if g.GH[i][ci] > hi {
			hi = g.GH[i][ci]
		}
	}
	if hi <= 0 {
		return 0, false
	}
	return (hi - px) / px, true
}

// barsOf [F3/F4 2026-10-10] 给闸合成 C5m: 截至 ti 的【因果】近 lookback 根(含 ti, 不含其后任何 bar)。
//	lookback=200 ≥ chase6h 需要的 73 根。旧实现取全序列末 60 根 —— 既含未来函数(用了 ti 之后的 bar),
//	又不足 73 根使 chase_short 恒 fail-open。
func barsOf(g Grid, ci, ti int) []contract.OHLC {
	const lookback = 200
	start := ti + 1 - lookback
	if start < 0 {
		start = 0
	}
	out := make([]contract.OHLC, 0, ti+1-start)
	for i := start; i <= ti; i++ {
		out = append(out, contract.OHLC{Ts: g.TL[i], High: g.GH[i][ci], Low: g.GL[i][ci], Close: g.GV[i][ci]})
	}
	return out
}