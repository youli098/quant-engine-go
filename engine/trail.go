package engine

import (
	"sync"

	"quant-engine/trade"
)

// [TRAIL 2026-10-28] 追踪止损 (Trailing Stop)
//
// 口径真源 = 回测 D:/text/short_retrain_cache2/bt_live_1026.py 的 TRAIL 分支(已修同根因果):
//
//	best = 累计最优价(含当根)          → 实盘: 累计最优价(含本 tick)
//	prev = best 的前一值, 第0根=入场价  → 实盘: 上一 tick 的最优价, 首 tick=EntryPrice
//	armed = (e/prev - 1) >= ARM%       → 空头: e/prev-1; 多头: prev/e-1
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
	newArmed = armed
	if !newArmed {
		if side == "buy" {
			newArmed = (prevBest/entry-1.0)*100.0 >= armPct
		} else {
			newArmed = (entry/prevBest-1.0)*100.0 >= armPct
		}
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
	if tArm <= 0 || tGap <= 0 || pos == nil || pos.EntryPrice <= 0 || price <= 0 {
		return 0, false, false, false
	}
	// [2026-11-07 p分层TRAIL] 本仓档位覆盖全局: 强信号单(p<=TRAIL_P_SPLIT)开仓时写入 2.5,
	// 弱单/恢复仓=0 走全局 1.25。功能总开关仍是全局 TRAIL_ARM_PCT(=0 全关, 上面已拦)。
	if pos.TrailArmPct > 0 {
		tArm = pos.TrailArmPct
	}
	prevBestBefore := pos.TrailBest // 落盘节流基准: UpdatePositionField 之后真身已被改写
	newBest, newArmed, lvl, hit := trailDecide(pos.Side, pos.EntryPrice,
		pos.TrailBest, pos.TrailArmed, price, tArm, tGap)
	justArmed = newArmed && !pos.TrailArmed
	best := newBest
	armed := newArmed
	e.executor.UpdatePositionField(pos.Symbol, func(p *trade.Position) {
		// [2026-11-20 P1-7 单调守卫] trailStep 的读-算-写非原子: 并发路径(WS 多 worker +
		// 30s 轮询)用陈旧副本算出的 best 无条件写回会把累计最优价回退 → lvl 倒退
		// → 追踪止损该平不平, 错误值还会落盘。只允许向更优方向推进(空=更低, 多=更高)。
		if p.TrailBest <= 0 || (pos.Side == "sell" && best < p.TrailBest) || (pos.Side != "sell" && best > p.TrailBest) {
			p.TrailBest = best
		}
		if armed {
			p.TrailArmed = true
		}
	})
	// [2026-11-20 实盘TRAIL跨重启] 武装后把状态落盘(pos_stops.<acct>.json), 重启时由
	// LoadTrailState 读回。否则 TrailArmed/TrailBest 只活一次进程生命周期 —— 重启即归零,
	// TRAIL 从开仓价重算, 期间价格回落不平仓, 该锁的利润锁不住。
	// [2026-11-20 P1-4] 节流基准移到 SaveTrailState 内部(与上次落盘值比): 旧调用侧拿
	// 内存单步增量当基准, 慢趋势每 tick <0.1%entry 永不落盘 → 重启丢追踪线。
	// 此处只判「状态有变化」(best 变化/刚武装), 真正的写盘频率由落盘值节流控制。
	if armed && e.executor != nil && pos.EntryPrice > 0 && (justArmed || best != prevBestBefore) {
		if pos.Shadow {
			// [2026-11-20 P1-5] 影子仓状态中途更新同样落盘: 旧实现显式排除影子(!pos.Shadow),
			// 无新成交窗口内重启即丢 armed/best → 影子 TRAIL 静默退回未武装, 验证口径漂移。
			e.executor.SaveShadowPosState()
		} else {
			e.executor.SaveTrailState(pos.Symbol, best, true, tArm)
		}
	}
	return lvl, hit, justArmed, true
}
