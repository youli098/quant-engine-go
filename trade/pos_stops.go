package trade

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// pos_stops.json — 开仓止损止盈原值持久化 [2026-10-11]。
//
// 动机(10-11 实证): 带仓重启且保护单缺失时, 补挂用 Position.StopLoss/TakeProfit,
// 而重启后记录由 SyncFromOKX 新建, SL/TP 来自默认 2%/3% —— TIA 被 2% 假止损打掉
// (-3.82U), MAGIC 差 0.09% 被 3% 假止盈收走(大鱼变小鱼)。
//
// 方案: OCO 成功落地时把真实触发价落盘(与 risk_state.json 同目录、同 .bak/.tmp/rename
// 原子写, 防 CWD 漂移与半截文件); 同步导入/启动补挂时按开仓时刻匹配读回, 差 >30min
// 视为串仓不认(退回默认值), 防旧记录套到新仓头上。

const posStopsFile = "pos_stops.json"

// posStopsMaxSkewSec 记录与开仓时刻的最大偏差(秒): OCO 挂单在成交后数秒内发生。
const posStopsMaxSkewSec = 1800

type stopsRec struct {
	SL float64 `json:"sl"`
	TP float64 `json:"tp"`
	Ts int64   `json:"ts"` // 落盘时刻(≈OCO 挂出时刻)
	// [2026-11-20 实盘TRAIL跨重启] 追踪止损状态。旧文件无这三字段 → 反序列化零值
	// → 行为与改造前逐位一致(向后兼容)。
	// [2026-11-29 P3-2] best 不再只在 armed 之后落盘: 旧语义「未武装从 EntryPrice
	// 重算即可」实测让 pos_stops 永远缺 trail_best(ARX/PROS/ROBO 三仓全缺),
	// 每次重启丢峰值, 与已落盘的 highest_pnl 对不上。armed 标志仍只在真武装时写。
	TrailBest   float64 `json:"trail_best,omitempty"`
	TrailArmed  bool    `json:"trail_armed,omitempty"`
	TrailArmPct float64 `json:"trail_arm_pct,omitempty"`
	// [2026-11-20] 最高浮盈%(last 口径, 与监控行「现」和 TRAIL best 同源)。
	// 只用于日志展示, 但重启归零会让「最高X%」误导判断 —— 11-19 首日重启 10 次,
	// 三个仓全报「最高0.00%」, 与 TRAIL 实际 best 对不上。
	HighestPnl float64 `json:"highest_pnl,omitempty"`
	// [2026-11-30 超时口径修复] 开仓锚点(真实开仓时刻), 首次落盘定死, 重写只继承不刷新。
	//   Ts 是"最后写盘时刻", OCO 中途重挂/补挂会把它刷成重写时刻 → 串仓防线(|Ts-开仓时刻|>30min)
	//   把自家记录当同币旧仓拒掉。ROBO 11-28 实证: 重启时 fills 未就绪 → 开仓时刻≈同步时刻(22:40),
	//   与记录(15:05 落盘)差 7.5h → LoadHoldMin 误杀 → 退 recoveredHoldMinShort=720 兜底
	//   → 影子 600min/实盘 720min 同仓分叉。串仓校验改用本锚点(旧文件无 → 回落 Ts, 行为不变)。
	EntryTs int64 `json:"entry_ts,omitempty"`
	// [2026-11-20] 持仓上限(分钟)持久化。动机: 恢复仓的 hold 是硬编码常量
	// (recoveredHoldMinLong/Short), 与策略声明值无关 —— lr_short 的 hold_min 从 360
	// 调到 600 后, 任何重启都会把在途仓静默降回 6h, 账单上看不出差异。
	// 旧文件无此字段 → 零值 → 回落常量, 行为与改造前一致(向后兼容)。
	HoldMin int `json:"hold_min,omitempty"`
}

var posStopsMu sync.Mutex

// anchor 串仓校验用的开仓锚点: 优先 EntryTs(真实开仓时刻, 重写不刷新),
// 旧文件无 EntryTs 时回落 Ts —— 与改造前逐位一致(向后兼容)。
func (r stopsRec) anchor() int64 {
	if r.EntryTs > 0 {
		return r.EntryTs
	}
	return r.Ts
}

// posStopsPath 与 riskStatePath 同规矩: 优先 trades.db 同目录, 次 exe 目录, 兜底相对名。
// [2026-10-11 E组] 文件名带账户后缀(demo/live): 两个账户共用一份 = 切账户后
// 旧账户的止损原值串到新账户的恢复仓头上(按开仓时刻匹配也挡不住同币秒级重开)。
func (e *Executor) posStopsPath() string {
	name := "pos_stops." + e.accountTag() + ".json"
	if e.db != nil {
		if p := e.db.Path(); p != "" {
			return filepath.Join(filepath.Dir(p), name)
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return filepath.Join(filepath.Dir(exe), name)
	}
	return name
}

// SavePosStops OCO 成功落地时记录真实触发价(同币覆盖旧记录)。
func (e *Executor) SavePosStops(symbol string, sl, tp float64) {
	e.savePosStopsEntry(symbol, sl, tp, 0)
}

// SavePosStopsEntry 同 SavePosStops, 但带上真实开仓时刻(EntryTs 锚点)。
// [2026-11-30 超时口径修复] 所有生产落盘出口(persistProtectState)必须走本函数:
// EntryTs 首次落盘定死, 后续重写(OCO 重挂/补挂)只继承不刷新 —— Load* 的串仓校验
// 用它替代 Ts, 否则重写把 Ts 刷成重写时刻后, 重启时自家记录被误判同币旧仓。
func (e *Executor) savePosStopsEntry(symbol string, sl, tp float64, entryTs int64) {
	if e == nil || symbol == "" || sl <= 0 {
		return
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	m := e.loadPosStopsLocked()
	old := m[symbol]
	rec := stopsRec{SL: sl, TP: tp, Ts: time.Now().Unix()}
	// 同仓判定: 有锚点比锚点(精确), 无锚点回退旧口径(落盘距今≤30min)。
	samePos := false
	if old.Ts > 0 {
		if entryTs > 0 {
			samePos = math.Abs(float64(old.anchor()-entryTs)) <= posStopsMaxSkewSec
		} else {
			samePos = math.Abs(float64(old.Ts-time.Now().Unix())) <= posStopsMaxSkewSec
		}
	}
	// [2026-11-20] 保留同仓已落盘的 TRAIL 状态: OCO 补挂/覆盖会重走本函数,
	// 旧实现直接 m[symbol]=stopsRec{...} 会把已 armed 的 best/armed 冲成零
	// → 重启后 TRAIL 静默失效(该锁的利润锁不住)。
	if samePos {
		rec.TrailBest, rec.TrailArmed, rec.TrailArmPct = old.TrailBest, old.TrailArmed, old.TrailArmPct
		rec.HighestPnl = old.HighestPnl
		// [2026-11-20] hold 的落盘可能早于本函数(SaveHoldMin 在开仓即写, 那时 SL/TP 记录还没有),
		// 所以继承条件不能要求 old.SL>0, 只按同仓判定防串仓。
		rec.HoldMin = old.HoldMin
		if old.EntryTs > 0 {
			rec.EntryTs = old.EntryTs
		}
	}
	if rec.EntryTs == 0 && entryTs > 0 {
		rec.EntryTs = entryTs
	}
	m[symbol] = rec
	e.savePosStopsLocked(m)
}

// persistProtectState OCO 落地后的状态统一落盘(SL/TP/hold/TRAIL档位)。
// [2026-11-20 P1-1/P1-2] 两个根因一起堵:
//   P1-1: 强单档位 TrailArmPct 必须开仓即落盘 —— 旧实现未武装不落档位, 重启后
//         LoadTrailState 返回 0 → 降级全局 1.25 档 → 强单"让利润跑"设计失效;
//   P1-2: placeOCOWithPrice(首挂失败重试链/防线②收紧/启动对账补挂)成功后此前零落盘
//         → 该仓 pos_stops 无记录 → SaveTrailState 拒写、hold 退常量, 任何重启丢全部状态。
// 所有 OCO 落地路径(placeOCO/placeOCOWithPrice)统一走这里。sl<=0 时 SavePosStops 自动
// 跳过(复用旧单场景只补 hold/档位, SL/TP 依赖旧单当时的落盘)。
func (e *Executor) persistProtectState(symbol string, placedSL, placedTP float64, myPos *Position) {
	// [2026-11-30 超时口径修复] 落盘带开仓锚点(EntryTs): 串仓校验基准, 重写不刷新。
	entryTs := int64(0)
	if myPos != nil {
		if !myPos.FilledAt.IsZero() {
			entryTs = myPos.FilledAt.Unix()
		} else if !myPos.EntryTime.IsZero() {
			entryTs = myPos.EntryTime.Unix()
		}
	}
	e.savePosStopsEntry(symbol, placedSL, placedTP, entryTs)
	if myPos == nil {
		return
	}
	e.saveHoldMinEntry(symbol, e.holdMaxMinFor(myPos), entryTs)
	if myPos.TrailArmPct > 0 {
		e.SaveTrailState(symbol, 0, false, myPos.TrailArmPct)
		// [2026-11-20 观测] 强单档落盘必须可从日志验证: 11-20 全天 12 笔 TRAIL 全在
		// 1.24-1.42% 启动, 但日志没有任何一行能证明档位是 2.5 还是 0, 只能靠事后翻
		// pos_stops 文件反推。这行补齐验收真值点。
		logInfo("executor", "[TRAIL定档] %s 强单档 armPct=%.2f%% 开仓即落盘(重启可恢复)", symbol, myPos.TrailArmPct)
	}
}

// SaveTrailState 落盘实盘仓的追踪止损状态。
//
// [2026-11-20 P1-1 语义扩展] armed=false 时只更新档位 armPct: 强单档(p<=P_SPLIT→2.5%)
// 必须与武装状态无关地跨重启 —— 旧实现 !armed 直接 return, 未武装强单重启后
// LoadTrailState 返回 0 → 档位降级全局 1.25% → 浮盈 1.25~2.5% 被提前武装早平
// (11-11 假 TRAIL 事故的实盘侧同型)。
// [2026-11-20 P1-4 节流修正] 节流基准改为「上次落盘值 r.TrailBest」: 旧实现调用侧拿
// 内存单步增量当基准, 慢趋势(每 tick <0.1%entry)永不落盘 → 重启后追踪线停在武装时刻值。
//
// 只更新【已存在】的记录: 没有 SL/TP 记录说明这仓不是本引擎按几何开的(或已清理),
// 不新建记录 —— 防 ClearPosStops 之后的残留被无限复活。
func (e *Executor) SaveTrailState(symbol string, best float64, armed bool, armPct float64) {
	if e == nil || symbol == "" {
		return
	}
	if armPct <= 0 && (!armed || best <= 0) {
		return
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	m := e.loadPosStopsLocked()
	r, ok := m[symbol]
	if !ok || r.SL <= 0 {
		return
	}
	changed := false
	if armPct > 0 && r.TrailArmPct != armPct {
		r.TrailArmPct = armPct
		changed = true
	}
	// [2026-11-29 P3-2 根因] best 必须与 armed 无关地落盘: 旧实现只在 armed 时写,
	//   于是【未武装仓的 pos_stops 永远没有 trail_best】—— 每次重启丢峰值, 退化成
	//   "重启后的最低价"(实测 ARX/PROS/ROBO 三仓全缺该字段, PROS 与已落盘的
	//   highest_pnl 差 2.55pp, 峰值交叉校验每 tick 告警)。
	//   armed 标志仍只在真武装时置 true —— ClearTrailArmed 的契约不变。
	if best > 0 {
		// 与上次落盘值比较: 相对漂移 >0.01% 才写(0.01% 远小于 gap 0.1%, 恢复精度足够);
		// 首次写入(r.TrailBest<=0)必写。
		if r.TrailBest <= 0 || math.Abs(best-r.TrailBest)/r.TrailBest > 0.0001 {
			r.TrailBest = best
			changed = true
		}
	}
	if armed && best > 0 && !r.TrailArmed {
		r.TrailArmed = true
		changed = true
	}
	if changed {
		m[symbol] = r
		e.savePosStopsLocked(m)
	}
}

// ClearTrailArmed 把落盘的武装标志清回 false(档位上调后旧档的 TrailArmed 失效)。
//
//	保留 trail_best: 峰值浮盈是客观事实, 恢复后仍要用它判断"够不够新档";
//	也不动 trail_arm_pct —— 下次武装时按当前生效档位重新写入。
//	(2026-11-28 arm 7->10: 不清盘的话每次重启都会先读回 true, 面板短暂误显"已上膛")
func (e *Executor) ClearTrailArmed(symbol string) {
	if e == nil || symbol == "" {
		return
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	m := e.loadPosStopsLocked()
	r, ok := m[symbol]
	if !ok || !r.TrailArmed {
		return
	}
	r.TrailArmed = false
	m[symbol] = r
	e.savePosStopsLocked(m)
}

// LoadTrailState 读回追踪止损状态。串仓口径与 LoadPosStopsAt 完全一致
// (记录落盘时刻与开仓时刻差 >30min 视为同币旧记录, 不认)。
// [2026-11-20 P1-1] 未武装记录也返回档位 armPct(best=0/armed=false): 强单档跨重启
// 独立于武装状态, 与 SaveTrailState 的语义扩展对称。
func (e *Executor) LoadTrailState(symbol string, filledAt time.Time) (best float64, armed bool, armPct float64, ok bool) {
	if e == nil || symbol == "" {
		return 0, false, 0, false
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	r, exists := e.loadPosStopsLocked()[symbol]
	if !exists {
		return 0, false, 0, false
	}
	if !filledAt.IsZero() && math.Abs(float64(r.anchor()-filledAt.Unix())) > posStopsMaxSkewSec {
		return 0, false, 0, false
	}
	if r.TrailBest <= 0 {
		if r.TrailArmPct > 0 {
			return 0, false, r.TrailArmPct, true
		}
		return 0, false, 0, false
	}
	// [2026-11-28 P1] 未武装也必须返回 best —— 与 ClearTrailArmed 的契约对称("保留 trail_best,
	//   峰值浮盈是客观事实")。旧实现只要 armed=false 就丢 best, 于是:
	//   ① 面板「峰值」在每次重启后凭空缩水(AT 实测 trail_best 0.05179 → 恢复成 best=0 →
	//      首个 tick 用现价重算成 0.05205, 峰值 9.22% 变 8.76%);
	//   ② 档位上调后 trailStep 会主动清 armed, 清完再重启就永久丢掉"这仓曾经到过 9.2%"这个事实,
	//      shouldResetArmed/面板上膛判定的基准随之失真。
	//   安全性: 未武装仓带着 best 回来只会让"armed 与否"按真实峰值重新判一次, 与从未重启等价;
	//   已武装仓走的仍是下面的 return(best,true,...), 行为逐位不变。
	return r.TrailBest, r.TrailArmed, r.TrailArmPct, true
}

// SaveHighestPnl 落盘最高浮盈%(last 口径)。
// 调用方只需说"创新高了", 节流由本函数负责: 距【上次落盘值】>= saveHighestPnlMinDelta 才写。
// [2026-11-20] 动机: HighestPnl 只在内存, 重启归零 → 监控行「最高0.00%」与 TRAIL 实际
// best 对不上(11-19 首日重启 10 次, 三个仓全报 0.00%)。
//
// [2026-11-28 P1 修] 节流基准从"本 tick 增量"改成"距上次落盘值"。
//
//	旧实现在 engine_monitor 用 `highNew - pos.HighestPnl >= 0.1` 判节流, 而 pos 是
//	GetPositions() 的深拷贝(engine_price.go 注释「pos已经是深拷贝, 直接用」) ——
//	那比的是【本 tick 的增量】, 不是【距上次落盘的增量】。峰值以 <0.1pp 的小步爬升时
//	永远不触发落盘 → 落盘值系统性偏低。实测 ROBO 2026-11-28: 重启前内存峰值 8.67%,
//	落盘只有 8.29%, 丢 0.38pp(重启后监控行「最高」跟着错)。
//	现在把节流挪进本函数 —— 唯一持有"上次落盘值"的位置, 基准不可能再错。
//	单调 + 只增的语义不变(低于已落盘值一律不写)。
const saveHighestPnlMinDelta = 0.1

func (e *Executor) SaveHighestPnl(symbol string, pnlPct float64) {
	if e == nil || symbol == "" || pnlPct <= 0 {
		return
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	m := e.loadPosStopsLocked()
	r, ok := m[symbol]
	if !ok || r.SL <= 0 {
		return
	}
	if pnlPct-r.HighestPnl < saveHighestPnlMinDelta {
		return // 距上次落盘 <0.1pp: 不写(节流)。含 pnlPct <= r.HighestPnl 的情形(单调不回退)。
	}
	r.HighestPnl = pnlPct
	m[symbol] = r
	e.savePosStopsLocked(m)
}

// LoadHighestPnl 读回最高浮盈%。串仓口径与 LoadPosStopsAt 完全一致。
func (e *Executor) LoadHighestPnl(symbol string, filledAt time.Time) (pnlPct float64, ok bool) {
	if e == nil || symbol == "" {
		return 0, false
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	r, exists := e.loadPosStopsLocked()[symbol]
	if !exists || r.HighestPnl <= 0 {
		return 0, false
	}
	if !filledAt.IsZero() && math.Abs(float64(r.anchor()-filledAt.Unix())) > posStopsMaxSkewSec {
		return 0, false
	}
	return r.HighestPnl, true
}

// SaveHoldMin 落盘本仓的持仓上限(分钟)。开仓即写(早于 OCO 落盘):
// 记录不存在则新建, 此时 SL/TP 为 0 —— LoadPosStopsAt 因 r.SL<=0 会拒绝,
// 不影响止损链路; 随后的 SavePosStops 会补齐 SL/TP 并继承本字段。
func (e *Executor) SaveHoldMin(symbol string, holdMin int) {
	e.saveHoldMinEntry(symbol, holdMin, 0)
}

// saveHoldMinEntry 同 SaveHoldMin, 带开仓锚点(EntryTs)。
// [2026-11-30 超时口径修复] 开仓即写的记录也要带锚点: 否则重启时 fills 未就绪
// (开仓时刻≈同步时刻), LoadHoldMin 的串仓偏差校验把自家记录拒掉 → 退常量
// (ROBO 11-28 实证: 落盘 600 被拒, 退 recoveredHoldMinShort=720, 同仓影子/实盘分叉)。
func (e *Executor) saveHoldMinEntry(symbol string, holdMin int, entryTs int64) {
	if e == nil || symbol == "" || holdMin <= 0 {
		return
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	m := e.loadPosStopsLocked()
	r := m[symbol]
	if r.HoldMin == holdMin && r.Ts > 0 && (entryTs <= 0 || r.EntryTs == entryTs) {
		return
	}
	r.HoldMin = holdMin
	if r.Ts == 0 {
		r.Ts = time.Now().Unix()
	}
	if r.EntryTs == 0 && entryTs > 0 {
		r.EntryTs = entryTs
	}
	m[symbol] = r
	e.savePosStopsLocked(m)
}

// LoadEntryAnchor 读回开仓锚点(真实开仓时刻)。与其它 Load* 不同: 本函数的用途恰恰是
// "开仓时刻未知时从记录推定", 因此不做偏差校验 —— 防串仓靠新鲜度上限(48h: 恢复仓
// 最长持有 720min×续期上限 3x=36h, 48h 覆盖且远小于同币重开间隔)。旧文件无 EntryTs
// 回落 Ts(首写时刻≈开仓时刻), 行为向后兼容。
func (e *Executor) LoadEntryAnchor(symbol string) (int64, bool) {
	if e == nil || symbol == "" {
		return 0, false
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	r, exists := e.loadPosStopsLocked()[symbol]
	if !exists {
		return 0, false
	}
	ts := r.anchor()
	now := time.Now().Unix()
	if ts <= 0 || ts > now || now-ts > 48*3600 {
		return 0, false
	}
	return ts, true
}

// LoadHoldMin 读回持仓上限(分钟)。串仓口径与 LoadPosStopsAt 一致:
// 记录锚点与开仓时刻差 >30min 视为同币旧记录, 不认(调用方回落常量)。
// [2026-11-30] 偏差校验基准从 Ts(最后写盘时刻)换成 anchor()(EntryTs 开仓锚点):
// OCO 中途重挂/补挂会把 Ts 刷成重写时刻, 旧基准把自家记录误判成串仓。
func (e *Executor) LoadHoldMin(symbol string, filledAt time.Time) (int, bool) {
	if e == nil || symbol == "" {
		return 0, false
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	r, exists := e.loadPosStopsLocked()[symbol]
	if !exists || r.HoldMin <= 0 || r.Ts <= 0 {
		return 0, false
	}
	if !filledAt.IsZero() && math.Abs(float64(r.anchor()-filledAt.Unix())) > posStopsMaxSkewSec {
		return 0, false
	}
	return r.HoldMin, true
}

// LoadPosStopsAt 按开仓时刻读回原止损止盈。
// filledAt 与记录时刻差 >30min 视为串仓(同币旧记录), 返回 false 由调用方走默认值。
// [P2-① 修复] filledAt 零值(开仓时刻未知)不再整体旁路串仓防线:
//
//	旧实现在 filledAt.IsZero() 时直接跳过偏差校验 → 任意陈旧同币记录(几天前的仓)
//	都能套到新仓头上 = 30min 串仓防线整体失效。新行为: 零值降级为保守校验 ——
//	仅认【记录落盘时刻距今 ≤30min】的记录(OCO 挂单落盘≈开仓时刻, 新记录才可能是
//	这个仓的), 超期一律拒绝走默认值; 并 logWarn 留痕。
//	(调用方在 trade/executor.go 与 engine/, 本路禁改, 零值告警在此函数内发出。)
func (e *Executor) LoadPosStopsAt(symbol string, filledAt time.Time) (float64, float64, bool) {
	if e == nil || symbol == "" {
		return 0, 0, false
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	r, ok := e.loadPosStopsLocked()[symbol]
	if !ok || r.SL <= 0 {
		return 0, 0, false
	}
	if filledAt.IsZero() {
		logWarn("executor", "[止损原值] %s filledAt零值(开仓时刻未知), 降级保守校验: 仅认落盘距今≤%dmin的记录(ts=%d)",
			symbol, posStopsMaxSkewSec/60, r.Ts)
		if math.Abs(float64(r.Ts-time.Now().Unix())) > posStopsMaxSkewSec {
			logWarn("executor", "[止损原值] %s 记录落盘距今超%dmin且开仓时刻未知, 按串仓拒绝(走默认值)", symbol, posStopsMaxSkewSec/60)
			return 0, 0, false
		}
		return r.SL, r.TP, true
	}
	if math.Abs(float64(r.anchor()-filledAt.Unix())) > posStopsMaxSkewSec {
		return 0, 0, false
	}
	return r.SL, r.TP, true
}

// ClearPosStops 仓位终结(正常平仓/强平/幽灵清理)后清除, 防旧记录套新仓。
func (e *Executor) ClearPosStops(symbol string) {
	if e == nil || symbol == "" {
		return
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	m := e.loadPosStopsLocked()
	if _, ok := m[symbol]; !ok {
		return
	}
	delete(m, symbol)
	e.savePosStopsLocked(m)
}

// retirePos 本地仓记录终结: 删持仓表项 + 清 pos_stops 状态(SL/TP/TRAIL/hold/最高浮盈)。
// [2026-11-20 P1-3] ClearPosStops 此前全项目零生产调用 → 平仓后旧记录永不清,
// 同币 30min 内重开时 SavePosStops 继承块把上一仓 TrailArmed/best/HoldMin 套进新仓
// (假武装/假追踪线), 文件也无限增长。所有 delete(e.positions,…) 统一走这里。
func (e *Executor) retirePos(sym string) {
	delete(e.positions, sym)
	e.ClearPosStops(sym)
}

func (e *Executor) loadPosStopsLocked() map[string]stopsRec {
	m := map[string]stopsRec{}
	b, err := os.ReadFile(e.posStopsPath())
	if err != nil {
		return m
	}
	var file struct {
		Stops map[string]stopsRec `json:"stops"`
	}
	if json.Unmarshal(b, &file) == nil && file.Stops != nil {
		m = file.Stops
		return m
	}
	// [2026-11-20 P2-PERS-07] 主文件损坏绝不静默返回空表: 空表下一次保存即全 symbol
	// 记录蒸发(在途仓 SL/TP/TRAIL/hold 一次性丢)。回退 .bak(savePosStopsLocked 每次
	// 保存都留)并留痕。
	logError("executor", "[止损原值] %s 解析失败, 尝试回退 .bak", e.posStopsPath())
	if b2, err2 := os.ReadFile(e.posStopsPath() + ".bak"); err2 == nil {
		var fb struct {
			Stops map[string]stopsRec `json:"stops"`
		}
		if json.Unmarshal(b2, &fb) == nil && fb.Stops != nil {
			logWarn("executor", "[止损原值] 已从 .bak 恢复 %d 条记录", len(fb.Stops))
			return fb.Stops
		}
	}
	logError("executor", "[止损原值] .bak 也不可用 —— 状态丢失, 在途仓将退 fallback 几何")
	return m
}

// savePosStopsLocked 原子写(.bak→.tmp→rename), 与 saveRiskStateLocked 同款。
func (e *Executor) savePosStopsLocked(m map[string]stopsRec) {
	b, err := json.Marshal(struct {
		Stops map[string]stopsRec `json:"stops"`
	}{Stops: m})
	if err != nil {
		logWarn("executor", "[止损原值] 序列化失败, 保留旧文件: %v", err)
		return
	}
	path := e.posStopsPath()
	if old, rerr := os.ReadFile(path); rerr == nil {
		_ = os.WriteFile(path+".bak", old, 0644)
	}
	tmp := path + ".tmp"
	if werr := os.WriteFile(tmp, b, 0644); werr != nil {
		logWarn("executor", "[止损原值] 写临时文件失败, 保留旧文件: %v", werr)
		return
	}
	if rerr := os.Rename(tmp, path); rerr != nil {
		logWarn("executor", "[止损原值] 原子替换失败, 保留旧文件: %v", rerr)
	}
}
