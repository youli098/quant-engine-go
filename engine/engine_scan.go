package engine

import (
	"fmt"
	"math"
	"os"
	"quant-engine/internal/risk"
	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ddBrakeScale [2026-10-26 回撤刹车] 返回新仓保证金缩放系数(1=不刹, <1=刹车)。
//
//	DD_BRAKE_PCT  = 触发阈值(权益距峰值的回撤百分比, 0=关闭)
//	DD_BRAKE_SCALE= 触发后缩放(默认 0.5)
//
// 语义: 只减仓不停机; 权益回到峰值上方阈值内自动恢复 1.0。抽成纯函数便于行为级单测。
// capLeverageKeepNotional [2026-10-27] 杠杆封顶: 只降杠杆, 按比例加保证金,
// 名义(=保证金×杠杆)保持不变。效果: 盈亏/回撤分毫不变, 但每仓占用保证金更多、
// 强平距离拉远(6x→4x 强平距离 ×1.5)。cap<=0 或已低于封顶时原样返回。
// maxPosFor [2026-12-03] 按币种返回床位数上限: 加密可超额开仓(maxPosCrypto), 美股仍用动态床位。
// 默认 maxPosCrypto=0 → 所有币种都走 base, 与改动前逐位一致。
// posForSymbol [2026-12-03] 纯函数版: 便于单测。maxCrypto<=base 时所有币种都走 base(行为不变)。
func posForSymbol(isStock bool, base, maxCrypto int) int {
	if maxCrypto <= base {
		return base
	}
	if isStock {
		return base
	}
	return maxCrypto
}

func (e *Engine) maxPosFor(symbol string) int {
	return posForSymbol(risk.IsStockToken(symbol), e.getDynamicMaxPos(), e.maxPosCrypto)
}

// bedsAvailable [2026-12-03] Phase2 可用床位数 = 总上限 - 当前持仓。纯函数便于单测钉死
// 「加密超额开启时 满4床 ≠ 无空位」这条 P0: 旧实现用 base(4) 算, 满 4 床即 return, 加密床位永不生效。
func bedsAvailable(ceiling, active int) int { return ceiling - active }

// maxPosCeiling 快速过滤用的总床位上限(精确判定由 maxPosFor 在下单前复检)。
func (e *Engine) maxPosCeiling() int {
	base := e.getDynamicMaxPos()
	if e.maxPosCrypto > base {
		return e.maxPosCrypto
	}
	return base
}

// SetMaxPosCrypto [2026-12-03] 由 main 在 New 之后注入 config.max_positions_crypto。
func (e *Engine) SetMaxPosCrypto(n int) { e.maxPosCrypto = n }

func capLeverageKeepNotional(lever int, margin float64, cap float64) (int, float64) {
	if cap <= 0 || lever <= 0 || margin <= 0 || float64(lever) <= cap {
		return lever, margin
	}
	return int(cap), margin * float64(lever) / cap
}

// capLeverageKeepNotionalBudget [2026-10-28 P1 修复] 杠杆封顶 + 单仓预算夹取。
//
//	capLeverageKeepNotional 的语义是「名义不变、保证金等比放大、强平距离拉远」, 但它在
//	maxPerPos(单仓保证金预算 = 权益/槽数×0.95)封顶**之后**执行, 会把已封好的保证金再乘上
//	lever/cap (7x→4x = ×1.75):
//	  单仓保证金 $228.34 → $399.59 = 权益的 41.6% (设计 23.75%)
//	  4 床合计 166% 权益 → 总杠杆刹车(≤100%)让 4 床实际只开 2 床。
//	实测(10-28 06:00 DATA): 保证金 $399.59 而张数被真实权益口径砍到 403 张, 名义敞口
//	只有 0.59x(设计 0.90x), 且没有任何日志提示。
//
//	本函数在封顶后**重夹预算**: 保证金恒 ≤ maxPerPos, 名义随之等比例缩水。
//	优先级: 单仓预算(风险约束) > 强平距离(舒适度) —— 宁可名义小, 不可突破预算。
//	(不夹预算 = 回测器里那条动态口径 MDD -47.6%, 逼近 50% 红线; 夹后 = -41.3%。)
//
//	返回 (杠杆, 保证金, 是否被预算夹过)。
func capLeverageKeepNotionalBudget(lever int, margin, cap, maxPerPos float64) (int, float64, bool) {
	nl, nm := capLeverageKeepNotional(lever, margin, cap)
	if maxPerPos > 0 && nm > maxPerPos {
		return nl, maxPerPos, true
	}
	return nl, nm, false
}

// sizePlan [2026-11-04] 单仓尺寸最终决策结果。
type sizePlan struct {
	Lever     int
	Margin    float64
	BudgetCut bool
}

// planPositionSize [2026-11-04 顺序修复] 按固定顺序算单仓最终 (杠杆, 保证金)：
//
//	① 杠杆封顶 + 单仓预算夹取（capLeverageKeepNotionalBudget：只降杠杆、名义不变、封顶后重夹预算）
//	② 回撤刹车（缩名义 = 同一杠杆下缩保证金）
//
// 为什么刹车必须排在①之后（旧顺序是反的，等于没刹）：
//
//	①的语义是「名义 = 保证金 × 杠杆 保持不变」，它按 lever/cap 等比放大保证金 —— 8x→4x 放大 2 倍。
//	若先刹车把保证金砍半（$301.14→$150.57），①立刻乘回 $301.14，名义敞口分毫未减。
//	2026-11-04 12:24 COST 实测：刹车 $301.14→$150.57，紧接封顶 $150.57→$301.14，
//	最终名义仍是 $1204 = 权益×0.95，刹车归零。
//
//	刹车要缩的是「敞口」；同一杠杆下缩保证金即缩名义，因此必须放在①之后。
//
// brakeScale ∈ (0,1) 才生效；<=0 或 >=1 视为不刹（与 ddBrakeScale 的返回值契约一致）。
func planPositionSize(lever int, margin, maxPerPos, levCap, brakeScale float64) sizePlan {
	nl, nm, cut := capLeverageKeepNotionalBudget(lever, margin, levCap, maxPerPos)
	out := sizePlan{Lever: nl, Margin: nm, BudgetCut: cut}
	if brakeScale > 0 && brakeScale < 1 {
		out.Margin *= brakeScale
	}
	return out
}

func ddBrakeScale(totalEq, peak float64) float64 {
	// [2026-10-27 用户要求'增加每仓保证金但压回撤'] 默认开启 12%(8%实测触发53%的单子, 12%只触发43%):
	//   实测 POSX=0.5: 无刹车 MDD -38.7% → 8%刹车 -25.2%(触发53%) → 12%刹车 -26.4%(触发43%)。
	//   选 12%: 回撤只差 1.2pp, 但平均仓位 0.79 vs 0.73(赚钱快 8%)。每笔期望 +1.299% 不变。
	//   语义仍是'只减新仓不减老仓', 平常满仓跑, 只在连续回撤段自动降档。
	bp := envFloat("DD_BRAKE_PCT", 12)
	if bp <= 0 || peak <= 0 || totalEq <= 0 {
		return 1
	}
	line := 1.0 - bp/100.0 // 恢复线: 权益/峰值 >= line 即视为"回到线上"
	sc := envFloat("DD_BRAKE_SCALE", 0.5)
	if sc <= 0 || sc >= 1 {
		sc = 1
	}
	// [2026-11-29 渐进释放] DD_BRAKE_RAMP>0 时, 在恢复线之上留 RAMP 宽的过渡带,
	// 新仓缩放从 sc 线性爬回 1, 防「权益刚爬回恢复线就开最大仓」。
	//   实证: O-USDT-SWAP 2026-11-28 19:20 开仓时权益≈440 > 恢复线 426.13 -> 刹车刚好释放
	//         -> 全仓名义 $305.72 -> 亏 -44.39U; 若仍处半仓只亏约 -22U。
	//   3 年回测(HOLD=720/arm=10/逐 1m MTM): RAMP 0.05 使回撤 -54.72% -> -51.87%(好 2.85pp),
	//   期末 $125,843 -> $125,504(-0.27%, 噪音内); 0.02/0.03/0.05/0.10 五档 MTM MDD 单调改善。
	//   RAMP<=0 时逐位退回原二值行为(线上 1, 线下 sc)。
	ramp := envFloat("DD_BRAKE_RAMP", 0)
	if ramp <= 0 {
		if totalEq >= peak*line {
			return 1
		}
		return sc
	}
	x := (totalEq/peak - line) / ramp
	if x <= 0 {
		return sc
	}
	if x >= 1 {
		return 1
	}
	return sc + (1.0-sc)*x
}

// lastDDBrakeLog [2026-10-26 回撤刹车] 日志节流(5min), 避免每轮每候选刷屏。
var lastDDBrakeLog int64

// sigResult Phase1 并行评估结果 → Phase2 开仓候选。
// [2026-10-11] 由 scanCycle 内部类型提升为包级: 排序提取为 sortSigResults 后,
//
//	测试可直接调用真实生产函数 —— 旧测试复刻副本(sortSliceStableForTest)当被测对象,
//	生产排序改了测试照样绿 = 假证。
type sigResult struct {
	sig    *signal.Signal
	symbol string
	price  float64
}

// lrLongStrategyName [P2-① 2026-10-21] lr_long 信号的真实策略名(contract 侧锁名, 见 lr_long.Strategy.Name)。
// 与 signal.LRStrategyName("LR_mtf7b") 一样走 Seq 币序排序分支 —— 曾被硬编码伪名 "LGB_long" 标注,
// 致多头候选币序排序失效+字典序恒抢空床(见 sortSigResults 与 v2_bridge.Evaluate)。
const lrLongStrategyName = "lr_long"

// sortSigResults 候选排序 —— scanCycle 唯一排序入口。测试必须直接调本函数,
// 禁止在测试里复刻排序逻辑(复刻副本测不出生产变更 = 假证)。
// 【2026-08-29】O(n²)冒泡→O(n log n) sort.SliceStable(同键保持原序, 确定性)。
// [2026-09-21 LR接线] LR 模式排序 = 币序(Seq 升序) — champion 配置
//
//	(exp162: 最强优先全期 −9%、随机 +23% 但分段翻转判死; 币序=现状最优,
//	 且训练里每 bar 候选均 0.24 个, 排序仅在极罕见爆仓场景起作用)。
//
// [P1-④ 修复] 排序键固定为 (strategy, 币序/异常度), 与 goroutine 完成序无关:
//
//	原 `lrSort := candidates[0].sig.Strategy == LR` —— candidates[0] 是**最先完成**
//	的 goroutine, 混合策略时排序键由完成序随机决定(同一批候选两轮可排出两种顺序)。
//	现先按 strategy 字典序分组(固定), 组内: LR 按币序 Seq 升序, 其余按标准化
//	异常度降序。单策略场景(实盘常态: 全 LR 或全非 LR)结果与原实现逐序一致。
//
// [P2-① 2026-10-21] lr_long 也走 Seq 分支: 多头真实策略名(旧伪名 "LGB_long")带 Seq 后
//
//	与空侧同按币序排, 满仓竞争时多空按设计序而非异常度/字典序。
func sortSigResults(cands []sigResult) {
	sort.SliceStable(cands, func(i, j int) bool {
		si, sj := cands[i].sig, cands[j].sig
		if si.Strategy != sj.Strategy {
			return si.Strategy < sj.Strategy // 先 strategy(字典序, 固定分组)
		}
		if si.Strategy == signal.LRStrategyName || si.Strategy == lrLongStrategyName {
			return si.Seq < sj.Seq // LR 空/多: 币序(Seq 升序) — champion 配置
		}
		return normDeviation(si) > normDeviation(sj) // 其余: 标准化异常度降序
	})
}

// dirQuotaCfg [P1-D 2026-10-21] Phase2 方向配额参数(真源 config.flex.json gates.*, 经 V2Bridge.DirQuota 透传)。
type dirQuotaCfg struct {
	maxLong            int  // max_long_pos; 0=不限
	shortOn            bool // short_dyn_on
	shortCap, shortWin int  // short_dyn_cap / short_dyn_window; 0=不限
}

// phase2DirQuota [P1-D 2026-10-21] Phase2 逐候选方向配额复查器 —— 修复「单轮方向超配」:
//
//	原 Phase2 开仓循环只复查总床位(getDynamicMaxPos), 方向配额(max_long_pos 等)只在 Phase1
//	快照判一次 —— 同轮 3-4 个多候选可连开, 把空床挤光(Phase1 判时多单还是 0/2)。
//	现: 进循环时按 GetPositions() 现算 longN/shortN, 每次开仓前按候选方向复查配额
//	(与床位复检同一时刻), 超配 → **continue 跳过该候选(不 break)**, 其余方向照常竞争;
//	每开一仓本地计数 +1(与 openedThisCycle 同点维护)。
//	空单配额 = 动态空闸同口径(short_dyn_on && cap>0 && window>0 且 滚动战绩收紧(最近window笔均值<0))
//	才生效 —— 与 Phase1 的 shortDynCapGate 逐位同判; short_dyn_on=false(现役批准态)时零行为变化。
//	行为影响 = 仅在原本会超配的方向上少开仓(正是修复目的), 其余不变。
type phase2DirQuota struct {
	dirQuotaCfg
	longN, shortN int
	shortTight    bool // 动态空闸收紧态(进循环时按 RecentPnls 现算, 与 shortDynCapGate 同口径)
}

// newPhase2DirQuota 用进循环时刻的现况组装: longN/shortN = GetPositions() 现算, recentPnls = executor.RecentPnls()。
func newPhase2DirQuota(cfg dirQuotaCfg, longN, shortN int, recentPnls []float64) *phase2DirQuota {
	q := &phase2DirQuota{dirQuotaCfg: cfg, longN: longN, shortN: shortN}
	// 收紧判定镜像 shortDynCapGate: 样本<window 不收紧(fail-open); 最近 window 笔均值>=0 不收紧(边界0放行)。
	if cfg.shortOn && cfg.shortCap > 0 && cfg.shortWin > 0 {
		n := len(recentPnls)
		if n >= cfg.shortWin {
			sum := 0.0
			for _, v := range recentPnls[n-cfg.shortWin:] {
				sum += v
			}
			q.shortTight = sum/float64(cfg.shortWin) < 0
		}
	}
	return q
}

// allow 该候选方向是否有配额余量。超配返回 (false, 原因) —— 调用方 continue 该候选, 不 break 整轮。
func (q *phase2DirQuota) allow(direction string) (bool, string) {
	if direction == "buy" {
		if q.maxLong > 0 && q.longN >= q.maxLong {
			return false, fmt.Sprintf("多单床位满 %d/%d(Phase2复查)", q.longN, q.maxLong)
		}
		return true, ""
	}
	if q.shortOn && q.shortCap > 0 && q.shortWin > 0 && q.shortTight && q.shortN >= q.shortCap {
		return false, fmt.Sprintf("动态空闸收紧: 空单床位满 %d/%d(Phase2复查)", q.shortN, q.shortCap)
	}
	return true, ""
}

// opened 本方向开仓成功 → 本地计数 +1(与 openedThisCycle 同点调用)。
func (q *phase2DirQuota) opened(direction string) {
	if direction == "buy" {
		q.longN++
	} else {
		q.shortN++
	}
}

func (e *Engine) scanCycle() {
	// 分批扫描：每批100个币种
	batchSize := 100
	if e._scanBatchSize > 0 {
		batchSize = e._scanBatchSize
	}
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()
	// [2026-09-03] 扫描池上限: 默认取模型列表PF前200(scanTopN=200), 0=扫描全部(前端全选)
	if e.scanTopN > 0 && len(syms) > e.scanTopN {
		syms = syms[:e.scanTopN]
	}
	total := len(syms)
	if total == 0 {
		return
	}
	start := e._scanOffset % total
	end := start + batchSize
	if end > total {
		end = total
	}
	batch := syms[start:end]
	e._scanOffset = end % total // 下一轮从这里开始
	// [2026-11-24 ①] 优先币每轮必扫: 415 币 ÷ 每轮 100 = 4.15 轮才覆盖一遍(一轮 30-50s
	//   => 单个币平均 2-3.5 分钟才被评估一次, 实测开仓滞后 100s 就来自这里)。
	//   把「持仓 + 近24h出过信号」的币(实测 79 笔实盘 100% 落在此集合)拼到本轮最前面,
	//   其余仍按 offset 轮转 —— 只改"什么时候扫", 不改任何评估/闸门逻辑。
	if pl := e.scanPrioritySyms(scanPriorityCap); len(pl) > 0 {
		// 追加式(不是替换): 轮转批次保持 batchSize 不变 → 冷币的覆盖速度一点不减;
		// 优先币额外加在末尾(上限 25), 整轮 +25% 工作量换交易币每轮都扫。
		inBatch := make(map[string]bool, len(batch))
		for _, s := range batch {
			inBatch[s] = true
		}
		extra := make([]string, 0, len(pl))
		for _, s := range pl {
			if !inBatch[s] {
				inBatch[s] = true
				extra = append(extra, s)
			}
		}
		if len(extra) > 0 {
			batch = append(batch, extra...)
		}
	}

	// [2026-09-18 B1] 满仓时不再整轮 return。
	// 旧逻辑: CAP 满 → 扫描周期直接结束 → 连 ML 推理都不做，且 _scanOffset 仍前进
	//   ⇒ 满仓期间整批符号被“烧掉”却不评估；空位释放后只能从下一批冷启动。
	// 回放器(aligned_rigid): 每根 bar 都评估信号，满仓只禁止开新仓。
	// 对齐语义: 满仓仍评估/统计候选，Phase2 无空位则不开仓。
	// 不排队陈旧信号 —— 回放只在当前 bar 有信号且有空位时成交。
	// [2026-08-19 修复P2-1] 持仓数仍用 GetPositions()，不把 pending 双计。
	totalActive := len(e.executor.GetPositions())
	// [2026-12-03 P0] 满仓判据必须走 maxPosCeiling()(加密超额床位上限), 不能再用 getDynamicMaxPos()。
	//   根因: 加密超额 max_positions_crypto>base 时, 若这里仍按 base(4) 判满, Phase2 会算出
	//   remainingSlots=0 直接 return(下方 [满仓] 分支), 加密额外床位永远走不到开仓循环
	//   —— 实测 17:58 上产 max_positions_crypto=99 后, 18:23:48 起每轮都是「[满仓评估] 仓位满 4/4」
	//   +「[满仓] N个候选未开仓（无空位，B1）」, 单池零新增。精确到币种的判定仍由 maxPosFor 在下单前复检。
	bedCeil := e.maxPosCeiling()
	slotsFullAtStart := totalActive >= bedCeil
	if slotsFullAtStart {
		if !e.lastWasFull {
			e.addLog(fmt.Sprintf("[满仓评估] 仓位满 %d/%d，本轮只评估不开仓（B1对齐回放）",
				totalActive, bedCeil))
			e.lastWasFull = true
		}
	} else if e.lastWasFull {
		e.addLog(fmt.Sprintf("[恢复] 仓位未满 %d/%d，恢复开仓", totalActive, bedCeil))
		e.lastWasFull = false
	}
	// 可用余额不足以开最低仓：仍可评估（保持与回放的信号覆盖），但 Phase2 禁止开仓。
	// [P1-4] 余额判定移到 Phase2 开仓闸处做, 并且 <$1 时强制同步(见下), 不信陈旧 paperBal。

	// 预提取黑名单（一次加锁，Phase 1 goroutine不碰executor锁）
	e.executor.PrepareCooldownSnapshot()

	// Phase 1: 并行信号评估（纯缓存+CPU，不碰executor锁）
	var mu sync.Mutex
	// [P1-①] collected 由 Phase1 goroutine 持 mu append; candidates 是 Phase2 消费用
	//   快照(等待结束后深拷贝)。120s 超时后残留 goroutine 仍会 append collected,
	//   若 Phase2 直接排序/遍历共享切片 = 无锁读 vs 持锁写的数据竞态(切头+底层数组)。
	var collected []sigResult
	var candidates []sigResult
	sem := make(chan struct{}, 15)

	var wg sync.WaitGroup
	for _, sym := range batch {
		// 冷却/黑名单检查：跳过，不浪费API调用（用快照，无锁）
		// [2026-09-25 #16] 原局部 nCool 只算不报, 改全局计数进5分钟摘要
		if e.executor.IsCooldownFast(sym) {
			e._scanCool.Add(1)
			continue
		}
		// 信号冷却：该币近期因杠杆刹车等未开仓，短期不再重复EvaluateMTF（防刷屏+省算力）
		// [2026-09-25 #16] 原命中完全无计数, 是漏斗里最大的一块盲区
		e.signalCooldownMu.RLock()
		coolUntil, cooled := e.signalCooldown[sym]
		e.signalCooldownMu.RUnlock()
		if cooled && time.Now().Unix() < coolUntil {
			e._scanSigCool.Add(1)
			continue
		}
		// 有持仓的跳过（平仓由盈利回撤/移动止损/SL/超时负责，不再做信号反转检查）
		// [2026-09-01 修复] 不用本地positions map副本,改用线程安全的GetPosition
		// 避免positions浅拷贝中的Position指针被UpdatePositionField并发修改导致的数据竞争
		if e.executor.GetPosition(sym) != nil {
			e._scanHold.Add(1)
			continue
		}

		wg.Add(1)
		go func(symbol string) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					buf := make([]byte, 2048)
					n := runtime.Stack(buf, false)
					logError("engine-scan", "[扫描PANIC] %s: %v\n%s", symbol, r, buf[:n])
				}
			}()

			sem <- struct{}{}
			defer func() { <-sem }()

			// 获取价格：用 freshPrice（带WS冻价检测+REST兜底），避免用冻结的WS旧价开仓导致"开完即亏"
			// 之前用裸 e.ws.GetPrice 且只判Timestamp，冻价(假活跃)会通过→用过期价开仓
			md := e.freshPrice(symbol)
			if md == nil || md.Price <= 0 || time.Since(md.Timestamp) > priceStaleMax {
				e._scanPriceSkip.Add(1)
				return // WS价缺失/过期：本轮跳过，等freshAllPrices兜底或WS恢复推送
			}
			// [2026-09-29 P0] 冻结币不开仓: WS价格长时间未变动=假活跃,
			//   信号特征(K线/指标)基于旧数据, 评估方向失准(实测夜间做空被止损)。
			//   按币粒度过滤: 冻结的跳过, 未冻结的正常开仓。
			if e.isSymbolFrozen(symbol) {
				e._scanPriceSkip.Add(1)
				return
			}

			// 获取K线缓存状态（4H warmupCache 已被策略路由器的 extra 参数替代，这里仅检查存在性）
			e._warmupCacheMu.RLock()
			_, hasCache := e.warmupCache[symbol]
			e._warmupCacheMu.RUnlock()
			if !hasCache {
				// [2026-09-16] 原静默 return, 覆盖不足时无任何日志 → 与「信号荒」无法区分。
				// 限流: 每币每 10 分钟最多打一条, 避免 4H 预热未完成时刷屏。
				e._scan4hSkip.Add(1)
				e._no4HMu.Lock()
				last, ok := e._no4HLogAt[symbol]
				now := time.Now().Unix()
				if !ok || now-last > 600 {
					e._no4HLogAt[symbol] = now
					logWarn("engine-scan", "[扫描跳过] %s 无4H缓存(warmup未就绪), 本轮不评估", symbol)
				}
				e._no4HMu.Unlock()
				return // 缓存没命中直接跳过，不调REST API
			}

			// 费率检查已禁用（每8小时才结算一次，REST API调用拖慢扫描）
			// 费率风险由OCO止损单控制，不需要扫描时过滤

			// 获取实时数据 (funding rate + OBI)
			// [2026-09-18 P1] 移除逐币REST(funding+OBI)，改用30分钟批量缓存。
			// 原因: 400+候选币×2次REST=800+/轮=~27次/秒，超OKX限流(10/s)。
			// funding每8h结算，30min缓存足够；OBI只对持仓币有意义(已有2s ticker)。
			// e.FetchRealtimeData(symbol)

			// 再次检查黑名单（用快照，无锁）
			if e.executor.IsCooldownFast(symbol) {
				return
			}

			// 多策略路由: 根据市场状态选择策略
			regime := e.GetRegime(symbol)
			// 读取5m/1H/15m缓存（多时间框架信号用, 15m方向过滤回测最优）
			e._cache5mMu.RLock()
			c5m := e.cache5m[symbol]
			e._cache5mMu.RUnlock()
			e._cache1HMu.RLock()
			c1H := e.cache1H[symbol]
			e._cache1HMu.RUnlock()
			e._cache15mMu.RLock()
			c15m := e.cache15m[symbol]
			e._cache15mMu.RUnlock()
			// [2026-09-03] 41维落地: 取4H行情(warmupCache)作为第4个extra, f[39]/f[40] 多周期维度用
			e._warmupCacheMu.RLock()
			c4H := e.warmupCache[symbol]
			e._warmupCacheMu.RUnlock()
			// [P0-信号数据] 缓存未拉完/过期一律不出信号（防 ON 那类脏特征假过线）
			// [2026-09-25 #16] 两类过期拆开计数: 5m(不足120根/滞后>12min) vs 4H(滞后>6h)
			if len(c5m) < 120 || lastBarAgeMs(c5m) > max5mLagMs {
				e._scan5mStale.Add(1)
				return
			}
			// [2026-09-25 P0] 4H 用收盘时刻口径（barCloseAgeMs），旧开盘口径会周期性
			//   走到 6~8h 把 6h 闸门变成每 4 小时聋 2 小时 —— 09-25 18:00 后 0 推理根因。
			if barCloseAgeMs(c4H, 14400000) > max4HLagMs {
				e._scan4hStale.Add(1)
				return
			}
			// [架构接线] v2 桥优先: internal/strategies + risk.Pipeline
			var sig *signal.Signal
			if e.v2Bridge != nil && e.v2Bridge.Active() {
				sig = e.v2Bridge.Evaluate(symbol, md.Price, c5m, c1H, c4H, e.PoolMomMedian(e.v2NowMs(c5m)))
			} else {
				sig = e.strategyRouter.Evaluate(regime.State, symbol, md.Price, c5m, c1H, c15m, c4H)
			}
			if sig == nil {
				e._scanEval.Add(1)
				return
			}
			e._scanEval.Add(1)
			// [2026-09-30 信号去重] 同币同向5分钟内只放行一次(去重先于计数, 告警不再被重发灌水)
			if !e.alertMarkSignal(sig.Symbol + "|" + sig.Direction) {
				return
			}
			e._scanSig.Add(1)
			e.alertNoteSignal() // [P2-10②] 信号频率告警计数(只计数, 无副作用)

			// 5m+1H策略：信号基于5m偏离+RSI触发，不再用4H偏离度二次过滤
			// (旧4H过时检查已删除，与5m入场时间框架错配会误杀大量信号)
			currentPrice := md.Price

			// 通过所有过滤，加入候选列表
			mu.Lock()
			collected = append(collected, sigResult{sig: sig, symbol: symbol, price: currentPrice})
			// [2026-09-16 冷却语义修正] 原在此处对「任何生成信号的币」写 900s 冷却,
			// 导致被 TOPN/杠杆刹车挤掉的币 15 分钟内不再评估 —— 与「成交后才冷却」的
			// 业务语义不符, 且在单边日会系统性错过第二波。改为: Phase1 只记候选,
			// 冷却只在 Phase2 真正尝试开仓失败/被刹车时写入(见下方), 时长缩短为 180s
			// (仍防同轮刷屏, 但不锁死 15 分钟)。
			mu.Unlock()
		}(sym)
	}
	// 等待所有goroutine完成（最多120秒，防止主循环卡死）
	// [2026-08-31 修复] 原30秒在348币全量扫描时频繁超时, 放宽到120秒
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(120 * time.Second):
		e.addLog("[扫描超时] 120秒未完成，用已收集的候选继续开仓")
		// 不return，用已收集的candidates继续执行Phase 2
	}
	// [P1-① 修复] 持锁快照后再排序/消费: 超时分支的残留 goroutine 仍在持 mu 往
	//   collected append, 直接对共享切片排序/遍历 = 无锁读 vs 持锁写的数据竞态。
	//   深拷贝成独立数组, Phase2 只碰 candidates, 与残留 goroutine 完全隔离。
	mu.Lock()
	candidates = append([]sigResult(nil), collected...)
	mu.Unlock()

	// Phase 2: 排序——做多/做空混合，统一按「标准化异常度」=|偏离度|/ATR% 降序
	// 不再做空优先：做多/做空按同一把尺子（相对自身波动的反常度）竞争槽位
	// [2026-09-25 #16] 0候选原静默return, "信号荒"时连一条线索都没有。
	//   5分钟节流一条, 带本轮漏斗累计值(读不消耗, 与5分钟摘要的Swap互不干扰);
	//   注意 goroutine 可能还有 120s 超时残留没跑完, 数值略偏低, 看趋势足够。
	if len(candidates) == 0 {
		now := time.Now().Unix()
		last := e._zeroCandLogAt.Load()
		if now-last >= 300 && e._zeroCandLogAt.CompareAndSwap(last, now) {
			e.addLog(fmt.Sprintf("[扫描] 本轮0候选(近5分钟累计): 评估%d 出信号%d 价跳%d 4h缺%d 5m旧%d 4h旧%d 冷却%d 信号冷却%d 持仓%d",
				e._scanEval.Load(), e._scanSig.Load(), e._scanPriceSkip.Load(), e._scan4hSkip.Load(),
				e._scan5mStale.Load(), e._scan4hStale.Load(), e._scanCool.Load(), e._scanSigCool.Load(), e._scanHold.Load()))
		}
		return
	}
	// 候选排序: 唯一实现在 sortSigResults(包级可测函数, 语义/演进见其注释)。
	// [2026-10-11] 从 scanCycle 内联提取 —— 测试直接调 sortSigResults 真实生产函数,
	//   旧测试复刻副本(sortSliceStableForTest)当被测对象 = 假证, 已废除。
	sortSigResults(candidates)

	// 预计算本轮要开几个仓，均分保证金（防止先到先得）
	// 打印排序后顺序（前10个）
	showN := len(candidates)
	if showN > 10 {
		showN = 10
	}
	orderStr := ""
	for i := 0; i < showN; i++ {
		orderStr += fmt.Sprintf("%s%s(%.1f%%) ", candidates[i].sig.Symbol, map[bool]string{true: "空", false: "多"}[candidates[i].sig.Direction == "sell"], candidates[i].sig.Deviation)
	}
	e.addLog(fmt.Sprintf("[排序后] %d个信号: %s", len(candidates), orderStr))
	// [2026-12-08] 暂停开仓(PAUSE_ENTRY): 只停新仓, 持仓管理(SL/TP/TRAIL/超时)与平仓完全不受影响。
	// 放在排序日志之后: 暂停期仍能看到"本可以开哪些单", 用于事后对照。
	if e.entryPaused() {
		if len(candidates) > 0 {
			e.addLog(fmt.Sprintf("[暂停开仓] PAUSE_ENTRY 生效: %d个候选全部跳过(不开新仓; 持仓照常管理)", len(candidates)))
		}
		return
	}
	// Phase2 开仓闸: 以评估结束时的实时持仓为准（Phase1 期间可能已平仓）
	currentActive := len(e.executor.GetPositions())
	// [2026-12-03 P0] 同上: 用 ceiling —— 加密可超额时「4床已满」不等于「无空位」。
	//   逐候选仍在下单前用 maxPosFor(c.symbol) 复检(美股/商品代币 4 床封顶不变)。
	remainingSlots := bedsAvailable(e.maxPosCeiling(), currentActive)
	if remainingSlots <= 0 {
		if len(candidates) > 0 {
			e.addLog(fmt.Sprintf("[满仓] %d个候选未开仓（无空位，B1）", len(candidates)))
		}
		// [2026-11-24] 实盘满仓时影子必须仍能独立开仓 —— 否则"影子做实盘漏掉的单"这条对照
		//   永远失效(主循环里的并行影子分支在本 return 之后, 实测上产后 4/4 满仓全程零 [并行影子])。
		//   详见 engine/shadow_parallel_full.go 头注释。
		e.openParallelShadowOnFullBeds(candidates)
		return
	}
	// [P1-4 修复] 余额<$1 强制同步(阻塞刷新余额, 不信陈旧 paperBal):
	//   paperBal 是缓存值(上次 SyncBalance/开仓后写入), 平仓返还保证金、外部资金变动后
	//   可能陈旧 —— 信陈旧低值会误判「余额不足」而停开仓。判定前先阻塞刷新一次再看。
	if e.getPaperBal() < 1.0 {
		e.SyncBalance()
	}
	// [2026-10-29 P0] 判据走 gateBalance(): 观察模式=影子权益, 实盘=真账户可用余额。
	//   改动前用 getPaperBal(): 真账户被打到 $0.01 后, 影子开仓分支(见下方 IsObserveOnly)
	//   永远走不到 —— 观察模式在账户归零后彻底空转(实证 10-29 06:00~07:02 17 个全闸通过信号全被拦)。
	if gateBal := e.gateBalance(); gateBal < 0.5 {
		balTag := "可用余额"
		if trade.IsObserveOnly() {
			balTag = "影子可用权益"
		}
		e.addLog(fmt.Sprintf("[跳过开仓] %s$%.2f < $0.5（本轮已评估 %d 候选）", balTag, gateBal, len(candidates)))
		return
	}
	numToOpen := len(candidates)
	if numToOpen > 3 {
		numToOpen = 3
	}
	if numToOpen > remainingSlots {
		numToOpen = remainingSlots
	}
	if numToOpen <= 0 {
		return
	}
	// [P1-5 仓位口径 · P2-⑥ 2026-10-21 注释修正] 现役真实口径(2026-10-01 用户拍板, 下方 targetPerPos 起算):
	//   margin = 总权益 × 0.5 × scoreFactor(信号强度, 基准0.5, 夹取[0.5,2.0]) × balanceFactor(余额因子0.8~1.2),
	//   再被下方 maxPerPos = 总权益/目标槽数 × 0.95 (MarginSafetyPct) 封顶。
	//   —— **不是** StakePct 0.10(account.stake_pct 只是 config 声明值, 未参与现役计算)。
	// 旧注释曾写"margin = 权益 × stake_pct(0.10)"(P1-5 时期短暂口径, 已被 2026-10-01 换回), 以本注释为准。
	// 下游 calcPositionSizeFixed 的名义值上限是账户总杠杆刹车, 不再压回。
	totalEquity := e.getTotalEq()
	if totalEquity <= 0 {
		totalEquity = e.getPaperBal()
	}
	// [2026-10-26 影子虚拟资金] 观察模式不读真实权益: 用影子账户自己的曲线(默认启动 100U),
	//   让仓位/保证金/风险闸/名义硬顶全部按影子权益算 —— 与真账户(含手工仓)完全隔离。
	if trade.IsObserveOnly() {
		if seq := e.executor.ShadowEquityOr(totalEquity); seq > 0 {
			totalEquity = seq
		}
	}

	// [2026-09-13 P0] 初始持仓同步未完成前禁止开新仓 —— 防超仓硬闸。
	// 实证(09/13 08:46 实例): 主循环 08:50:47 起来, OKX 上已有的 OL/H/CASHCAT 三仓
	// 直到 08:58:32 才导入本地记录, 中间 8 分钟 [开仓预算] 显示"已有0仓"。
	// 若这 8 分钟里出满 5 个信号 = 5 新仓 + 已有 3 仓 = 8 仓 > CAP=5。
	// (60s 启动超时是必要的——不能回到"永不启动"; 但必须配这道闸才安全。)
	if atomic.LoadInt32(&e._initialPosSynced) == 0 {
		// 该函数不在主循环作用域内(无 cycle 变量), 每轮打一条; 主循环约 2~50 秒/轮, 可接受
		e.addLog("[启动] 初始持仓同步未完成, 本轮不开新仓(防超仓硬闸)")
		return
	}

	// 碎片化保护：可用余额不足以开最低保证金仓位时暂停新开仓（只平不开）
	// [2026-10-29] 同 gateBalance(): 观察模式按影子权益判, 否则真账户 $0 会连这条也踩死。
	if fragBal := e.gateBalance(); totalEquity > 0 && fragBal < minMarginPerPos {
		e.addLog(fmt.Sprintf("[跳过] 可用余额$%.2f < 最低保证金$%.2f, 暂停新开仓（碎片化保护）",
			fragBal, minMarginPerPos))
		return
	}

	// [2026-10-01 用户拍板] 单仓资金换回昨天口径: margin = 权益 × 0.5(名义50%)×强度×余额因子,
	//   再被下方"权益/槽数×0.95"封顶压到 ~19% 权益/仓 —— 与昨天实盘(赚钱的234版时期)一致。
	//   原因: 大保证金=超额保证金 → 强平价被推远(10%口径时强平贴身, INFQ 1.3%强平送钱)。
	targetPerPos := totalEquity * 0.5
	// [2026-08-17 修复] 统一用 totalEq 算每仓保证金（不再卡 paperBal）
	// 满仓时 paperBal 极低 → availPerSlot 远小于 targetPerPos → 新仓保证金缩水
	fixedMarginPerPos := targetPerPos
	// [2026-09-25 3-13] 预算日志去重：这行原来每轮扫描都打一条（有候选时 2~50 秒一条），
	//   而数值几乎从不变 —— 前端日志流被冲掉，真正要紧的 [信号]/[开仓] 反而看不到。
	//   改为「参数变了」或「距上次超过 60s」才打。
	budgetKey := fmt.Sprintf("%d|%.4f|%.4f|%d", numToOpen, fixedMarginPerPos, totalEquity, currentActive)
	if budgetKey != e._budgetLogKey || time.Since(e._budgetLogAt) > 60*time.Second {
		e._budgetLogKey = budgetKey
		e._budgetLogAt = time.Now()
		e.addLog(fmt.Sprintf("[开仓预算] 本轮开%d个 每仓$%.2f (已有%d仓 总权益$%.2f)",
			numToOpen, fixedMarginPerPos, currentActive, totalEquity))
	}

	openedThisCycle := 0
	allocatedThisCycle := 0.0 // 本轮已分配保证金累计(总杠杆刹车用)
	// [P2-14] 同轮同向敞口计数(只告警不拦截) + vol_target_sizing 的 ATR 基准(本轮候选均值)
	openedDirSyms := make(map[string][]string)
	atrRef := 0.0
	atrRefN := 0
	for _, c := range candidates {
		if c.sig.AtrPct > 0 {
			atrRef += c.sig.AtrPct
			atrRefN++
		}
	}
	if atrRefN > 0 {
		atrRef /= float64(atrRefN)
	}
	// [2026-09-12 波动率异常门] BTC当前小时已实现振幅/ATR1H > VOL_GATE_K -> 本轮不开新仓
	//   动机: 9/11 美东8:30事件脉冲(BTC 21点+3.15%=5.6x ATR), 20:56开的3笔空单全被打止损
	//   非过滤方向, 是过滤"事件脉冲"(多空都受益); K=0 关闭
	// [P1-G 2026-10-21 VOL_GATE_K 单源化] 唯一真源 = config.json risk.VOL_GATE_K(启动时 applyRiskConfig
	//   注入 env, 现役 2.5, 本行 envFloat("VOL_GATE_K") 是唯一读点);
	//   config.flex.json gates.vol_gate_k 是**已废弃占位**(现役 0), 不参与本门判定 —— 双源并存只留本处一处生效。
	//   启动日志 [启动][VOL_GATE_K] 打印双方值以便核对; 不改任何数值。
	volBlocked := false
	if vk := envFloat("VOL_GATE_K", 0); vk > 0 {
		if ratio, curR, atr1h, ok := e.btcVolRatio(); ok && ratio > vk {
			volBlocked = true
			e.addLog(fmt.Sprintf("[波动率门] BTC当前小时振幅%.2f%% = %.1fx ATR1H(%.2f%%) > %.1fx -> 本轮暂停开新仓(%d个候选)",
				curR, ratio, atr1h, vk, len(candidates)))
		}
	}
	// [P1-D 2026-10-21] Phase2 方向配额复查: 进循环时按 GetPositions() 现算方向计数,
	//   每次开仓前按候选方向复查配额(与床位复检同一时刻), 超配只 continue 跳过该候选不 break。
	//   修复: 方向配额原先只在 Phase1 快照判一次, 单轮 3-4 个同向候选连开挤掉反向床位。
	longN, shortN := 0, 0
	for _, p := range e.executor.GetPositions() {
		if p.Side == "buy" {
			longN++
		} else {
			shortN++
		}
	}
	qCfg := dirQuotaCfg{}
	if e.v2Bridge != nil {
		maxLong, shortOn, shortCap, shortWin := e.v2Bridge.DirQuota()
		qCfg = dirQuotaCfg{maxLong: maxLong, shortOn: shortOn, shortCap: shortCap, shortWin: shortWin}
	}
	quota := newPhase2DirQuota(qCfg, longN, shortN, e.executor.RecentPnls())
	for _, c := range candidates {
		if openedThisCycle >= numToOpen || volBlocked {
			break
		}

		// 每次开仓前重新检查持仓数（防止多轮scanCycle累积超开）
		totalActive := len(e.executor.GetPositions())
		if totalActive >= e.maxPosCeiling() {
			break
		}
		// [P1-D] 同一时刻复查方向配额: 超配 → continue 跳过该候选(其余方向照常竞争), 不是 break
		if ok, why := quota.allow(c.sig.Direction); !ok {
			e.addLog(fmt.Sprintf("[方向配额] %s %s %s, 跳过该候选", c.symbol, c.sig.Direction, why))
			continue
		}

		// [2026-11-25 观测] vol= 该信号 bar 的成交额相对前 12 根中位的倍数。
		//   纯观测不参与决策；用来验证「信号在爆量 bar 上是否更肥」。
		//   依据: 3 年 56.2 万爆量事件里 p<=0.36 的 30 分钟后中位 -0.231%(上涨占比 41.4%)，
		//   而 p>0.5 为 +0.043%(52.4%)；信号在 x50+ 爆量上的密度是基线的 6.6 倍。
		e.addLog(fmt.Sprintf("[信号] %s %s score=%.2f dev=%.2f%%%s %s",
			c.sig.Symbol, c.sig.Direction, c.sig.Score, c.sig.Deviation, e.volTag(c.sig.Symbol), c.sig.Reason))
		// [2026-11-24 A+] 记录"近期出过信号的币", 供 5m 缓存刷新排序(纯排队优先级)。
		e.markSigRecent(c.sig.Symbol)

		// [2026-10-29] 杠杆余额因子走 gateBalance(): 观察模式=影子权益, 实盘=paperBal(不变)。
		//   改动前直连 getPaperBal(): 真账户 $0.01 → balFactor 0.6(钱少降杠杆), 影子仓位被腰斩。
		lever := e.calcDynamicLeverage(c.sig, e.gateBalance(), len(e.executor.GetPositions()))

		// 动态保证金分配：综合信号强度、账户余额、剩余仓位
		// 1. 信号强度: score越高分越多(基准0.5)
		scoreFactor := c.sig.Score / ScoreBase
		if scoreFactor < ScoreBase {
			scoreFactor = ScoreBase
		}
		if scoreFactor > 2.0 {
			scoreFactor = 2.0
		}
		// 2. 账户余额: 余额越少越保守
		balanceFactor := 1.0
		if totalEquity < 10 {
			balanceFactor = 0.8
		} else if totalEquity > 50 {
			balanceFactor = 1.2
		}
		dynamicMargin := fixedMarginPerPos * scoreFactor * balanceFactor
		// 封顶: 单仓保证金不超过 总权益/目标仓位数×0.95（用总权益算，不卡可用余额）
		maxPerPos := totalEquity / float64(max(1, e.getDynamicMaxPos())) * MarginSafetyPct
		if dynamicMargin > maxPerPos {
			dynamicMargin = maxPerPos
		}
		// ===== 单仓 (杠杆, 保证金) 最终决策 =====
		// [2026-11-04 顺序修复] 固定顺序: ①杠杆封顶+预算夹取 ②回撤刹车 ③下限检查。
		//   旧顺序(刹车→封顶)会让封顶为了"名义不变"把刹车减掉的保证金按 lever/cap 等比放大回去
		//   (8x→4x 即 ×2), 名义敞口分毫未减 → 刹车等于没踩。现场: 2026-11-04 12:24 COST
		//   刹车 $301.14→$150.57, 紧接封顶 $150.57→$301.14, 最终名义仍 $1204 = 权益×0.95。
		// [2026-10-26] 观察模式下峰值必须取影子账户的(真账户峰值与影子权益不同源, 会误触发刹车)
		pk := math.Float64frombits(atomic.LoadUint64(&e.peakEquity))
		pk = e.executor.ShadowPeakOr(pk)
		brake := ddBrakeScale(totalEquity, pk)
		preBrakeMargin := dynamicMargin // [修复2026-11-11] 刹车前保证金(仅日志对比用); brake 由 planPositionSize 内部 line84 乘入
		plan := planPositionSize(lever, dynamicMargin, maxPerPos, envFloat("MAX_LEVERAGE_CAP", 4), brake)
		// [2026-10-27] 杠杆封顶: 只降杠杆、等比加保证金 → 名义不变(盈亏/回撤零影响), 强平距离拉远。
		// [2026-10-28 P1 修复] 封顶后必须重夹单仓预算 maxPerPos —— 见 capLeverageKeepNotionalBudget。
		//   旧实现让单仓保证金 23.75% → 41.6% 权益, 4 床需 166% → 总杠杆刹车使 4 床退化成 2 床。
		if plan.Lever != lever || plan.BudgetCut {
			if plan.BudgetCut {
				e.addLog(fmt.Sprintf("[杠杆封顶·夹预算] %s %dx→%dx 保证金$%.2f→$%.2f(封顶后$%.2f超单仓预算), 名义按预算重算 ≈$%.0f",
					c.symbol, lever, plan.Lever, dynamicMargin, plan.Margin, dynamicMargin*float64(lever)/math.Max(0.001, float64(plan.Lever)), plan.Margin*float64(plan.Lever)))
			} else {
				e.addLog(fmt.Sprintf("[杠杆封顶] %s %dx→%dx 保证金$%.2f→$%.2f (名义不变 MAX_LEVERAGE_CAP=%.0f)",
					c.symbol, lever, plan.Lever, dynamicMargin, plan.Margin, envFloat("MAX_LEVERAGE_CAP", 4)))
			}
		}
		lever, dynamicMargin = plan.Lever, plan.Margin
		// [2026-10-26 回撤刹车] 权益从峰值回撤 ≥ DD_BRAKE_PCT% → 新仓敞口 × DD_BRAKE_SCALE(默认0.5)。
		//   语义: 不是熔断(照常开仓/照常平仓), 只减新仓敞口; 权益回到 峰值×(1-pct) 以上自动恢复。
		//   必须在杠杆封顶之后执行, 否则被"名义不变"抵消(见上)。
		if brake < 1 {
			// [修复2026-11-11] brake 已由 planPositionSize 内部 line84 乘入 plan.Margin(→dynamicMargin),
			// 此处原 `dynamicMargin *= brake` 是第二次相乘: 回撤期仓位被压成 brake²=0.25 而非设计的 0.5。
			// 已删除重复乘; 日志改用 preBrakeMargin(刹车前) 对比 dynamicMargin(刹车后, 单次)。
			if nowMs := time.Now().Unix(); nowMs-atomic.LoadInt64(&lastDDBrakeLog) > 300 {
				atomic.StoreInt64(&lastDDBrakeLog, nowMs)
				recoverEquity := pk * (1 - envFloat("DD_BRAKE_PCT", 12)/100)
				rampV := envFloat("DD_BRAKE_RAMP", 0)
				fullLine := recoverEquity
				if rampV > 0 {
					fullLine = pk * ((1 - envFloat("DD_BRAKE_PCT", 12)/100) + rampV)
				}
				e.addLog(fmt.Sprintf("[回撤刹车] 权益$%.2f < 峰值$%.2f, 新仓敞口×%.2f: 名义$%.0f→$%.0f (保证金$%.2f→$%.2f) DD_BRAKE_PCT=%.0f%% 恢复线$%.2f RAMP=%.3f 满仓线$%.2f",
					totalEquity, pk, brake, preBrakeMargin*float64(lever), dynamicMargin*float64(lever), preBrakeMargin, dynamicMargin,
					envFloat("DD_BRAKE_PCT", 12), recoverEquity, rampV, fullLine))
			}
		}
		if dynamicMargin < minMarginPerPos {
			e.addLog(fmt.Sprintf("[跳过] %s 保证金$%.2f < 下限$%.2f, 跳过（碎片化保护）",
				c.symbol, dynamicMargin, minMarginPerPos))
			continue
		}

		// 计算张数
		size := e.calcPositionSizeFixed(c.symbol, c.price, lever, c.sig.Strength, dynamicMargin)
		if size <= 0 {
			e.addLog(fmt.Sprintf("[跳过] %s size=0 (ctVal可能不在缓存中)", c.symbol))
			continue
		}

		// [P2-14] vol_target_sizing(config开关, 默认false=零行为变化): 打开时按 ATR 反比缩放
		// 张数(基准=当前量): scale = 本轮候选平均ATR% / 本信号ATR% —— 高波动币少开、低波动币
		// 多开, 让单仓美元风险随波动率归一。缩放夹取[0.5, 2.0]防极端, 再按 lotSz 对齐。
		// 开关关闭时整块跳过, size 与改造前逐字节一致(见行为不变性论证)。
		if e.alertConfig.volTargetSizing && atrRef > 0 && c.sig.AtrPct > 0 {
			volScale := atrRef / c.sig.AtrPct
			if volScale < 0.5 {
				volScale = 0.5
			}
			if volScale > 2.0 {
				volScale = 2.0
			}
			if math.Abs(volScale-1) > 0.01 {
				origSize := size
				size = alignOrderSize(size*volScale, e.lotSzOf(c.symbol))
				e.addLog(fmt.Sprintf("[波动率仓位] %s ATR=%.2f%% vs 本轮基准%.2f%% → 缩放%.2f %g→%g张 (vol_target_sizing)",
					c.symbol, c.sig.AtrPct, atrRef, volScale, origSize, size))
			}
		}

		// 名义价值下限：低于minNotional的仓不够覆盖手续费
		minSize := minNotional / (c.price * e.ctValOf(c.symbol))
		if size < minSize {
			e.addLog(fmt.Sprintf("[跳过] %s 名义$%.0f < 下限$%.0f, 跳过（碎片化保护）",
				c.symbol, size*c.price*e.ctValOf(c.symbol), minNotional))
			continue
		}
		e.addLog(fmt.Sprintf("[保证金] %s score=%.2f→$%.2f (基准$%.2f×强度%.1f×余额%.1f)",
			c.symbol, c.sig.Score, dynamicMargin, fixedMarginPerPos, scoreFactor, balanceFactor))

		// 总杠杆刹车: 所有仓保证金之和 ≤ 总权益×1.0（2026-09-02 从0.98放宽到1.0:
		// 0.98时3仓已用$9.09+本次$2.18=$11.27 > $11.08×0.98=$10.86, 差$0.41开不了仓;
		// 1.0留$0余量让仓位能开满, 但仍有单笔5%风险检查兜底）
		usedMargin := e.executor.GetTotalMarginUsed() + allocatedThisCycle
		if usedMargin+dynamicMargin > totalEquity*1.0 {
			// [2026-09-16] 原 900s 冷却: 账户级刹车却惩罚单币 15 分钟。
			// 下一轮若槽位/杠杆空出, 该币应能立刻再评。改为 180s 防同分钟重复 Evaluate 刷屏。
			e.signalCooldownMu.Lock()
			e.signalCooldown[c.symbol] = time.Now().Unix() + 180
			e.signalCooldownMu.Unlock()
			e.addLog(fmt.Sprintf("[跳过] %s 总杠杆刹车: 已用$%.2f+本次$%.2f > 总权益×1.00=$%.2f",
				c.symbol, usedMargin, dynamicMargin, totalEquity*1.0)) // [P2-RISK-06] 打印值与判定值同口径(旧打 0.95 判 1.0)
			break
		}
		// [2026-11-20 P2-OPEN-05] 保证金预留已移到真正下单前(见 openWithTimeout 调用处):
		// 旧在此处累加, 被单笔风险闸/时段/ATR/组合风控拒掉的候选也虚占总杠杆刹车额度
		// → 同轮后续候选被误拦(副作用残留)。

		// size 已在上方计算并检查过，这里直接用于风险检查

		// 单笔最大账户风险检查: 美元最坏亏损 ≤ MAX_RISK_PCT×权益, 超阈值 riskCutSize 缩仓。
		// 整块提取为 perTradeRiskGate(engine_size.go) 以便直接单测 —— 测试打真实函数, 不许复刻副本。
		// [P1 修复 2026-10-11] ctVal<=0 或 SLPct<=0(数据缺失) → **拒开该候选**, 绝不跳过风险检查
		//   裸开仓: 旧 `if ctVal > 0 && c.sig.SLPct > 0` 数据缺失时整段 MAX_RISK_PCT 上限+
		//   riskCutSize 缩仓被静默跳过 = 无单笔风险上限裸开(fail-safe 反向)。数据不全不开仓。
		// 口径演进/最坏亏损定义详见 perTradeRiskGate 注释。
		gateSize, gateOK := e.perTradeRiskGate(c.symbol, c.sig.SLPct, c.price, lever, size, dynamicMargin, totalEquity, minNotional)
		if !gateOK {
			continue
		}
		size = gateSize

		// 组合级风控：相关性、VaR、回撤检查
		// 【P0修复】peak 现在用 totalEq 维护（见 SyncBalance），这里传的 totalEq 也是
		// totalEq，口径一致。旧逻辑 peak 用 paperBal 维护（偏低），totalEq 几乎永远 ≥ peak，
		// 导致 20% 组合回撤禁开仓那条熔断器一次都没触发过（grep "禁止开仓" = 0）。
		{
			currentPos := e.executor.GetPositions()
			peak := math.Float64frombits(atomic.LoadUint64(&e.peakEquity))
			totalEq := e.getTotalEq()
			if totalEq <= 0 {
				totalEq = e.getPaperBal()
			}
			e._warmupCacheMu.RLock()
			cacheCopy := make(map[string][]okx.Candle, len(e.warmupCache))
			for k, v := range e.warmupCache {
				cacheCopy[k] = v
			}
			e._warmupCacheMu.RUnlock()

			// [zme3 2026-09-07] 时段过滤: TRADE_HOURS=8-23 仅允许北京时间8~23点开新仓(禁凌晨23-8)
			// 依据: aligned_rigid 重放 HOUR_OK=8-23 → zme3 PF 2.19→2.85 EV+0.409→+0.545% (砍凌晨亏损单, 总收益不变)
			// [2026-09-08固化生产值] 默认6-23(双窗+12.8%总收益, 0-6毒时段砍掉), env可覆盖
			//
			// [2026-09-15 方向拆分] 新增 TRADE_HOURS_BUY / TRADE_HOURS_SELL，按方向覆盖 TRADE_HOURS。
			// 依据: lab_v2/mix_sweep_0915.py 配置F(=回放器 HOUR_BUY_ONLY，时段限制只拦多单)——
			//   凌晨(23-06)空单顺风/多单是毒。四窗总pnl 全正(+10.6/+21.8/+28.1/+28.8 = +89.3)，
			//   补窗(f_window_check_0915, 08-24/08-31)双双同向再 +25.8/+19.5；
			//   六窗 6/6 总pnl 全正(合计 +134.6 ≈ +2.24/天)，新增成交几乎全是空单(+95/+50/+73/+66/+104/+53)。
			// 语义: buy 用 TRADE_HOURS_BUY，sell 用 TRADE_HOURS_SELL；未设置回落 TRADE_HOURS(默认6-23)。
			//   "0-24" 表示全天放行(a=0<b=24 -> h>=0 && h<24 恒真)。
			// 注意: 本检查在逐候选循环内(continue 只跳过该候选)，方向可从 c.sig.Direction 取到。
			// [2026-09-21 P1-4 LR修复] LR 模式跳过本门:
			//   本门参数(TRADE_HOURS_BUY=6-23 北京时间)是 v6 老线口径, 会拦掉 ASIA=
			//   UTC21-23 即北京 5-7 点的 LR 合法多头时段 → 训练-服务偏斜。LR 的时段
			//   过滤由 signal 层 EvaluateLR 的 ASIA 门承担 (UTC 0-7∪21-23, 与训练
			//   逐 bar 对齐), 两门并存 = 双重过滤偏离训练口径。
			if !e.lrMode() {
				th := os.Getenv("TRADE_HOURS")
				if th == "" {
					th = "6-23"
				}
				if c.sig.Direction == "buy" {
					if v := os.Getenv("TRADE_HOURS_BUY"); v != "" {
						th = v
					}
				} else {
					if v := os.Getenv("TRADE_HOURS_SELL"); v != "" {
						th = v
					}
				}
				if th != "" && strings.Contains(th, "-") {
					parts := strings.Split(th, "-")
					a, e1 := strconv.Atoi(strings.TrimSpace(parts[0]))
					b, e2 := strconv.Atoi(strings.TrimSpace(parts[1]))
					if e1 == nil && e2 == nil {
						h := time.Now().In(asiaShanghai).Hour()
						okH := false
						if a < b {
							okH = h >= a && h < b
						} else {
							okH = h >= a || h < b
						}
						if !okH {
							// [2026-09-25 #16] 拦截原裸continue, 时段门是否生效、拦了谁完全不可见。
							// 被拦的都是过线信号(量级:每天几十条), 直接打不刷屏。
							e.addLog(fmt.Sprintf("[时段拦截] %s %s 北京%d点 不在允许时段%s", c.symbol, c.sig.Direction, h, th))
							continue
						}
					}
				}
			}
			// [zbt60 2026-09-07] ATR下限: 死水期(atr<0.3%)信号60min后EV≈0, 胜率51.6%=抛硬币
			// 依据: zbt60过线信号ATR分桶, atr 1.5-3桶EV+0.628% vs atr<0.3桶+0.008%; 回放ATR_MIN=0.3 总+83.3 vs 基线+78.4
			//
			// [2026-09-25 P0 修复] 原「市场级死水检测」(MARKET_ATR_MIN) 已删除, 并入本条。
			//   原实现有三处缺陷:
			//   ① 文案写「候选池平均ATR」, 但分母是 len(candidates)=本轮**过线信号数**,
			//      不是扫描池(419币)。只有 1 个信号时它退化成"单信号ATR过滤器",
			//      却以 break 终止整轮 —— 会连累本轮其他合法候选。
			//   ② 用**均值**判据: 一个高ATR信号就能把均值拉到 0.3 以上, 从而放行
			//      本轮所有低ATR信号 —— 恰恰是它声称要防的场景(注释里的 UP 单-2.3%)。
			//   ③ 命中后 break, 与候选 60s 冷却形成自锁环
			//      (break→写冷却→60s后同币重过线→再break)。
			//      日志实证 2026-09-25: 11:20:21 与 11:21:21 相隔正好 60s, 同币同分数。
			//   并入本条后语义更严格: 逐个候选判 ATR, 只 continue 自己, 不熔断整轮。
			//
			// [2026-09-25 回滚] 默认值一度由 0 改为 0.3, 已按用户要求回滚到 0(关闭)。
			//   回滚的直接理由: 0.3 会让信号量下降, 而当前首要目标是先把做多侧
			//   的分数口径修对、把样本跑出来; 在错误的分布上加过滤器, 只会把
			//   "样本不足"和"过滤器太严"两个原因搅在一起, 分不清是谁的锅。
			// [2026-09-28 P0] 默认值 0→0.3: 回测 106 天双跑验证 ATR≥0.3% 整体权益 2.38→4.89(+105%),
			//   做空胜率 57%→67%, 砍掉 25% 噪音单(低 ATR 死水期信号 EV≈0)。0.5% 太狠会砍好单。
			// [2026-10-01 P2] 默认值 0.3→0.05(ATRFloorPct): 0.3 对做多侧太狠, 0.05 只砍
			//   真正的死水(≈0)信号。现净效果: 死水日闸(已删)关闭, 本条按默认 0.05 生效
			//   (config.json risk.ATR_MIN=0.05 启动时注入 env, 与默认一致)。
			//   需要更严勿改代码, 设环境变量 ATR_MIN=0.3 即可; 记住它是**逐个信号**
			//   判据, 语义与原来那个"整轮熔断"的死水日闸不同。
			// [2026-11-12 分币类 ATR 地板] 美股代币的允许窗(BJT 07:00-20:00 = 美东盘后)正是波动最低
			//   的时段, 用统一下限会把整个美股腿拦死。3 年回放(exp_corrgate_1112.py, 逐币真实滑点):
			//   美股地板 0.30->0.20 = 4010->4065 笔 / 每笔 +0.368%->+0.370% / MDD 不变;
			//   再往下就烂(0.10 每笔 -11%、近30天 -34%; 全放开近30天每笔仅 +0.028% = 白干)。
			//   ATR_MIN_STOCK 未配(=0) 时行为与旧版逐字一致(全币类用 ATR_MIN)。
			am := atrGateMin(c.symbol)
			if am > 0 && c.sig.AtrPct < am {
				// [2026-09-25 #16] 拦截原裸continue。ATR_MIN 默认0.05, 命中必须能看到它拦了谁。
				e.addLog(fmt.Sprintf("[ATR拦截] %s atr=%.3f%% < %.2f", c.symbol, c.sig.AtrPct, am))
				continue
			}
			allowed, riskReason, riskScale := e.portfolioRisk.CheckPortfolioRisk(
				c.symbol, c.sig.Direction, currentPos, cacheCopy, peak, totalEq, c.sig.Strategy, c.sig.Score)
			if !allowed {
				e.addLog(fmt.Sprintf("[组合风控] %s 拒绝: %s", c.symbol, riskReason))
				continue
			}
			if riskScale > 0 && riskScale < 1.0 {
				origSize := size
				lotSz := e.lotSzOf(c.symbol)
				size = alignOrderSize(size*riskScale, lotSz)
				// [P0-1] 禁止抬到 lotSz 硬开
				if minSz := e.minSzOf(c.symbol); size < minSz {
					e.addLog(fmt.Sprintf("[跳过] %s 组合风控缩放后 %g < minSz %g", c.symbol, size, minSz))
					continue
				}
				// [P2 修复] 风险缩仓后复查 min_notional: 缩后名义跌破$5走拒单分支, 不硬开
				if notionalAfter := size * c.price * e.ctValOf(c.symbol); notionalAfter < minNotional {
					e.addLog(fmt.Sprintf("[跳过] %s 组合风控缩放后名义$%.0f < 下限$%.0f, 跳过（碎片化保护）",
						c.symbol, notionalAfter, minNotional))
					continue
				}
				e.addLog(fmt.Sprintf("[组合风控] %s 仓位缩放 %.0f%% %g→%g张",
					c.symbol, riskScale*100, origSize, size))
			}
		}

		// [2026-09-28 P0] OpenPosition 整体异步+超时: 内含 SetLeverage(4次重试)+GetBestBidAsk+
		//   PlaceOrder(3次重试) 串行网络调用, 最坏 2+ 分钟, 主循环被饿死(监控/余额全停)。
		//   改为 goroutine+60s 超时, 超时后放弃本轮开仓, 主循环继续。
		// [2026-11-09 流动性闸] 闸结果先声明, 便于 openWithTimeout 闭包捕获
		var liqOpt trade.OpenOptions
		openWithTimeout := func(size float64) (trade.OpenOutcome, error, bool) {
			var outcome trade.OpenOutcome
			var err error
			done := make(chan struct{}, 1)
			go func() {
				defer func() { done <- struct{}{} }()
				// [P1-3 修复] 下单前复检: 60s 超时后本 goroutine 不会被取消, 迟到仍会
				//   OpenPosition 下单 → 与主循环后续开仓叠加超开(实测超开6仓)。
				//   真正下单前再查一次槽位与停止状态(IsStopping), 槽满/停机则放弃下单,
				//   不让「已超时被放弃的意图」变成真实订单。
				if e.IsStopping() {
					err = fmt.Errorf("引擎停止中, 放弃下单")
					return
				}
				if nPos := len(e.executor.GetPositions()); nPos >= e.maxPosFor(c.symbol) {
					err = fmt.Errorf("下单前复检槽位已满(%d/%d), 放弃下单", nPos, e.maxPosFor(c.symbol))
					return
				}
				outcome, err = e.executor.OpenPosition(c.sig, lever, size, c.sig.SLPct, c.sig.TPPct, c.price, dynamicMargin, liqOpt)
			}()
			select {
			case <-done:
				return outcome, err, true
			case <-time.After(60 * time.Second):
				return outcome, fmt.Errorf("开仓超时60s"), false
			}
		}
		// [P2-14] 同轮同向敞口告警: 本轮即将开第3个及以上同方向非主流币仓位时, 提示组合
		// 相关性风险。只告警不拦截 —— 绝不拒单/减仓/熔断(用户明确禁止自动动作)。
		if !isMainlineCoin(c.symbol) {
			openedDirSyms[c.sig.Direction] = append(openedDirSyms[c.sig.Direction], c.symbol)
			if nSame := len(openedDirSyms[c.sig.Direction]); nSame >= 3 {
				logWarn("engine-scan",
					"[告警][SIGNAL_ANOMALY] 同轮%d个同向敞口: %s %s 本轮同向非主流币=[%s] — 组合相关性风险, 仅告警不拦截",
					nSame, c.symbol, c.sig.Direction, strings.Join(openedDirSyms[c.sig.Direction], ","))
			}
		}
		// [P1-3 修复] 开仓前复检: 逐候选评估期间槽位/引擎状态可能已变(并发平仓、停机、
		//   上一候选的超时迟到单)。下单前最后一道闸, 槽满/停机则放弃本轮开仓。
		if e.IsStopping() {
			e.addLog(fmt.Sprintf("[跳过] %s 引擎停止中, 本轮不开仓", c.symbol))
			break
		}
		if nPos := len(e.executor.GetPositions()); nPos >= e.maxPosFor(c.symbol) {
			e.addLog(fmt.Sprintf("[满仓] %s 开仓前复检槽位已满 %d/%d, 放弃开仓", c.symbol, nPos, e.maxPosFor(c.symbol)))
			break
		}
		// [2026-11-09 流动性闸] 开仓前用 400 档盘口算「吃满这一单」的往返滑点。
		// [2026-11-11 缩单闸] 语义变更 —— 超线不再拒开, 改为缩单(3年回测 4904 笔:
		//   缩单(线30bp) 每笔+0.338% PF1.46 总+4918% vs 固定50拒开 +0.271% PF1.32 总+2214%,
		//   相对下限30%/50%/70% 全输(总 −43%~-54%), 床位减半压测排序不变 → 只留 $10 绝对下限)。
		//   位置: 所有既有闸之后、观察/实盘分叉之前 —— observe_only 下同样生效、同样出日志,
		//   影子与实盘同口径(缩后的 size 同时进影子占床与真实下单)。
		if liqOn, liqMaxBP := trade.LiqGateEnabled(); liqOn {
			notional := size * c.price * e.ctValOf(c.symbol)
			lr := e.executor.LiqCheck(c.symbol, c.sig.Direction == "buy", notional)
			minN := trade.LiqMinNotional()
			minFill := trade.LiqMinFillPctFor(risk.IsStockToken(c.symbol)) // [11-17] 美股代币走专用下限
			// 缩后占计划的比例 —— 相对下限(minFill)用; notional<=0 时置 0 走默认放行分支。
			shrinkRatio := 0.0
			if notional > 0 {
				shrinkRatio = lr.ShrinkUSD / notional
			}
			switch {
			case lr.OK && lr.SlipBP <= liqMaxBP:
				liqOpt = trade.OpenOptions{LiqChecked: true, LiqFillPx: lr.FillPxStr}
				e.addLog(fmt.Sprintf("[流动性闸] %s 往返%.0fbp ≤%.0fbp 放行 计划$%.0f 400档$%.0f 吃满到第%d档 挂%.8g(最优%.8g)",
					c.symbol, lr.SlipBP, liqMaxBP, notional, lr.BookUSD, lr.FillLevels, lr.FillPx, lr.BestPx))
			case trade.ShrinkAllowed(lr.ShrinkUSD, notional, minN, minFill):
				ratio := shrinkRatio
				size = size * ratio // 张数按比例缩(影子记浮点, 实盘由 OpenPosition 对齐 lotSz)
				liqOpt = trade.OpenOptions{LiqChecked: true, LiqFillPx: lr.ShrinkPxStr}
				_fillLv := fmt.Sprintf("第%d档", lr.FillLevels)
				if lr.FillLevels <= 0 {
					_fillLv = ">400档(吃不满)"
				}
				e.addLog(fmt.Sprintf("[流动性闸] %s 往返%.0fbp > %.0fbp 缩单 计划$%.0f→线内$%.0f(开%.0f%%) 挂%.8g(最优%.8g) 缩后往返%.0fbp | 400档$%.0f 线内到第%d档/吃满需%s",
					c.symbol, lr.SlipBP, liqMaxBP, notional, lr.ShrinkUSD, ratio*100, lr.ShrinkPx, lr.BestPx, lr.ShrinkSlipBP,
					lr.BookUSD, lr.ShrinkLevels, _fillLv))
			default:
				reason := lr.Reason
				if reason == "" {
					// [11-11] 两条下限分开报, 便于事后归因是"绝对太小"还是"比例太鸡肋"。
					if lr.ShrinkUSD < minN {
						reason = fmt.Sprintf("缩单后 $%.2f < 下限 $%.0f", lr.ShrinkUSD, minN)
					} else {
						reason = fmt.Sprintf("缩单后仅计划%.1f%% < 相对下限%.1f%% ($%.2f)", shrinkRatio*100, minFill*100, lr.ShrinkUSD)
					}
				}
				e.addLog(fmt.Sprintf("[流动性闸] %s 拒开: %s (吃满往返%.0fbp, 线内最多$%.2f, 400档$%.0f)",
					c.symbol, reason, lr.SlipBP, lr.ShrinkUSD, lr.BookUSD))
				continue
			}
		}

		// [2026-10-24 观察模式] 所有闸(含槽位复检)已通过 → 只打绿圆圈日志, 不真开仓。
		//   语义: 能走到这里 = 该币满足全部开仓条件(信号/分侧/时段/踩踏/灾难/贴顶/ATS/组合风控/槽位)。
		if trade.IsObserveOnly() {
			notional := size * c.price * e.ctValOf(c.symbol)
			// [2026-10-26 纯影子·占床] 不止打日志: 建本地影子仓占住床位, 出场/冷却/连亏与实盘同路径。
			holdMin := c.sig.HoldMin
			if holdMin <= 0 {
				holdMin = 360
				if c.sig.Direction == "buy" {
					holdMin = 180
				}
			}
			if err := e.executor.OpenShadowPosition(c.symbol, c.sig.Direction, size, c.price,
				c.sig.SLPct, c.sig.TPPct, lever, holdMin, c.sig.LossExtend,
				trade.TrailArmForScore(c.sig.Strategy, c.sig.Score)); err != nil {
				e.addLog(fmt.Sprintf("[影子跳过] %s %v", c.symbol, err))
				continue
			}
			sc, sp, spf, swr := e.executor.ShadowStats()
			e.addLog(fmt.Sprintf("🟢🟢 [观察·满足全部开仓条件] %s %s score=%.4f dev=%.2f%% 价=%.8g 张数=%g 杠杆=%dx SL=%.2f%% TP=%.2f%% 名义≈$%.0f — 影子已占床(持仓%d/%d, 累计%d笔 %+.1f%% PF%.2f 胜率%.1f%%)",
				c.symbol, c.sig.Direction, c.sig.Score, c.sig.Deviation, c.price, size, lever, c.sig.SLPct, c.sig.TPPct, notional,
				len(e.executor.GetPositions()), e.executor.GetMaxPos(), sc, sp, spf, swr*100))
			continue
		}
		// [2026-11-20 P2-OPEN-05] 保证金预留在真正下单前累加(闸门全过才占额度);
		// observe 影子分支不占真实保证金, 上方 continue 已自然不累加。
		allocatedThisCycle += dynamicMargin
		outcome, err, ok := openWithTimeout(size)
		if err != nil { // [关键] fail-fast
			e.addLog(fmt.Sprintf("[开仓失败] %s: %v", c.symbol, err))
			if ok {
				// 确定失败(非超时未知态) → 回退本次预留, 不让失败候选占后续候选的额度
				allocatedThisCycle -= dynamicMargin
			}
			// [P1-3] 超时(60s)后 goroutine 不会被取消, 迟到仍可能下单成交占槽。
			//   本轮停止开新仓, 防止继续叠加「意图已放弃但订单可能落地」→ 超开。
			if !ok {
				break
			}
			if strings.Contains(err.Error(), "51001") {
				// [2026-08-31修复] 51001=合约不存在, 但开仓时设置杠杆/下单瞬时失败也可能带51001
				// (OKX限流/临时状态/数据延迟)。无差别24h永久拉黑会吞掉大量有效信号。
				// 改为: 作废规格缓存(下轮重拉真实状态) + 短暂拉黑10分钟, 偶发可恢复。
				e.client.InvalidateInstruments()
				e.executor.AddBlacklist(c.symbol, 10*time.Minute)
				e.addLog(fmt.Sprintf("[黑名单] %s: 51001(可能瞬时), 作废规格缓存+暂停10分钟", c.symbol))
			}
			if strings.Contains(err.Error(), "51087") {
				e.executor.AddBlacklist(c.symbol, 24*time.Hour)
				e.addLog(fmt.Sprintf("[黑名单] %s: 合约已下架", c.symbol))
			}
			if strings.Contains(err.Error(), "59102") {
				e.executor.AddBlacklist(c.symbol, 6*time.Hour)
				e.addLog(fmt.Sprintf("[黑名单] %s: 杠杆超限且降档无效", c.symbol))
			}
			if strings.Contains(err.Error(), "51155") {
				e.executor.AddBlacklist(c.symbol, 24*time.Hour)
				e.addLog(fmt.Sprintf("[黑名单] %s: 地区限制不可交易", c.symbol))
			}
			// 51121: 张数不是 lotSz 整数倍 —— 本地规格表和交易所不一致。
			// 死循环根因：AAOI 实盘 lotSz=0.01 / 模拟盘=1，切到模拟盘后仍用实盘规格
			// 算出 74.33 张，每 12 秒重试一次永远失败（实测刷了 100+ 次）。
			// 作废缓存下轮重拉正确规格；同时短暂拉黑，避免重拉期间继续空转。
			if strings.Contains(err.Error(), "51121") {
				e.client.InvalidateInstruments()
				e.executor.AddBlacklist(c.symbol, 10*time.Minute)
				e.addLog(fmt.Sprintf("[规格失效] %s 张数不符合lotSz，已作废规格缓存并暂停10分钟", c.symbol))
			}
			if strings.Contains(err.Error(), "51008") {
				// 余额不足：预算算的$22保证金在OKX端实际可用余额不够
				avail := e.getPaperBal()
				// [P1-4 修复] 余额<$1 强制同步(阻塞刷新, 不信陈旧 paperBal):
				//   此处 paperBal 是开仓前的缓存值, 可能已被并发扣减/返还, 信陈旧值
				//   会用错的基数反推重试张数或误 break。
				if avail < 1.0 {
					e.SyncBalance()
					avail = e.getPaperBal()
				}
				if avail <= minMarginPerPos {
					e.addLog(fmt.Sprintf("[余额不足] %s 可用余额$%.2f < 下限$%.2f, 跳过", c.symbol, avail, minMarginPerPos))
					break
				}
				// 按可用余额的 95% 算保证金，反推张数
				retryMargin := avail * 0.95
				if retryMargin < minMarginPerPos {
					e.addLog(fmt.Sprintf("[余额不足] %s 重算保证金$%.2f < 下限$%.2f, 跳过", c.symbol, retryMargin, minMarginPerPos))
					break
				}
				lotSz := e.lotSzOf(c.symbol)
				retrySize := alignOrderSize(retryMargin*float64(lever)/(c.price*e.ctValOf(c.symbol)), lotSz)
				if retrySize < lotSz {
					e.addLog(fmt.Sprintf("[余额不足] %s 可用余额只能开%.4g张(<最小%d), 跳过", c.symbol, retrySize, int(lotSz)))
					break
				}
				// 名义价值下限：低于minNotional的仓不够覆盖手续费
				if retrySize*c.price*e.ctValOf(c.symbol) < minNotional {
					e.addLog(fmt.Sprintf("[余额不足] %s 名义$%.0f < 下限$%.0f, 跳过（碎片化保护）",
						c.symbol, retrySize*c.price*e.ctValOf(c.symbol), minNotional))
					break
				}
				e.addLog(fmt.Sprintf("[余额不足] %s 可用余额$%.2f, 按可用重算→%.4g张重试", c.symbol, avail, retrySize))
				out2, err2, ok2 := openWithTimeout(retrySize)
				if ok2 && err2 == nil {
					e.addLog(fmt.Sprintf("[开仓成功] %s 按可用余额重试 张数=%g 杠杆=%dx", c.symbol, out2.Size, out2.Leverage))
					openedThisCycle++
					quota.opened(c.sig.Direction) // [P1-D] 方向配额本地计数(与 openedThisCycle 同点维护)
					e.SyncBalance()

					// 记录启动后开过仓的币种，防止启动goroutine误杀保护单
					e.openedSinceStartMu.Lock()
					e.openedSinceStart[c.sig.Symbol] = true
					e.openedSinceStartMu.Unlock()

					remainingSlots = e.getDynamicMaxPos() - len(e.executor.GetPositions())
					if remainingSlots > 0 {
						fixedMarginPerPos = targetPerPos
						if fixedMarginPerPos < minMarginPerPos {
							fixedMarginPerPos = minMarginPerPos
						}
					}
				} else {
					// [P2-4 Fix] 重试仍失败：设 3 分钟冷却，避免下一轮 scanCycle 又重试 → 循环空转
					e.executor.AddBlacklist(c.symbol, 3*time.Minute)
					e.addLog(fmt.Sprintf("[余额不足] %s 重试仍失败: %v，已冷却 3 分钟", c.symbol, err2))
				}
			}
			// 51004: 仓位超限，减半重试
			if strings.Contains(err.Error(), "51004") {
				lotSz := e.lotSzOf(c.symbol)
				retrySize := size
				for retry := 0; retry < 3; retry++ {
					retrySize = alignOrderSize(retrySize/2, lotSz)
					if retrySize < lotSz {
						e.addLog(fmt.Sprintf("[仓位超限] %s 最小仓位也不够，跳过", c.symbol))
						break
					}
					e.addLog(fmt.Sprintf("[重试] %s 仓位减半→%g张", c.symbol, retrySize))
					out2, err2, ok2 := openWithTimeout(retrySize)
					if ok2 && err2 == nil {
						e.addLog(fmt.Sprintf("[开仓成功] %s 减仓重试 张数=%g 杠杆=%dx", c.symbol, out2.Size, out2.Leverage))
						openedThisCycle++
						quota.opened(c.sig.Direction) // [P1-D] 方向配额本地计数(与 openedThisCycle 同点维护)
						e.SyncBalance()
						break
					}
					if !strings.Contains(err2.Error(), "51004") {
						e.addLog(fmt.Sprintf("[重试失败] %s: %v", c.symbol, err2))
						break
					}
				}
			}
		} else {
			// 用 outcome 的真实值：size/lever 是「意图」，OpenPosition 内部会因
			// 59102 降档同比缩小张数、按 lotSz 重新对齐、夹取止损。
			// 旧代码打意图值，导致「日志 5.43 张 vs 实际 1.93 张」的 2.8 倍误导。
			notional := outcome.Size * c.price * e.ctValOf(c.symbol)
			// [2026-09-04 措辞修正] 此处是「限价单已提交」而非「已成交」——SPK 当日因此误导排查。
			// 成交确认看后续 [OCO] 成交价= 行。
			// [2026-11-28 P0 观测列] 滞后/缓存龄/偏离 三个数与上方日志同一函数(openLagNums)取值后,
			//   一份拼日志、一份落 trades.db 观测列 —— 日志字段与账本列不可能在定义上漂移。
			//   vol 倍数单独再读一次 sigVolBurst: 它读的是最后一根【已收盘】5m, 同一调用内两次读
			//   只在 5m 边界恰好落在中间时才可能不同(概率约十万分之一), 不值得为它改日志锚点。
			lagS, cacheAgeS, devBp := e.openLagNums(c.sig.Symbol, c.sig.Price, c.sig.RefPx)
			volMult, _, _, volOK := e.sigVolBurst(c.sig.Symbol)
			if !volOK {
				volMult = 0
			}
			e.addLog(fmt.Sprintf("[下单成功] %s %s 信号价=%.4f 张数=%g 杠杆=%dx SL=%.1f%% 名义值$%.2f 保证金$%.2f%s%s (限价单, 成交与否见OCO确认)",
				c.sig.Symbol, c.sig.Direction, c.sig.Price, outcome.Size,
				outcome.Leverage, outcome.SLPct, notional,
				notional/math.Max(float64(outcome.Leverage), 1),
				openLagFmt(lagS, cacheAgeS, devBp), e.volTag(c.sig.Symbol)))
			// 观测值必须落到已登记的持仓上; 拿不到就喊出来 —— 静默丢观测值等于白改。
			if !e.executor.SetEntryExecObs(c.symbol, volMult, lagS, cacheAgeS) {
				logWarn("engine-scan", "[观测列] %s 写入失败: 持仓已不在(开仓被回滚/撤销), 该笔观测值丢失", c.symbol)
			}

			// [2026-11-24 并行影子·改序] 影子必须在实盘下单【成功之后】才开仓。
			//
			//	旧位置在实盘下单之前, 于是实盘被闸拦掉的单影子照样持有 —— 实测 POET:
			//	  18:16:18 [影子开仓] 张数=48 入=3.834
			//	  18:16:19 [开仓回滚] 开仓链路失败
			//	  18:16:19 [开仓失败] 盘口已偏离信号基准 0.861% > 0.50% (放弃不追价)
			//	产生"影子有、实盘没有"的伪样本(实盘根本不会做这单), 污染对照。
			//
			//	与"复制实盘"的区别: 实盘满仓时走 openParallelShadowOnFullBeds(影子独立扫自己 4 床),
			//	影子仍会做下实盘因满仓漏掉的信号 —— 选单差异那条样本不受影响。
			//
			//	尺寸口径: shadowSizeFor 用【影子自己的权益】, 不复用实盘 size
			//	(旧实现导致 FLNC/POET 影子保证金 = 实盘 $46, 而影子权益 $2168 按公式应为 $378)。
			if shadowParallel() && !trade.IsObserveOnly() && !e.executor.ShadowInCooldown(c.symbol) {
				sHold := c.sig.HoldMin
				if sHold <= 0 {
					sHold = 360
					if c.sig.Direction == "buy" {
						sHold = 180
					}
				}
				if sSize, sFrac := e.shadowSizeFor(c.symbol, c.sig.SLPct, c.price); sSize > 0 {
					if err := e.executor.OpenShadowPosition(c.symbol, c.sig.Direction, sSize, c.price,
						c.sig.SLPct, c.sig.TPPct, lever, sHold, c.sig.LossExtend,
						trade.TrailArmForScore(c.sig.Strategy, c.sig.Score)); err != nil {
						e.addLog(fmt.Sprintf("[并行影子跳过] %s %v", c.symbol, err))
					} else {
						sn, sp, spf, swr := e.executor.ShadowStats()
						e.addLog(fmt.Sprintf("[并行影子] %s %s 张数=%g 入=%.8g SL=%.2f%% 名义≈$%.0f frac=%.3f (影子权益基数, 累计%d笔 %+.1f%% PF%.2f 胜率%.0f%%)",
							c.symbol, c.sig.Direction, sSize, c.price, c.sig.SLPct,
							sSize*c.price*e.ctValOf(c.symbol), sFrac, sn, sp, spf, swr*100))
					}
				} else {
					e.addLog(fmt.Sprintf("[并行影子跳过] %s 影子尺寸算不出(SL=%.2f%% px=%.8g)", c.symbol, c.sig.SLPct, c.price))
				}
			}
			openedThisCycle++
			quota.opened(c.sig.Direction) // [P1-D] 方向配额本地计数(与 openedThisCycle 同点维护)
			e.lastOpenTime = time.Now()

			// 记录启动后开过仓的币种，防止启动goroutine误杀保护单
			e.openedSinceStartMu.Lock()
			e.openedSinceStart[c.sig.Symbol] = true
			e.openedSinceStartMu.Unlock()

			// 开仓后立即同步余额（OKX预扣保证金后paperBal已变）
			// 防止后续仓用旧余额计算导致分配偏大
			e.SyncBalance()
			// 用更新后的余额重新计算每仓预算
			remainingSlots = e.getDynamicMaxPos() - len(e.executor.GetPositions())
			if remainingSlots > 0 {
				// [2026-08-17 修复] 用 totalEq 替代 paperBal 计算（满仓时 paperBal 极低会压低预算）
				fixedMarginPerPos = targetPerPos
				e.addLog(fmt.Sprintf("[余额更新] 剩余%d槽 每仓$%.2f",
					remainingSlots, fixedMarginPerPos))
			}
		}
	}
	// [2026-09-16 冷却语义] Phase1 不再对「生成信号」写 900s 冷却。
	// 此处对「本轮通过门控、进入候选、但未开成仓」的币写 60s 短冷却:
	//   - 防止下一轮 scanCycle(2~50s) 对同一批候选重复 Evaluate/刷 [信号] 日志
	//   - 60s ≈ 1~3 个扫描周期, 远短于原 900s, 被 TOPN 挤掉的币很快能再竞争槽位
	// 真正开仓的币由 executor 的平仓冷却/黑名单管理, 与此无关。
	if len(candidates) > 0 {
		openedSyms := make(map[string]bool, openedThisCycle)
		// openedThisCycle 只是计数; 用 positions 反查本轮新仓不可靠(异步)。
		// 简化: 对所有候选统一 60s, 开仓成功者 executor 侧已有持仓跳过 Evaluate,
		// 短冷却不产生副作用。
		_ = openedSyms
		until := time.Now().Unix() + 60
		e.signalCooldownMu.Lock()
		for _, c := range candidates {
			e.signalCooldown[c.symbol] = until
		}
		e.signalCooldownMu.Unlock()
	}
}

// calcDynamicLeverage 动态杠杆计算
