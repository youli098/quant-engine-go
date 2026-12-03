package engine

import (
	"fmt"
	"math"
	"os"
	"sync"
	"time"

	"quant-engine/trade"
)

// [TRAIL 2026-10-28] 追踪止损 (Trailing Stop)
//
// 口径真源 = 回测 D:/text/short_retrain_cache2/bt_live_1026.py 的 TRAIL 分支(已修同根因果):
//
//	best = 累计最优价(含当根)          → 实盘: 累计最优价(含本 tick)
//	prev = best 的前一值, 第0根=入场价  → 实盘: 上一 tick 的最优价, 首 tick=EntryPrice
//	armed = 峰值浮盈 >= ARM%           → 峰值 = (e-prev)/e (空) / (prev-e)/e (多), 分母=开仓价
//	    与 1m/5m 重放 (armcmp2_1128.py、replay_full.py)、面板「最高」、trailDecideRel 同口径。
//	    旧注释的 (e/prev-1) 比值口径已于 2026-11-28 废止: 它会造出 [9.09%,10%) 的永久翻转带。
//	lvl   = best * (1 + GAP%)          → 空头: best*(1+GAP); 多头: best*(1-GAP)
//	hit   = armed && HI >= lvl         → 空头: price >= lvl; 多头: price <= lvl
//
// 与回测的唯一差异: 回测用 5m bar 的 HI/LO 粗粒度, 实盘用 WS tick 细粒度。
// tick 会捕捉鲜 bar 内的瞬时极值, 因此实盘 armed 更早、触发更贴近真实路径;
// 该差异方向为"实盘更保守地锁定浮盈", 非偷看未来。
var (
	trailOnce   sync.Once
	trailArmCfg float64
	trailGapCfg float64

	// crossWarnAt [2026-11-29 P3-2] 峰值交叉校验告警的节流表: symbol -> 上次打印 UnixNano。
	// 真异常会持续存在, 不节流会每 tick 打一条(实测未修根因时 3 分钟 186 条)。
	crossWarnAt sync.Map
)

// trailCfg 惰性读取 TRAIL 参数。
// 必须惰性: main.go applyRiskConfig() 在 main() 内把 config.json 的 risk 段注入环境变量,
// 晚于包级变量 init, 包级直接读会永远拿到空值=参数静默失效。
func trailCfg() (arm, gap float64) {
	trailOnce.Do(func() {
		trailArmCfg = envFloat("TRAIL_ARM_PCT", 0)
		trailGapCfg = envFloat("TRAIL_GAP_PCT", 0)
	})
	return trailArmCfg, trailGapCfg
}

// trailDecide 追踪止损纯判定 (无副作用, 便于表驱动测试逐项钉死口径)。
//
// 入参:
//
//	side   "buy" / "sell"
//	entry  开仓均价
//	best   已累计的最优价; <=0 表示尚未初始化, 本函数用 entry 代替(对应回测第0根 prev=e)
//	armed  此前是否已启动
//	price  当前价
//	armPct 启动阈值(%浮盈), gapPct 回撤幅度(%)
//
// 出参:
//
//	newBest  本 tick 更新后的最优价
//	newArmed 本 tick 更新后的 armed 状态(一旦 true 保持 true)
//	lvl      本 tick 的追踪止损线
//	hit      是否触发平仓
//
// 注意顺序: armed 必须用【更新前】的 best 判定, lvl 必须用【更新后】的 best 计算。
// 若两者都用同一个 best, "当 tick 创新低的同时反弹" 会被判成已 armed 且立即触发,
// 等价于允许同一 tick 内先看结果再判条件 —— 这就是被修掉的同根因果 bug。
func trailDecide(side string, entry, best float64, armed bool, price, armPct, gapPct float64) (newBest float64, newArmed bool, lvl float64, hit bool) {
	if entry <= 0 || armPct <= 0 || gapPct <= 0 {
		return best, armed, 0, false
	}
	prevBest := best
	if prevBest <= 0 {
		prevBest = entry
	}
	// 1) armed: 用更新前的 best
	//
	// [2026-11-28 P1 口径统一] 武装必须用 trailPeakPct(分母=开仓价), 与
	//   ①面板「最高 x%」②trailDecideRel 的保护2「峰值<armPct 不动作」③1m/5m 重放
	//   (armcmp2_1128.py `peak=(1-best)*100`、replay_full.py `(entry-prev_best)/entry`) 同源。
	//
	//   旧实现用比值口径 (entry/prevBest-1), 与上述三处差一个分母:
	//     arm10: 比值 10% == 开仓价口径 9.0909%, 于是在 [9.0909%, 10%) 这条 0.909pp 宽
	//     的带里, shouldResetArmed 每 tick 清零(峰值 9.22% < 10) 而 next tick 又被
	//     trailDecide 武装(比值 10.16% >= 10) → armed 永久翻转:
	//     日志每秒刷「追踪止损启动 lvl=0.000000」、pos_stops 被 ClearTrailArmed/
	//     SaveTrailState 反复重写, 而 trailDecideRel 保护2 恒返回 lvl=0 → 该仓永远
	//     不会被 TRAIL 平掉(只能超时/止损)。实测 AT-USDT-SWAP 2026-11-28 18:45~19:0x
	//     刷了 2300+ 条, 峰值恰好卡在 9.22%。
	//     带宽随档位放大: arm1.25 只 0.015pp(所以 11-24~11-27 一直没被发现)、arm7 0.458pp、arm10 0.909pp。
	newArmed = armed
	if !newArmed {
		newArmed = trailPeakPct(side, entry, prevBest) >= armPct
	}
	// 2) 更新最优价
	newBest = prevBest
	if side == "buy" {
		if price > newBest {
			newBest = price
		}
	} else if price < newBest {
		newBest = price
	}
	// 3) 止损线与触发: 用更新后的 best
	if side == "buy" {
		lvl = newBest * (1.0 - gapPct/100.0)
		hit = newArmed && price <= lvl
	} else {
		lvl = newBest * (1.0 + gapPct/100.0)
		hit = newArmed && price >= lvl
	}
	return
}

// trailStep 在 Engine 上执行一次追踪止损判定, 并把 TrailBest/TrailArmed 写回持仓表。
//
// 实盘仓与影子仓共用这一个入口 —— 两份独立实现必然在某次改动后漂移,
// 而实盘/影子的出场口径必须一致, 否则影子账本无法用来验证实盘行为。
//
// 返回值:
//
//	lvl       本次的追踪止损线 (ok=false 时为 0)
//	hit       是否触发平仓 (调用方决定走 ClosePosition 还是 ShadowExit)
//	justArmed 本次刚启动 (用于只打一次日志)
//	ok        参数是否启用; false 表示调用方完全不需要做任何事
//
// 注意: pos 可能是持仓表的副本, 状态一律经 UpdatePositionField 写回真身。
func (e *Engine) trailStep(pos *trade.Position, price float64) (lvl float64, hit, justArmed, ok bool) {
	tArm, tGap := trailCfg()
	if pos == nil || pos.EntryPrice <= 0 || price <= 0 {
		return 0, false, false, false
	}
	// [2026-12-04 保证金口径] 独立三键开关; 未启用时 mOn=false, 下面完全走旧路径(逐位不变)。
	mOn, mArm, mGap := trailMarginCfg()
	if !mOn && (tArm <= 0 || tGap <= 0) {
		return 0, false, false, false
	}
	// [2026-11-07 p分层TRAIL] 本仓档位覆盖全局: 强信号单(p<=TRAIL_P_SPLIT)开仓时写入 2.5,
	// 弱单/恢复仓=0 走全局 1.25。功能总开关仍是全局 TRAIL_ARM_PCT(=0 全关, 上面已拦)。
	// [2026-11-28 TRAIL 档位迁移] 改为取本仓档位与全局档的**较大者**:
	//   旧语义"本仓档无条件覆盖全局"在全局档上调后, 会让重启恢复的旧仓永远用开仓时的旧档
	//   (本次 arm 1.25/2.5 -> 7 的迁移硬要求: 在途仓必须立刻用上新机制)。
	//   对旧配置(全局 1.25 / 档位 1.25 或 2.5)结果逐位不变; 只有全局档被上调时才改变行为。
	//   恢复仓无法重推档位(OKX 不提供策略分), 故以"当前配置不低于该仓记录"为准。
	if !mOn && pos.TrailArmPct > 0 {
		tArm = trailArmOf(pos.TrailArmPct, tArm)
	}
	// [2026-11-28 档位上调] 武装标志按当前生效档位复核: 峰值不足新档 → 清零, 等真正跨线时重新武装。
	//	不清零会有两个后果: 面板显示"已上膛"但实际不平; 且跨过 10% 时 justArmed 恒 false,
	//	"[TRAIL] 追踪止损启动"日志永远不会再打一条, 验收时无法确认新档位真的生效。
	// [2026-12-04 保证金口径] 复核也要换单位: 峰值×杠杆 vs 保证金档位
	resetArm := tArm
	peakForReset := trailPeakPct(pos.Side, pos.EntryPrice, pos.TrailBest)
	if mOn {
		resetArm = mArm
		peakForReset *= effectiveLeverage(pos)
	}
	if e.executor != nil && shouldResetArmed(pos.TrailArmed, peakForReset, resetArm) {
		pos.TrailArmed = false
		resetFn := e.executor.UpdatePositionField
		if pos.Shadow {
			resetFn = e.executor.UpdateShadowPositionField
		}
		resetFn(pos.Symbol, func(p *trade.Position) { p.TrailArmed = false })
		// 内存清了还要落盘, 否则下次重启先从 pos_stops 读回 true, 面板会短暂误显"已上膛"
		if pos.Shadow {
			e.executor.SaveShadowPosState()
		} else {
			e.executor.ClearTrailArmed(pos.Symbol)
		}
	}
	prevBestBefore := pos.TrailBest // 落盘节流基准: UpdatePositionField 之后真身已被改写
	// [2026-12-04 保证金口径] 独立分支: 武装/回撤都按「浮盈÷保证金」, 杠杆取本仓真实值。
	// 开关关闭时走下面原路径, 与改动前逐位一致。
	var newBest float64
	var newArmed bool
	if mOn {
		newBest, newArmed, lvl, hit = trailDecideMargin(pos.Side, pos.EntryPrice, pos.TrailBest,
			pos.TrailArmed, price, mArm, mGap, effectiveLeverage(pos))
	} else {
		var lvlAbs float64
		var hitAbs bool
		newBest, newArmed, lvlAbs, hitAbs = trailDecide(pos.Side, pos.EntryPrice,
			pos.TrailBest, pos.TrailArmed, price, tArm, tGap)
		// [2026-11-24] 盈利回撤模式: 平仓线改吃"峰值浮盈的百分比", 其余(best/armed 推进)与 abs 完全一致。
		//   实测 abs 0.1% 小于 tick 跳价 → 实盘退化成固定止盈; rel 让赢单均值 +1.25%→+2.15%。
		lvl, hit = lvlAbs, hitAbs
		if relMode, relGap := trailRelCfg(); relMode {
			lvl, hit = trailDecideRel(pos.Side, pos.EntryPrice, newBest, newArmed, price, tArm, relGap)
		}
	}
	best := newBest
	armed := newArmed
	// [2026-11-28 P1 去重] justArmed 以"真身状态跃迁"为准, 不用调用方副本:
	//   WS 多 worker + 定时轮会并发进来, 每个 goroutine 手里是各自的 pos 副本,
	//   用副本算 justArmed 会让同一次武装打 3-4 条重复日志(实测 AT 一条武装 6 行/2秒)。
	//   Update*PositionField 内部持 e.mu, 回调串行执行 → 只有第一个调用者看到 false→true。
	justArmed = false
	// [2026-11-24 必修] 必须按 pos.Shadow 分派写回的表。
	//
	//	分表后 e.positions 只装实盘仓、影子在 e.shadowPos; UpdatePositionField 只查 e.positions,
	//	于是影子的 TrailBest/TrailArmed **从来没写进去过** —— 每次调用都从 TrailBest=0 重算,
	//	面板/API 上四个影子仓全是 trailBest=0 / trailArmed=false, TRAIL 全程待机, 只能靠 SL/超时出场。
	//	实测(2026-11-24 18:54) FLNC 峰值 +4.63%(启动线 2.5%)、ROK +3.70%、BOT +2.85%、POET +1.33%,
	//	四个仓全部未武装。历史 270 笔"影子TRAIL"能工作, 是因为分表(11-24)前影子仓还在 e.positions。
	//	注意本函数第 151 行落盘分支早已判过 pos.Shadow(SaveShadowPosState) —— 内存写入漏了, 落盘分支却写了,
	//	属于同一处改动只做了一半。
	upd := e.executor.UpdatePositionField
	if pos.Shadow {
		upd = e.executor.UpdateShadowPositionField
	}
	crossWarn := ""
	upd(pos.Symbol, func(p *trade.Position) {
		// [2026-11-20 P1-7 单调守卫] trailStep 的读-算-写非原子: 并发路径(WS 多 worker +
		// 30s 轮询)用陈旧副本算出的 best 无条件写回会把累计最优价回退 → lvl 倒退
		// → 追踪止损该平不平, 错误值还会落盘。只允许向更优方向推进(空=更低, 多=更高)。
		if p.TrailBest <= 0 || (pos.Side == "sell" && best < p.TrailBest) || (pos.Side != "sell" && best > p.TrailBest) {
			p.TrailBest = best
		}
		if armed {
			if !p.TrailArmed {
				justArmed = true
			}
			p.TrailArmed = true
		}
		// [2026-11-29 P3-2 峰值交叉校验] trailPeakPct(TrailBest) 与 HighestPnl 是同一概念
		// 的两份记录(同为「开仓价口径的峰值浮盈%」, 一个从最优价反推、一个由 TrackExtremes 逐 tick 取最大),
		// 正常应逐 tick 相等。偏离过大 = 其中一份丢了状态:
		//   pos_stops 丢档/串仓 → TrailBest 回退到 entry → 峰值归零 → shouldResetArmed 清 armed
		//   且 trailDecide 的武装条件再也满足不了 → 该仓 TRAIL 永久失效(只能超时/止损)。
		//   这与 2026-11-28 arm 口径事故是同一种失效模式(结局都是"该仓不被 TRAIL 平掉")。
		// 只告警不改判定 —— 判定链路另有 P1-7 单调守卫兜着, 这里补的是「看不出来」这个缺口。
		if p.EntryPrice > 0 && p.HighestPnl > 0 && p.TrailBest > 0 {
			if pk := trailPeakPct(p.Side, p.EntryPrice, p.TrailBest); pk > 0 && math.Abs(pk-p.HighestPnl) > 1.0 {
				crossWarn = fmt.Sprintf("[TRAIL峰值交叉校验] %s 两份峰值记录不一致: TrailBest反推=%.2f%% vs HighestPnl=%.2f%% 差=%.2fpp | best=%.8f armed=%v entry=%.8f —— 疑似 pos_stops 丢档/串仓, 该仓 TRAIL 可能失效",
					p.Symbol, pk, p.HighestPnl, math.Abs(pk-p.HighestPnl), p.TrailBest, p.TrailArmed, p.EntryPrice)
			}
		}
	})
	if crossWarn != "" {
		// [节流] 真异常会持续存在, 每 tick 打会把日志刷爆(实测未修根因时 3 分钟 186 条)。
		// 同一币 10 分钟内最多一条。
		now := time.Now().UnixNano()
		if v, ok := crossWarnAt.Load(pos.Symbol); !ok || now-v.(int64) > int64(10*time.Minute) {
			crossWarnAt.Store(pos.Symbol, now)
			logWarn("engine-core", "%s", crossWarn)
		}
	}
	// [2026-11-20 实盘TRAIL跨重启] 武装后把状态落盘(pos_stops.<acct>.json), 重启时由
	// LoadTrailState 读回。否则 TrailArmed/TrailBest 只活一次进程生命周期 —— 重启即归零,
	// TRAIL 从开仓价重算, 期间价格回落不平仓, 该锁的利润锁不住。
	// [2026-11-20 P1-4] 节流基准移到 SaveTrailState 内部(与上次落盘值比): 旧调用侧拿
	// 内存单步增量当基准, 慢趋势每 tick <0.1%entry 永不落盘 → 重启丢追踪线。
	// 此处只判「状态有变化」(best 变化/刚武装), 真正的写盘频率由落盘值节流控制。
	// [2026-11-29 P3-2 根因] 旧条件是 `armed && ...` —— 于是【未武装仓的 best 从来没落过盘】:
	//   pos_stops 里只有 highest_pnl 没有 trail_best, 每次重启 TrailBest 退化成"重启后的最低价",
	//   与 HighestPnl(已落盘) 差 2.55pp(PROS 实测), 上面的峰值交叉校验会每 tick 告警。
	//   现改为 best 有变化就落(armed 只决定 armed 标志), 两份峰值记录从此对称。
	//   实测三个在途仓(ARX/PROS/ROBO)的 pos_stops 全部缺 trail_best —— 这是真实状态丢失,
	//   影响面: 面板「峰值」重启后缩水 + 若该仓此后才武装, 平仓线起点是缩水后的峰值。
	if e.executor != nil && pos.EntryPrice > 0 && ((armed && justArmed) || best != prevBestBefore) {
		if pos.Shadow {
			// [2026-11-20 P1-5] 影子仓状态中途更新同样落盘: 旧实现显式排除影子(!pos.Shadow),
			// 无新成交窗口内重启即丢 armed/best → 影子 TRAIL 静默退回未武装, 验证口径漂移。
			e.executor.SaveShadowPosState()
		} else {
			saveArm := tArm
			if mOn {
				// [2026-12-04 保证金口径] 本仓档位字段是价格口径的旧值, 存下去会被下次启动当价格读;
				// 存 0 = 走全局配置, 由 TRAIL_ARM_MARGIN_PCT 统一决定。
				saveArm = 0
			}
			e.executor.SaveTrailState(pos.Symbol, best, armed, saveArm)
		}
	}
	return lvl, hit, justArmed, true
}

// ===== [2026-11-24] 盈利回撤模式 (rel): 回撤"峰值浮盈的百分比", 而不是"价格的固定 0.1%" =====
//
// 病根: 绝对 gap 0.1% 小于一个 tick 的跳价(实测中位 0.112%), 实盘一武装就被噪声打掉,
// TRAIL 实际退化成"固定止盈 ~1.15%", gap 参数不参与决策。
// 改法: 平仓线 = 开仓价 ± 峰值浮盈×(1-rel) —— 峰值越大, 允许回撤的绝对空间越大
//
//	(峰值 1.25% → 底线 0.875%; 峰值 3% → 2.1%; 峰值 6% → 4.2%)
//
// 回测(重放, 两个窗口): 9-10月 每笔 +0.147%→+0.870% MDD −38.2%→−25.6%;
//
//	11月 +0.381%→+0.645% MDD −17.2%→−14.1%; 四种"动态"变体均未超过固定 30%。
var (
	trailModeOnce sync.Once
	trailRelMode  bool    // true = 盈利回撤
	trailRelGap   float64 // 回撤峰值浮盈的比例 (0.30 = 回落 30%)
)

// trailRelCfg 惰性读取盈利回撤参数(与 trailCfg 同源: main.go 把 config.json risk 段注入环境变量)。
func trailRelCfg() (bool, float64) {
	trailModeOnce.Do(func() {
		m := os.Getenv("TRAIL_GAP_MODE")
		if m == "" {
			m = "abs"
		}
		trailRelMode = (m == "rel" || m == "REL" || m == "relative")
		trailRelGap = envFloat("TRAIL_REL_GAP", 0)
	})
	if !trailRelMode || trailRelGap <= 0 || trailRelGap >= 1 {
		return false, 0
	}
	return true, trailRelGap
}

// ===== [2026-11-28] 动态盈利回撤: 回撤比例随峰值递减 =====
//
// 病根: 固定 rel 是"不管赚多少都还回三成", 于是
//
//	小峰值(7%)  -> 回吐 2.10%, 本该多留空间, 却锁得最紧;
//	大峰值(20%) -> 回吐 6.00%, 本该死抱利润, 却还得最多。
//
// 改法: rel = clamp(REL_R0 - REL_K*峰值%, REL_LO, REL_HI), 即"赚得越多越不肯还"。
//
//	峰值 7%  -> rel 0.19 -> 回吐 1.33%
//	峰值 10% -> rel 0.10 -> 回吐 1.00%(撞地板)
//	峰值 15% -> rel 0.10 -> 回吐 1.50%
//
// 回测(3年 2926 笔同批入场, 1m 重放): 动态 vs 固定30% 每笔持平, 但剔掉最好 10% 后
// +0.794% vs +0.499%、最差年 +1.348% vs +1.219% —— 稳健性提升, 均值不掉。
// 四个键任一缺失/非法 -> 退回固定 relGap, 旧行为逐位不变(见 TestRelDynPeak_未配置时原样返回)。
var (
	trailRelDynOnce sync.Once
	relDynR0        float64 // 回撤比例起点(峰值=0 时的 rel)
	relDynK         float64 // 峰值每涨 1%, 回撤比例减 k
	relDynLo        float64 // 回撤比例下限(防"peak 大 -> rel 0 -> 到峰值即平")
	relDynHi        float64 // 回撤比例上限(防 r0 本身过大)
)

// trailRelDynCfg 惰性读取动态回撤四参数(与 trailRelCfg 同源: config.json risk 段 -> 环境变量)。
func trailRelDynCfg() (r0, k, lo, hi float64) {
	trailRelDynOnce.Do(func() {
		relDynR0 = envFloat("TRAIL_REL_DYN_R0", 0)
		relDynK = envFloat("TRAIL_REL_DYN_K", 0)
		relDynLo = envFloat("TRAIL_REL_DYN_LO", 0)
		relDynHi = envFloat("TRAIL_REL_DYN_HI", 0)
	})
	return relDynR0, relDynK, relDynLo, relDynHi
}

// ===== [2026-12-04] 保证金口径 TRAIL: 武装线/回撤都按「浮盈 ÷ 保证金」算 =====
//
// 背景: OKX 面板显示的收益率是 upl/margin(保证金口径), 而系统内的 TRAIL_ARM_PCT /
// TRAIL_GAP_PCT 一直是「价格涨跌%」口径 —— 同一个 10 在 4x 杠杆下真实含义是保证金 40%,
// 导致「参数写 10, 实际要赚 40% 保证金才保护」这种双口径误解。
//
// 口径关系: 保证金收益率% = 价格涨跌% × 杠杆。逐仓下 margin = 开仓名义/杠杆 时精确成立,
// 已用 OKX /account/positions 的 upl / margin / uplRatio 实测三个仓逐位验证(差 0.000)。
//
// 设计: **独立三键**, 不复用价格口径的 TRAIL_ARM_PCT / TRAIL_GAP_PCT —— 同一个键在不同
// 模式下含义不同, 是「回滚时静默跑错」的经典土壤。开关为 0 时本段一行都不生效, 旧行为逐位不变。
//
//	TRAIL_MARGIN_MODE=1       启用保证金口径
//	TRAIL_ARM_MARGIN_PCT=16   保证金收益率达到 16% 才武装
//	TRAIL_GAP_MARGIN_PP=2.0   从峰值保证金收益率回落 2.0 个百分点平仓
var (
	trailMarginOnce sync.Once
	trailMarginOn   bool
	trailMarginArm  float64
	trailMarginGap  float64
)

// trailMarginCfg 惰性读取保证金口径三键(与 trailCfg 同源: config.json risk 段 -> env)。
func trailMarginCfg() (on bool, armPct, gapPp float64) {
	trailMarginOnce.Do(func() {
		trailMarginOn = envFloat("TRAIL_MARGIN_MODE", 0) > 0
		trailMarginArm = envFloat("TRAIL_ARM_MARGIN_PCT", 0)
		trailMarginGap = envFloat("TRAIL_GAP_MARGIN_PP", 0)
	})
	if !trailMarginOn || trailMarginArm <= 0 || trailMarginGap <= 0 {
		return false, 0, 0
	}
	return true, trailMarginArm, trailMarginGap
}

// effectiveLeverage 本仓有效杠杆(把价格涨跌%换算成保证金收益率%的除数)。
//
//	优先用「真实保证金」反算 lev = 名义/保证金: 不受 Position.Leverage 记录错误影响
//	  (实测 O-USDT-SWAP 引擎记 3x 而 OKX 是 4x; 反算 199.86/49.965 = 4.00 自证)。
//	退化到 Position.Leverage(开仓/同步写入), 最后兜底 1 —— 宁可不武装, 也不能除零。
func effectiveLeverage(p *trade.Position) float64 {
	if p == nil {
		return 1
	}
	if p.EntryPrice > 0 && p.Size > 0 && p.CtVal > 0 && p.Margin > 0 {
		if lev := p.Size * p.EntryPrice * p.CtVal / p.Margin; lev > 0.5 && lev < 200 {
			return lev
		}
	}
	if p.Leverage > 0 {
		return float64(p.Leverage)
	}
	return 1
}

// trailDecideMargin 保证金口径的追踪止损判定(纯函数, 表驱动测试可逐项钉死)。
//
//	peakMargin = trailPeakPct(entry,best) × lever        峰值保证金收益率(%)
//	armed      = peakMargin >= armMarginPct
//	hit        = armed && (peakMargin − 当前保证金收益率) >= gapMarginPp
//
// 返回的 lvl 仍是「价格」口径的平仓线 —— 日志/面板/回测照旧按价格展示, 便于和 K 线对齐。
// 顺序与 trailDecide 严格一致: armed 用更新前的 best, 平仓线用更新后的 best。
func trailDecideMargin(side string, entry, best float64, armed bool, price,
	armMarginPct, gapMarginPp, lever float64) (newBest float64, newArmed bool, lvl float64, hit bool) {
	if entry <= 0 || lever <= 0 || armMarginPct <= 0 || gapMarginPp <= 0 {
		return best, armed, 0, false
	}
	prevBest := best
	if prevBest <= 0 {
		prevBest = entry
	}
	newArmed = armed
	if !newArmed {
		newArmed = trailPeakPct(side, entry, prevBest)*lever >= armMarginPct
	}
	newBest = prevBest
	if side == "buy" {
		if price > newBest {
			newBest = price
		}
	} else if price < newBest {
		newBest = price
	}
	peakMargin := trailPeakPct(side, entry, newBest) * lever
	if peakMargin < 0 {
		peakMargin = 0
	}
	keepMargin := peakMargin - gapMarginPp
	if keepMargin < 0 {
		keepMargin = 0
	}
	keepPx := keepMargin / lever
	if side == "buy" {
		lvl = entry * (1.0 + keepPx/100.0)
		hit = newArmed && price <= lvl
	} else {
		lvl = entry * (1.0 - keepPx/100.0)
		hit = newArmed && price >= lvl
	}
	return
}

// relDynPeak 峰值浮盈% -> 生效回撤比例(读全局四键)。未配置时原样返回 fallback(=固定 relGap)。
func relDynPeak(peak, fallback float64) float64 {
	r0, k, lo, hi := trailRelDynCfg()
	return relDynPeakWith(peak, fallback, r0, k, lo, hi)
}

// relDynPeakWith 纯函数核(表驱动测试逐项钉死, 不碰 env/Once)。
//
//	peak 语义与 trailDecideRel 一致(分母是开仓价); peak<=0 时不动态化, 直接返回 fallback,
//	交给调用方既有的"峰值不足不动作"保护。
//	启用条件: r0>0 且 k>0 且 lo>0 且 hi>lo —— 四键任一缺失/非法即整体退回 fallback。
func relDynPeakWith(peak, fallback, r0, k, lo, hi float64) float64 {
	if r0 <= 0 || k <= 0 || lo <= 0 || hi <= lo || peak <= 0 {
		return fallback
	}
	rel := r0 - k*peak
	if rel < lo {
		rel = lo
	}
	if rel > hi {
		rel = hi
	}
	return rel
}

// trailArmOf 本仓生效的武装线(纯函数, 两处取值点同源):
//
//	取【本仓档位】与【全局档】的较大者。
//
// [2026-11-28 TRAIL 档位迁移] 旧行为是"本仓档无条件覆盖全局", 全局档上调后重启恢复的旧仓
// 会永远用开仓时的旧档 —— 本次 arm 1.25/2.5 -> 7 的迁移要求在途仓立刻用上新机制。
// 对旧配置(全局 1.25 / 档位 1.25 或 2.5)结果逐位不变。
func trailArmOf(posArm, globalArm float64) float64 {
	if posArm > globalArm {
		return posArm
	}
	return globalArm
}

// trailPeakPct 持仓期峰值浮盈%(分母=开仓价, 与日志"盈亏/最高"同口径)。
//
//	唯一出处: 平仓线判定(trailDecideRel) 与 面板"是否真的上膛"(trailArmedShown) 必须同口径,
//	否则会出现"显示说已上膛、实盘不会平"的漂移(2026-11-28 arm 7->10 事故)。
func trailPeakPct(side string, entry, best float64) float64 {
	if entry <= 0 {
		return 0
	}
	if best <= 0 {
		best = entry
	}
	if side == "buy" {
		return (best - entry) / entry * 100.0
	}
	return (entry - best) / entry * 100.0
}

// trailDecideRel 盈利回撤纯判定的核心(与 trailDecide 同为纯函数, 表驱动测试逐项钉死)。
//
//	峰值浮盈 = 开仓价与最优价之间的最大浮盈(%, 空单: (entry-best)/entry; 多单: (best-entry)/entry)
//	保留线   = 峰值 × (1-relGap)
//	平仓线   = 开仓价 ± 保留线对应的价格
//	hit      = armed && 现价已回到平仓线之外
//
// 三道保护:
//  1. 未武装 → 不动作(武装线仍是 armPct, 由 trailDecide 的 armed 语义决定)
//  2. 峰值 < armPct(历史遗留的 armed=true 但峰值不足) → 不动作, 避免"峰值0 → 底线0 → 保本秒平"
//  3. 峰值 <= 0 → 不动作
func trailDecideRel(side string, entry, best float64, armed bool, price, armPct, relGap float64) (lvl float64, hit bool) {
	if entry <= 0 || relGap <= 0 || !armed {
		return 0, false
	}
	if best <= 0 {
		best = entry
	}
	peak := trailPeakPct(side, entry, best)
	if peak <= 0 || peak < armPct { // 保护 2/3: 峰值不足武装线不动作
		return 0, false
	}
	// [2026-11-28] 回撤比例随峰值递减(动态): rel = clamp(R0 - K*峰值, LO, HI)。
	// 未配置四个键时 relDynPeak 原样返回 relGap = 固定 rel, 旧行为逐位不变。
	rel := relDynPeak(peak, relGap)
	keep := peak * (1.0 - rel)
	if side == "buy" {
		lvl = entry * (1.0 + keep/100.0)
		return lvl, price <= lvl
	}
	lvl = entry * (1.0 - keep/100.0)
	return lvl, price >= lvl
}

// trailModeTag 仅用于日志/面板: 输出当前出场模式, 便于直接判断走的是哪条公式。
//
//	rel30        = 固定回撤 30% 的峰值浮盈
//	relDyn0.40-0.03 = 动态回撤 rel = clamp(0.40 − 0.03×峰值, 0.10, 0.70)
//	abs0.1       = 绝对 gap 0.1%
//
// [2026-11-28] 动态启用时必须显示动态形态 —— 否则面板/日志仍写 rel30, 而实盘走的是动态
// 公式, 造成"显示与实盘漂移"(本仓库踩过的同类坑: 面板显示与实盘判断不一致会误导排障)。
func trailModeTag() string {
	// [2026-12-04 保证金口径] 优先显示 —— 否则实盘走保证金公式、日志仍写 abs/rel, 属"显示与实盘漂移"。
	if on, arm, gap := trailMarginCfg(); on {
		return fmt.Sprintf("margin%.0f%%-gap%.1fpp", arm, gap)
	}
	if on, rel := trailRelCfg(); on {
		if r0, k, lo, hi := trailRelDynCfg(); r0 > 0 && k > 0 && lo > 0 && hi > lo {
			return fmt.Sprintf("relDyn%.2f-%.2f[lo%.2f]", r0, k, lo)
		}
		return fmt.Sprintf("rel%.0f", rel*100)
	}
	_, gap := trailCfg()
	return fmt.Sprintf("abs%g", gap)
}

// trailArmPctOf 本仓生效的 TRAIL 启用线(仅用于面板展示): 取本仓档位与全局档的较大者。
// 与 trailStep 的取档逻辑同源, 避免面板与实盘判断不一致。
// [2026-11-28] 同步 TRAIL 档位迁移: 全局档上调后, 恢复仓必须显示新档, 不能显示开仓时的旧记录。
func trailArmPctOf(p *trade.Position) float64 {
	// [2026-12-04 保证金口径] 直接返回保证金% —— 面板展示与判定同单位,
	// 否则会出现"面板显示 16% 已上膛、实盘按价格 16% 判永不触发"的漂移。
	if on, arm, _ := trailMarginCfg(); on {
		return arm
	}
	arm, _ := trailCfg()
	posArm := 0.0
	if p != nil {
		posArm = p.TrailArmPct
	}
	return trailArmOf(posArm, arm)
}

// trailArmedShown 面板用的"是否真的会触发": 与 trailDecideRel 的保护2 同口径。
//
// [2026-11-28] 事故现象: arm 7->10 上调后, 在途仓 pos_stops 里还留着 arm7 时代的 TrailArmed=true,
// 面板把它渲染成绿色 "TRAIL 上膛 10%" —— 而峰值只有 7.8%, 距 10% 还差 2.2pp, 实际根本不会平仓。
// 显示说一套、实盘做一套是最难排的故障, 所以展示值按判定逻辑反推; 原始标志另存 trailArmedRaw 供排障。
func trailArmedShown(p *trade.Position) bool {
	// [2026-12-04 保证金口径] 与 shouldResetArmed 同源: 峰值×杠杆 vs 保证金档位。
	if on, arm, _ := trailMarginCfg(); on {
		if p == nil || !p.TrailArmed || arm <= 0 {
			return false
		}
		return trailPeakPct(p.Side, p.EntryPrice, p.TrailBest)*effectiveLeverage(p) >= arm
	}
	on, _ := trailRelCfg()
	return trailArmedShownAt(p, trailArmPctOf(p), on)
}

// trailArmedShownAt 纯函数版本(arm/relMode 由调用方给), 供表驱动测试逐项钉死。
func trailArmedShownAt(p *trade.Position, arm float64, relMode bool) bool {
	if p == nil || !p.TrailArmed || arm <= 0 {
		return false
	}
	if relMode {
		return trailPeakPct(p.Side, p.EntryPrice, p.TrailBest) >= arm
	}
	return true
}

// shouldResetArmed 武装标志是否已失效(峰值不足当前生效档位)。
//
//	只可能在 arm 被上调 / 恢复仓档位与全局不一致时命中: 峰值单调不减(空=更低/多=更高),
//	一旦跨过档位就不会再回落 —— 所以清零后由下一次跨线重新武装, 不存在反复抖动。
func shouldResetArmed(armed bool, peak, arm float64) bool {
	return armed && arm > 0 && peak < arm
}
