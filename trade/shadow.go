package trade

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ===== [2026-10-26 纯影子·占床] =====
//
// 用户要求「影子必须和实盘一模一样」。原 observe_only 只打 🟢🟢 日志不开仓, 结果是:
//
//	① 不占床位 -> 影子记的信号比真开多 20~30%;
//	② 没有持仓 -> 没有出场、没有连亏、没有冷却 -> 后面所有行为都不可能等价。
//
// 本文件的语义: 影子仓位是**真仓位的本地镜像**
//   - [2026-11-24] 建仓写入独立的 e.shadowPos(不再与实盘共表) -> 影子有自己的一币一仓/4 床,
//     实盘侧全部遍历天然看不见影子(nakedSuspects/OCO覆盖/插针保护都不会误伤)
//   - SL/TP 由 CheckShadowPositions 按交易所 OCO 语义判定(2s 一轮, 触发价成交, 止损再吃穿仓 0.3pp)
//   - 超时走既有 ClosePositionLimit 分支 -> 落到 shadowClose(市价=当前ticker)
//   - 平仓复用生产 setCooldownByPnl: 15min/多单4h 冷却 + 逐币连亏 2 笔->24h, 与实盘同一套状态机
//   - 交易所侧零写操作(okx.SetShadowNoWrite 在客户端层 fail-closed 再兜一层)
const shadowSlipPct = 0.003 // 止损穿仓 0.3pp(与回测/实盘同口径)

// OpenShadowPosition 影子开仓(不入交易所, 只写本地表占床)。
// 入参全部来自引擎扫描时点: 与真开仓同一批值(price=当时参考价, slPct/tpPct=已过地板/帽钳的终值)。
// cooldownsSetShadow 影子平仓后写自己的冷却。自行加锁——调用点(shadowClose)此时未持锁。
func (e *Executor) cooldownsSetShadow(symbol string, d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shadowCooldowns == nil {
		e.shadowCooldowns = make(map[string]time.Time)
	}
	e.shadowCooldowns[symbol] = time.Now().Add(d)
}

// ShadowInCooldown 影子是否在该币的重入冷却期内(与实盘 IsInCooldown 互不影响)。
func (e *Executor) ShadowInCooldown(symbol string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if t, ok := e.shadowCooldowns[symbol]; ok && time.Now().Before(t) {
		return true
	}
	return false
}

// shadowParallelOn 并行影子开关(trade 侧读同一个 env, 与 engine.shadowParallel 同源)。
// 用于决定"实盘模式下是否也恢复/驱动影子仓"。
func shadowParallelOn() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SHADOW_PARALLEL")))
	return v == "1" || v == "true" || v == "yes"
}

func (e *Executor) OpenShadowPosition(symbol, side string, size, price, slPct, tpPct float64, lever, holdMin int, lossExtend bool, trailArmPct float64) error {
	if symbol == "" || size <= 0 || price <= 0 || slPct <= 0 {
		return fmt.Errorf("影子开仓参数非法: %s size=%g px=%g sl=%g", symbol, size, price, slPct)
	}
	if side != "buy" && side != "sell" {
		return fmt.Errorf("影子开仓方向非法: %s", side)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, dup := e.shadowPos[symbol]; dup {
		return fmt.Errorf("影子: %s 已有持仓", symbol)
	}
	// [2026-12-04] 与实盘同口径: 加密可超额(maxPosCrypto), 美股/商品代币仍 maxPos。
	// 旧实现写死 e.maxPos → 实盘开第 5 床起影子全部跳过, 对照失效(实测 DATA 被跳过)。
	if lim := e.bedLimitFor(symbol); len(e.shadowPos) >= lim {
		return fmt.Errorf("影子: 满仓 %d/%d", len(e.shadowPos), lim)
	}
	var sl, tp float64
	if side == "sell" {
		sl = price * (1 + slPct/100)
		if tpPct > 0 {
			tp = price * (1 - tpPct/100)
		}
	} else {
		sl = price * (1 - slPct/100)
		if tpPct > 0 {
			tp = price * (1 + tpPct/100)
		}
	}
	ctv := safeInstVal(func() float64 { return e.ctValOf(symbol) })
	lot := safeInstVal(func() float64 { return e.lotSzOf(symbol) })
	if lot <= 0 {
		lot = 1
	}
	// [2026-10-26 对齐实盘杠杆封顶] 实盘开仓前 applyOpenLeverageCap: 按 SL 把杠杆封到
	//   100/(slPct/0.85 + 300×mmr), 保证金随之上升(名义不变, 强平被推远)。
	//   影子必须同口径, 否则保证金/拒单/强平价全都对不上。
	mmr := 0.0
	if ctv > 0 { // 合约规格拿到了才查 mmr(单测零值 client 会走网络超时, 生产启动后必有缓存)
		mmr = safeInstVal(func() float64 { return e.client.GetMMR(symbol, math.Abs(size)) })
	}
	if mmr <= 0 || mmr >= 0.5 {
		mmr = 0.005 // 拿不到 mmr: 按 0.5% 保守默认
	}
	if cap := openLeverageCap(slPct, mmr); cap >= 1 && lever > cap {
		logWarn("executor", "[影子·杠杆封顶] %s SL=%.2f%% mmr=%.2f%%: %dx→%dx (保证金随降档上升, 名义不变)",
			symbol, slPct, mmr*100, lever, cap)
		lever = cap
	}
	// 影子账户保证金校验: 与交易所"可用保证金不足直接拒单"同语义(fail-closed, 不硬开)
	notionalPre := size * price * ctv
	marginNeed := 0.0
	if lever > 0 {
		marginNeed = notionalPre / float64(lever)
	}
	if marginNeed > 0 {
		eq, used := e.shadowAcctLocked()
		if eq-used < marginNeed {
			return fmt.Errorf("影子: 保证金不足 需$%.2f 可用$%.2f(权益$%.2f 已用$%.2f)", marginNeed, eq-used, eq, used)
		}
	}
	now := time.Now()
	p := &Position{
		Symbol:       symbol,
		Side:         side,
		EntryPrice:   price,
		Size:         size,
		StopLoss:     sl,
		TakeProfit:   tp,
		AlgoID:       "SHADOW", // 看门狗据此跳过(影子无需交易所保护单)
		EntryTime:    now,
		FilledAt:     now,
		Filled:       true,
		HoldMaxMin:   holdMin,
		HoldFixed:    true,
		CtVal:        ctv,
		Leverage:     lever,
		LotSz:        lot,
		Shadow:       true,
		ShadowMargin: marginNeed,
		// [2026-12-04 保证金口径TRAIL] 与实盘同源: 影子仓也写「真实保证金」= 名义/杠杆(封顶后),
		// 让 effectiveLeverage 能用「名义÷Margin」反算, 而不是退化到 Leverage 字段 ——
		// 否则影子账与实盘账的 TRAIL 门槛可能走不同来源, 「影子 vs 实盘」对照会混进第三变量。
		Margin: marginNeed,
		// [2026-11-03 补漏] 观察态全部走这个函数开仓, 与 OpenPosition 是两条平行路径。
		//   漏了这行 → 影子仓 LossExtend 恒 false, 超时续期永不生效(实测 BOT 21:36 到点即平)。
		LossExtend: lossExtend,
		// [2026-11-07 p分层TRAIL] 与实盘 OpenPosition 同口径: 强单 arm 2.5, 弱单 0=全局 1.25。
		//   缺这行 → 影子强单全部退回全局档, 影子账无法验证 p 分层(与 LossExtend 同类坑)。
		TrailArmPct: trailArmPct,
	}
	e.shadowMarginUsed += marginNeed
	e.shadowPos[symbol] = p
	e.noPosRounds[symbol] = 0
	e.saveShadowLocked()
	notional := size * price * p.CtVal
	trailDesc := "全局档"
	if trailArmPct > 0 {
		trailDesc = fmt.Sprintf("强单档%.2f", trailArmPct)
	}
	logWarn("executor", "[影子开仓·占床] %s %s 入=%s 张数=%g %dx SL=%.2f%%(%.6g) TP=%.2f%%(%.6g) 名义≈$%.0f TRAIL=%s 持仓=%d/%d",
		symbol, side, formatPrice(price), size, lever, slPct, sl, tpPct, tp, notional, trailDesc, len(e.shadowPos), e.maxPos)
	return nil
}

// CheckShadowPositions 影子 OCO: 逐影子仓比对最新价与 SL/TP, 命中即按触发价平(止损再吃 0.3pp 穿仓)。
// 由 CheckNakedPositions 每轮(主循环 ~2s)调用; 只读 ticker, 不写交易所。
func (e *Executor) CheckShadowPositions() {
	// [2026-11-24 并行影子] 原来这里 `if !observeOnly { return }` —— 实盘模式下影子的 SL/TP/超时
	//   判定整段不跑, 影子仓会永远挂着。分表后影子仓已不在 e.positions(实盘遍历看不见它),
	//   由本函数(经 CheckNakedPositions 每 ~2s 调一次)独立驱动, 与实盘模式无关。
	e.mu.RLock()
	syms := make([]string, 0, len(e.shadowPos))
	for s, p := range e.shadowPos {
		if p != nil && p.Shadow && !p.Closing {
			syms = append(syms, s)
		}
	}
	e.mu.RUnlock()
	if len(syms) == 0 {
		return
	}
	px, err := e.client.GetTickersBatch()
	if err != nil || len(px) == 0 {
		return // 取价失败不猜价: 下一轮再试(绝不按 0 价结算)
	}
	for _, s := range syms {
		price := px[s]
		if price <= 0 {
			continue
		}
		e.mu.RLock()
		p := e.shadowPos[s]
		e.mu.RUnlock()
		if p == nil || !p.Shadow || p.Closing {
			continue
		}
		if e.ShadowTryExit(p, price) {
			continue
		}
		if p.HoldMaxMin > 0 && time.Since(p.FilledAt) >= time.Duration(p.HoldMaxMin)*time.Minute {
			e.shadowClose(p, fmt.Sprintf("影子超时平仓:%dmin", p.HoldMaxMin), price)
		}
	}
}

// ShadowForceCloseTimeout 影子超时平仓的**第二驱动点**（engine 层 WS 循环调用）。
//
// [2026-11-25 修 bug] 影子超时原来只存在于 CheckShadowPositions()（2s REST 轮询），
//
//	而那个函数挂在 CheckNakedPositions() 的 CAS 锁后面（engine_core.go:_checkingNaked）。
//	一旦这轮检查卡住（REST 限流/网络阻塞），锁永不释放 → 影子超时永不触发。
//	实测 2026-11-25 HYUNDAI 影子仓持有 778 分钟（HoldMaxMin=600），实盘同一笔 18:06
//	已按超时平掉，影子一直挂着；当日 30 笔影子平仓全部是 TRAIL，超时 0 笔。
//
// 与 ShadowTryExit 的分工: SL/TP 由价格触发（谁先到谁赢），超时是"价格一直没动"的兜底，
//
//	因此 engine 层调用顺序必须是 checkPositionPriceEx 之后再调本函数。
//
// 返回 true 表示本函数真的执行了平仓（调用方据此 continue）。
func (e *Executor) ShadowForceCloseTimeout(p *Position, price float64) bool {
	if p == nil || price <= 0 || !p.Shadow {
		return false
	}
	if p.HoldMaxMin <= 0 || p.FilledAt.IsZero() {
		return false
	}
	if time.Since(p.FilledAt) < time.Duration(p.HoldMaxMin)*time.Minute {
		return false
	}
	e.shadowClose(p, fmt.Sprintf("影子超时平仓:%dmin", p.HoldMaxMin), price)
	return true
}

// shadowClose 按给定成交价结算影子仓: 复用生产冷却/连亏状态机, 不写交易所、不写真账。
func (e *Executor) shadowClose(p *Position, reason string, price float64) {
	if p == nil || price <= 0 {
		return
	}
	e.mu.Lock()
	cur, ok := e.shadowPos[p.Symbol]
	if !ok || !cur.Shadow || cur.Closing {
		e.mu.Unlock()
		return
	}
	// [2026-10-27 P0 修复] 同 ShadowTryExit: 调用点传的是持仓副本, 指针永不相等,
	//   导致影子平仓全程静默返回。改为身份等价校验后以表内真身为准。
	if cur != p && (cur.EntryPrice != p.EntryPrice || !cur.FilledAt.Equal(p.FilledAt)) {
		e.mu.Unlock()
		return
	}
	p = cur
	p.Closing = true
	e.mu.Unlock()

	var pnl float64
	if p.Side == "buy" {
		pnl = (price/p.EntryPrice - 1) - e.fee*2
	} else {
		pnl = (1 - price/p.EntryPrice) - e.fee*2
	}
	// [2026-11-24 隔离] 只写影子自己的冷却表, 绝不碰实盘风控状态机。
	//   冷却时长仍用同一套 reentryCooldownMin(盈利/亏损各 30min, 多单 4h), 口径与实盘一致,
	//   但连亏计数/日内亏损/动态空闸这些实盘闸一律不受影子影响。
	cd := reentryCooldownMin(pnl, p.Side)
	e.cooldownsSetShadow(p.Symbol, cd)

	e.mu.Lock()
	// [2026-11-24 分表] 只从 shadowPos 删。绝不能走 retirePos —— 它删的是 e.positions(实盘表),
	//   分表后会把"同 symbol 的实盘仓"误删(影子与实盘可以同时持有不同币, 但同币共用 retirePos 的 key 语义)。
	delete(e.shadowPos, p.Symbol)
	// [2026-11-07] 启动资金兜底: 未初始化时 shadowStartEq=0 会让账户收益率恒为 0%。
	//   只填默认值, 不能调 shadowAcctLocked() —— 那个会顺带从磁盘恢复持仓/流水,
	//   在"刚 delete 掉本仓"的时点调用会把本仓装回来(实测 Z-USDT-SWAP 开第二仓直接报"已有持仓")。
	if e.shadowStartEq <= 0 {
		e.shadowStartEq = shadowStartEquityDefault
	}
	// 影子账户: 权益 += 本笔盈亏(U), 释放占用保证金
	notional0 := p.Size * p.EntryPrice * p.CtVal
	if notional0 <= 0 {
		notional0 = p.Size * p.EntryPrice
	}
	e.shadowEquity += pnl * notional0
	if e.shadowEquity > e.shadowPeak {
		e.shadowPeak = e.shadowEquity
	}
	if p.ShadowMargin > 0 {
		e.shadowMarginUsed -= p.ShadowMargin
		if e.shadowMarginUsed < 0 {
			e.shadowMarginUsed = 0
		}
	}
	// [2026-10-27] 落盘移到计数之后: 原来先 save 再 ++, 落盘的账本永远少一笔
	n := len(e.shadowPos)
	e.shadowClosed++
	e.shadowPnlSum += pnl
	if pnl > 0 {
		e.shadowWinGross += pnl
		e.shadowWins++
	} else {
		e.shadowLossGross += -pnl
	}
	// [2026-11-01] 影子成交明细落盘(前端「最近成交」要把影子一起显示)。
	//   与记账同锁域: 这里 e.mu 已持有, 直接走 Locked 变体。
	entryAt := p.FilledAt
	if entryAt.IsZero() {
		entryAt = p.EntryTime
	}
	entryStr := ""
	var entryMs int64
	if !entryAt.IsZero() {
		entryStr = entryAt.Format("2006-01-02 15:04:05")
		entryMs = entryAt.UnixMilli() // [2026-11-09 时区修复] 毫秒与 ExitMs 同口径, 分析/排序用它
	}
	e.recordShadowTradeLocked(ShadowTrade{
		Symbol: p.Symbol, Side: p.Side, Entry: p.EntryPrice, Exit: price,
		PnlPct: pnl * 100, PnlU: pnl * notional0, Size: p.Size, CtVal: p.CtVal,
		Leverage: p.Leverage, Reason: reason, EntryTime: entryStr, EntryMs: entryMs,
	})
	e.saveShadowLocked()
	// [2026-11-07] 日志口径与看板对齐: 账户收益率(权益/启动资金)为主, 逐笔收益率之和为辅。
	//   sumPct 是"每笔收益率直接相加", 忽略单仓只占权益约 0.7 倍 → 比真实高估约 1.23 倍, 不能当战绩。
	//   同时把统计值在锁内取出, 顺带修掉解锁后读 e.shadowClosed/shadowPnlSum 的数据竞争。
	acctPct := e.shadowAcctPctLocked()
	sumPct, pfv, wrv, closedN := e.shadowPnlSum*100, e.shadowPF(), e.shadowWR()*100, e.shadowClosed
	e.mu.Unlock()
	notional := notional0 // 口径不变: 名义 = 张数×入场价×ctVal (ctVal 缺失时退化为张数×价)
	logWarn("executor", "[影子平仓] %s %s 入=%s 出=%s 盈亏=%+.2f%%≈%+.2fU 原因=%s 持仓=%d/%d | 影子累计 %d笔 账户%+.1f%% 合计%+.1f%% PF%.2f 胜率%.1f%%",
		p.Symbol, p.Side, formatPrice(p.EntryPrice), formatPrice(price), pnl*100, pnl*notional, reason, n, e.maxPos,
		closedN, acctPct, sumPct, pfv, wrv)
	if e.onCloseLog != nil {
		e.onCloseLog(fmt.Sprintf("[影子平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s",
			p.Symbol, p.Side, formatPrice(p.EntryPrice), formatPrice(price), pnl*100, reason))
	}
}

// ShadowStats 影子账本汇总(供日志/接口读)。
func (e *Executor) ShadowStats() (n int, sumPct float64, pf, wr float64) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.shadowClosed, e.shadowPnlSum * 100, e.shadowPF(), e.shadowWR()
}

// 以下四个小函数要求调用方已持锁。

// shadowAcctPctLocked 影子账户真实收益率(权益/启动资金-1)。
//
//	[2026-11-07] 这是唯一权威口径, 日志与前端 eqPct 都吃它。
//	旧口径 shadowPnlSum 是"每笔收益率直接相加", 忽略单仓只占权益约 0.7 倍,
//	实测同一批 193 笔: 逐笔合计 +61.6% vs 真实权益 +49.9%(比值 1.23, 不是 1/0.698=1.43)。
func (e *Executor) shadowAcctPctLocked() float64 {
	if e.shadowStartEq <= 0 {
		return 0
	}
	return (e.shadowEquity/e.shadowStartEq - 1) * 100
}

func (e *Executor) shadowPF() float64 {
	if e.shadowLossGross <= 0 {
		if e.shadowWinGross > 0 {
			return 99
		}
		return 0
	}
	return e.shadowWinGross / e.shadowLossGross
}

func (e *Executor) shadowWR() float64 {
	if e.shadowClosed <= 0 {
		return 0
	}
	return float64(e.shadowWins) / float64(e.shadowClosed)
}

// GetMaxPos 床位数(供影子日志显示 持仓/床)。
func (e *Executor) GetMaxPos() int { return e.maxPos }

// safeInstVal 合约规格查询的防御包装: 规格只用于名义展示/张数格式化, 拿不到不能拖垮建仓
// (零值 okx.Client 会 panic —— 单测场景; 生产走真实 client 不会触发)。
func safeInstVal(fn func() float64) (v float64) {
	defer func() {
		if r := recover(); r != nil {
			v = 0
		}
	}()
	return fn()
}

// ShadowExit 引擎侧(WS 实时价)驱动的影子出场: 由 checkPositionPrice 在价格穿过 SL/TP 的瞬间调用,
// 用**触发价**结算(而不是下一轮 ticker), 与交易所 OCO 服务端触发同语义。返回 true = 已结算。
func (e *Executor) ShadowExit(symbol, reason string, price float64) bool {
	e.mu.RLock()
	p := e.shadowPos[symbol]
	e.mu.RUnlock()
	if p == nil || !p.Shadow || p.Closing || price <= 0 {
		return false
	}
	e.shadowClose(p, reason, price)
	return true
}

// ===== 影子账户(虚拟资金曲线) =====
// 用户要求「权益不读实际, 给个虚拟启动资金 100U」。影子的仓位/保证金/风险闸全部按这条曲线算,
// 与真账户完全隔离: 真账户的 ETH 手工仓涨跌不会改变影子下一笔开多少张。
// 落盘 shadow_state.<acct>.json 续跑(切回真交易时该文件不参与任何逻辑)。
var shadowStartEquityDefault = 100.0

// SetShadowStartEquity 设置影子启动资金(<=0 视为 100)。
func SetShadowStartEquity(v float64) {
	if v > 0 {
		shadowStartEquityDefault = v
	}
}

type shadowPosJSON struct {
	Symbol   string  `json:"symbol"`
	Side     string  `json:"side"`
	Entry    float64 `json:"entry"`
	Size     float64 `json:"size"`
	CtVal    float64 `json:"ctVal"`
	SL       float64 `json:"sl"`
	TP       float64 `json:"tp"`
	Margin   float64 `json:"margin"`
	FilledAt int64   `json:"filledAt"`
	HoldMin  int     `json:"holdMin"`
	Lev      int     `json:"lev"`
	// TrailBest/TrailArmed [2026-10-28] 追踪止损状态跨重启续跑。
	//   不落盘则重启后已启动的追踪止损退回未armed, 影子出场行为与实盘漂移。
	TrailBest  float64 `json:"trailBest,omitempty"`
	TrailArmed bool    `json:"trailArmed,omitempty"`
	// TrailArmPct [2026-11-11 P1 修复] p 分层档位(强单 2.5 / 弱单 0=走全局 1.25)必须落盘。
	//   漏了它的后果(实测 ON 2026-11-11 22:21:05): 重启后强单退化成全局 1.25% 档
	//   → best=71.37 相对 entry=72.29 已有 1.29% 浮盈, 1.29>=1.25 直接武装
	//   → 同一 tick 里价格已回落到 72.65(高于 lvl 71.44) → 立刻"TRAIL平仓", 账本记 −0.50%。
	//   即: 亏损的 TRAIL 不是规则允许的, 是档位丢失造出来的假信号。
	TrailArmPct float64 `json:"trailArmPct,omitempty"`
	// HighestPnl [2026-11-11] 持仓期最高浮盈: 只用于监控显示, 不落盘会让重启后的
	//   [监控] 行恒报"最高0.00%"(实测同一天 ON/GRAM/INIT 三行全是 0.00%), 复盘时误导。
	HighestPnl float64 `json:"highestPnl,omitempty"`
	// LossExtend [2026-11-03] 超时亏损续期资格跨重启续跑。不落盘则重启后刚开的
	//   lr_short 仓会退回"到点就平"(与回测口径漂移), 且无法从行情反推策略来源。
	LossExtend bool `json:"lossExtend,omitempty"`
}

type shadowStateJSON struct {
	StartEquity float64         `json:"startEquity"`
	Equity      float64         `json:"equity"`
	Peak        float64         `json:"peak"`
	MarginUsed  float64         `json:"marginUsed"`
	Positions   []shadowPosJSON `json:"positions"` // [2026-10-26] 影子持仓跨重启续跑(否则重启即"放飞"自己的仓)
	// [2026-10-27] 账本累计必须落盘: 原来只活在内存, 每次重启"累计N笔/PF/胜率"全部归零
	//   (实测 DOOD 止损结算后重启一次, 日志从"累计1笔"退回"累计0笔"),
	//   28 天考核周期里这种归零等于把战绩洗掉。
	Closed    int     `json:"closed,omitempty"`
	PnlSum    float64 `json:"pnlSum,omitempty"`
	Wins      int     `json:"wins,omitempty"`
	WinGross  float64 `json:"winGross,omitempty"`
	LossGross float64 `json:"lossGross,omitempty"`
	StartedAt int64   `json:"startedAt"`
	SavedAt   int64   `json:"savedAt"`
}

func (e *Executor) shadowStatePath() string {
	name := "shadow_state." + e.accountTag() + ".json"
	if d := os.Getenv("SHADOW_STATE_DIR"); d != "" { // 单测隔离用
		return filepath.Join(d, name)
	}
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

// shadowAcctLocked 取(必要时初始化)影子账户。调用方必须已持 e.mu。
func (e *Executor) shadowAcctLocked() (equity, used float64) {
	if !e.shadowInited {
		e.shadowInited = true
		e.shadowStartEq = shadowStartEquityDefault
		e.shadowEquity = shadowStartEquityDefault
		e.shadowPeak = shadowStartEquityDefault
		if b, err := os.ReadFile(e.shadowStatePath()); err == nil {
			var st shadowStateJSON
			if json.Unmarshal(b, &st) == nil && st.Equity > 0 {
				e.shadowStartEq = st.StartEquity
				e.shadowEquity = st.Equity
				e.shadowMarginUsed = st.MarginUsed
				e.shadowPeak = st.Peak
				// [2026-10-27] 账本累计跨重启续跑: 原来只恢复权益, 笔数/PF/胜率每次重启归零
				//   (实测 DOOD 止损结算后重启 → 日志从"累计1笔"退回"累计0笔")
				e.shadowClosed = st.Closed
				e.shadowPnlSum = st.PnlSum
				e.shadowWins = st.Wins
				e.shadowWinGross = st.WinGross
				e.shadowLossGross = st.LossGross
				if e.shadowPeak < e.shadowEquity {
					e.shadowPeak = e.shadowEquity
				}
				// [2026-11-07] 同 shadowClose: 账户收益率为主口径
				acctPct := e.shadowAcctPctLocked()
				logWarn("executor", "[影子账户·恢复] 启动资金 $%.2f → 当前权益 $%.2f (已用保证金 $%.2f) 累计 %d 笔 账户%+.1f%% 合计%+.1f%% PF%.2f 胜率%.1f%%",
					e.shadowStartEq, e.shadowEquity, e.shadowMarginUsed,
					e.shadowClosed, acctPct, e.shadowPnlSum*100, e.shadowPF(), e.shadowWR()*100)
			} else {
				// [2026-11-20 P1-6] 解析失败/数据非法绝不静默: 旧实现悄悄按默认 $100 重开,
				// 随后任意一次 saveShadowLocked 用空账覆盖损坏文件 = 影子权益/账本永久归零无痕
				// (10-27「账本累计跨重启归零」事故类)。损坏件转存 .corrupt 供人工抢救。
				logError("executor", "[影子账户] 状态文件损坏/非法 %s —— 按新账初始化, 账本累计丢失!损坏件已转存 .corrupt", e.shadowStatePath())
				_ = os.Rename(e.shadowStatePath(), e.shadowStatePath()+".corrupt")
				e.saveShadowLocked()
			}
		} else {
			logWarn("executor", "[影子账户·新开] 虚拟启动资金 $%.2f (不读真实权益)", e.shadowEquity)
			e.saveShadowLocked()
		}
		// [2026-11-01] 影子成交明细一并恢复(前端「最近成交」要显示影子历史)
		e.loadShadowTradesLocked()
	}
	// [2026-10-26] 影子持仓跨重启恢复(重启不清床, 与实盘"重启后仓位还在"一致)
	// [2026-11-19 P0 实盘幻影仓] 本块原只判 shadowPosRestored, 不看 observeOnly →
	//   实盘启动时照样把 shadow_state 里的影子仓塞进 e.shadowPos(分表后只写影子表):
	//   ①床位被幻影占满(实测 4/4 → 永不开新仓, 扫描全部记「满仓」)
	//   ②监控/超时平仓/保护单会拿这些仓位去对交易所发真单(OKX 上根本没有)
	//   ③止损/止盈触发时按影子规则平一个不存在的仓
	//   影子仓只应在观察模式存在 → 加观察模式前置条件。
	// [2026-11-24 并行影子] 恢复条件从"仅观察模式"放宽到"观察模式 或 并行影子开启":
	//   11-19 那条 P0(实盘不得装回影子仓)是因为当时影子仓会塞进 e.positions(实盘表), 会占床/发真单;
	//   分表后影子仓只写 e.shadowPos, 恢复安全。不恢复的后果实测: 每次重启影子持仓清零,
	//   该笔盈亏永远不入账 —— 对照实验直接废掉。
	if !e.shadowPosRestored && (observeOnly.Load() || shadowParallelOn()) {
		e.shadowPosRestored = true
		if b, err := os.ReadFile(e.shadowStatePath()); err == nil {
			var st shadowStateJSON
			if json.Unmarshal(b, &st) == nil {
				n := 0
				for _, sp := range st.Positions {
					if sp.Symbol == "" || sp.Size == 0 {
						continue
					}
					if _, dup := e.shadowPos[sp.Symbol]; dup {
						continue
					}
					fa := time.Unix(sp.FilledAt, 0)
					if sp.FilledAt <= 0 {
						fa = time.Now()
					}
					lev := sp.Lev
					if lev <= 0 {
						lev = 10
					}
					hm := sp.HoldMin
					if hm <= 0 {
						hm = 360
					}
					e.shadowPos[sp.Symbol] = &Position{Symbol: sp.Symbol, Side: sp.Side,
						EntryPrice: sp.Entry, Size: sp.Size, CtVal: sp.CtVal, StopLoss: sp.SL, TakeProfit: sp.TP,
						AlgoID: "SHADOW", EntryTime: fa, FilledAt: fa, Filled: true, HoldMaxMin: hm,
						HoldFixed: true, Leverage: lev, Shadow: true, ShadowMargin: sp.Margin,
						// [2026-12-04 保证金口径TRAIL] 恢复时同样要写 Margin, 否则重启后影子的
						// effectiveLeverage 退化到 Leverage 字段, 与实盘走不同来源(影子 vs 实盘对照失真)。
						Margin:       sp.Margin,
						ShadowLastPx: time.Now(), TrailBest: sp.TrailBest, TrailArmed: sp.TrailArmed,
						TrailArmPct: sp.TrailArmPct, HighestPnl: sp.HighestPnl,
						LossExtend: sp.LossExtend}
					n++
				}
				if n > 0 {
					logWarn("executor", "[影子账户·恢复持仓] %d 个影子仓已装回本地表(跨重启续跑): %v",
						n, e.shadowPosListLocked())
				}
				// [2026-10-27 保证金校正] 不信文件里的 marginUsed 累计值(旧版本重启会重复累加,
				//   实测 2 个仓真实占用 $208 却显示 $748)。一律按当前持仓重算。
				sum := 0.0
				for _, q := range e.shadowPos {
					if q != nil && q.Shadow && q.ShadowMargin > 0 {
						sum += q.ShadowMargin
					}
				}
				if sum != e.shadowMarginUsed {
					logWarn("executor", "[影子账户·保证金校正] 文件值 $%.2f → 按持仓重算 $%.2f",
						e.shadowMarginUsed, sum)
					e.shadowMarginUsed = sum
				}
			}
		}
	}
	// [2026-10-27 保证金唯一真源] 已用保证金**每次现算**(所有影子仓 ShadowMargin 之和),
	//   不再信任累加器: 实测存在第二个执行器实例/重复恢复路径各自 += 同一笔,
	//   两分钟就能从 $207.93 涨到 $415.96, 再重启一次 $748.57。持仓数 ≤4, 现算成本可忽略。
	sumUsed := 0.0
	for _, q := range e.shadowPos {
		if q != nil && q.Shadow && q.ShadowMargin > 0 {
			sumUsed += q.ShadowMargin
		}
	}
	if sumUsed != e.shadowMarginUsed {
		if math.Abs(sumUsed-e.shadowMarginUsed) > 0.01 {
			logWarn("executor", "[影子账户·保证金对账] 累计器 $%.2f 与持仓实算 $%.2f 不一致 → 采用实算",
				e.shadowMarginUsed, sumUsed)
		}
		e.shadowMarginUsed = sumUsed
	}
	return e.shadowEquity, e.shadowMarginUsed
}

// shadowPosListLocked 影子仓符号列表(日志用)。调用方须持 e.mu。
func (e *Executor) shadowPosListLocked() []string {
	out := make([]string, 0, len(e.shadowPos))
	for s, p := range e.shadowPos {
		if p != nil && p.Shadow {
			out = append(out, s)
		}
	}
	return out
}

// ShadowAccount 影子账户权益/已用保证金(供引擎 sizing 与日志)。
func (e *Executor) ShadowAccount() (equity, used float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.shadowAcctLocked()
}

// ShadowEquityOr 影子权益(未初始化则按虚拟启动资金建账), 供引擎在观察模式替换 totalEquity。
func (e *Executor) ShadowEquityOr(_ float64) float64 {
	eq, _ := e.ShadowAccount()
	return eq
}

// ShadowStartEquity 影子账户起始本金(前端算 +x% 用)。
func (e *Executor) ShadowStartEquity() float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.shadowAcctLocked()
	return e.shadowStartEq
}

// saveShadowLocked 落盘影子账户。调用方必须已持 e.mu。
func (e *Executor) saveShadowLocked() {
	st := shadowStateJSON{StartEquity: e.shadowStartEq, Equity: e.shadowEquity, Peak: e.shadowPeak,
		MarginUsed: e.shadowMarginUsed, StartedAt: time.Now().Unix(), SavedAt: time.Now().Unix(),
		// [2026-10-27] 账本累计一并落盘(跨重启续跑)
		Closed: e.shadowClosed, PnlSum: e.shadowPnlSum, Wins: e.shadowWins,
		WinGross: e.shadowWinGross, LossGross: e.shadowLossGross}
	for _, p := range e.shadowPos { // [2026-10-26] 影子持仓一并落盘
		if p == nil || !p.Shadow {
			continue
		}
		var fa int64
		if !p.FilledAt.IsZero() {
			fa = p.FilledAt.Unix()
		}
		st.Positions = append(st.Positions, shadowPosJSON{Symbol: p.Symbol, Side: p.Side,
			Entry: p.EntryPrice, Size: p.Size, CtVal: p.CtVal, SL: p.StopLoss, TP: p.TakeProfit,
			Margin: p.ShadowMargin, FilledAt: fa, HoldMin: p.HoldMaxMin, Lev: p.Leverage,
			TrailBest: p.TrailBest, TrailArmed: p.TrailArmed, TrailArmPct: p.TrailArmPct,
			HighestPnl: p.HighestPnl, LossExtend: p.LossExtend})
	}
	b, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return
	}
	// [2026-11-20 P1-6] 原子写(.tmp+rename): 直接 os.WriteFile 断电/磁盘满留半截 JSON,
	// 下次解析失败按新账重置 = 影子权益/账本整表蒸发。写失败留原文件并告警(旧实现吞错)。
	path := e.shadowStatePath()
	tmp := path + ".tmp"
	if werr := os.WriteFile(tmp, b, 0o644); werr != nil {
		logError("executor", "[影子] 状态落盘失败(保留原文件) %s: %v", path, werr)
		return
	}
	if rerr := os.Rename(tmp, path); rerr != nil {
		logError("executor", "[影子] 状态原子替换失败 %s: %v", path, rerr)
	}
}

// SaveShadowPosState 触发一次影子状态全量落盘(快照 e.shadowPos 影子仓的 Trail*/HighestPnl 等)。
// [2026-11-20 P1-5] 影子仓状态此前只在开/平仓时整体保存, TRAIL armed/best/最高浮盈的
// 中途更新只活在内存 → 无新成交窗口内重启即归零(实测 11-19 一天重启 10 次),
// 影子 TRAIL 静默退回未武装, 影子账与实盘出场口径漂移。调用方(trailStep/影子监控)自带节流。
func (e *Executor) SaveShadowPosState() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.shadowInited {
		return
	}
	e.saveShadowLocked()
}

// ShadowPeak 影子账户历史峰值权益(回撤刹车在观察模式下必须用它, 不能用真账户峰值)。
func (e *Executor) ShadowPeak() float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.shadowAcctLocked()
	return e.shadowPeak
}

// ShadowPeakOr 观察模式返回影子峰值, 否则返回传入的真实峰值。
func (e *Executor) ShadowPeakOr(realPeak float64) float64 {
	if !observeOnly.Load() {
		return realPeak
	}
	if p := e.ShadowPeak(); p > 0 {
		return p
	}
	return realPeak
}

// ShadowPosBrief 单个影子仓的简报(日志用)。
type ShadowPosBrief struct {
	Sym    string
	Side   string
	PnlPct float64
	PnlUSD float64 // [2026-10-27] 用户要求: 持仓胶囊除了 % 也要显示具体赚亏多少钱
	Margin float64
	Lever  int // [2026-10-27] 用户要求: 面板每个币也显示杠杆
}

// ShadowReport 影子账户快照(权益/浮动/保证金/持仓/累计)。
type ShadowReport struct {
	StartEquity float64 // [2026-11-07] 影子启动资金
	AcctPct     float64 // [2026-11-07] 账户真实收益率 = Equity/StartEquity-1, 与前端 eqPct 同口径
	Equity      float64
	Unrealized  float64
	Used        float64
	N           int
	MaxPos      int
	Closed      int
	SumPct      float64
	PF          float64
	WR          float64
	Positions   []ShadowPosBrief
}

// Brief 一行持仓摘要: "XXX+1.2% YYY-0.8%"
func (r ShadowReport) Brief() string {
	if len(r.Positions) == 0 {
		return "-"
	}
	s := ""
	for i, p := range r.Positions {
		if i > 0 {
			s += " "
		}
		// [2026-10-27] 用户要求面板每币显示杠杆与保证金: SYM+1.4%/+7.0U 4x$188
		s += fmt.Sprintf("%s%+.1f%%/%+.1fU %dx$%.0f", p.Sym, p.PnlPct, p.PnlUSD, p.Lever, p.Margin)
	}
	return s
}

// ShadowSnapshot 影子账户快照。px = 引擎 WS 最新价(symbol→price), 缺失的仓浮动按 0 计(不猜)。
func (e *Executor) ShadowSnapshot(px map[string]float64) ShadowReport {
	e.mu.Lock()
	defer e.mu.Unlock()
	eq, used := e.shadowAcctLocked()
	r := ShadowReport{StartEquity: e.shadowStartEq, AcctPct: e.shadowAcctPctLocked(), Equity: eq, Used: used, MaxPos: e.maxPos,
		Closed: e.shadowClosed, SumPct: e.shadowPnlSum * 100, PF: e.shadowPF(), WR: e.shadowWR()}
	for s, p := range e.shadowPos {
		if p == nil || !p.Shadow {
			continue
		}
		r.N++
		pnl := 0.0
		pnlUSD := 0.0
		if pr, ok := px[s]; ok && pr > 0 && p.EntryPrice > 0 {
			if p.Side == "buy" {
				pnl = (pr/p.EntryPrice - 1) * 100
			} else {
				pnl = (1 - pr/p.EntryPrice) * 100
			}
			notional := p.Size * p.EntryPrice * p.CtVal
			pnlUSD = pnl / 100 * notional
			r.Unrealized += pnlUSD
		}
		r.Positions = append(r.Positions, ShadowPosBrief{Sym: s, Side: p.Side, PnlPct: pnl,
			PnlUSD: pnlUSD, Margin: p.ShadowMargin, Lever: p.Leverage})
	}
	return r
}

// ShadowTryExit [2026-10-26 跳空口径] 用一条实时价判定影子仓是否触及 SL/TP 并结算。
//
//	止损: 正常按"触发价+0.3pp穿仓"; 若价格已跳空越过该价, 按**实际价**结算(不奖赏理想触发价, 防低估亏损)。
//	止盈: 恒按触发价结算(跳空多给的利润不算)。
//	数据缺口: 上一次拿到价格距现在 >5min → 原因里带 (数据缺口Xs), 账本可单独统计。
//
// 返回 true = 本次已结算。
func (e *Executor) ShadowTryExit(p *Position, price float64) bool {
	if p == nil || price <= 0 {
		return false
	}
	e.mu.Lock()
	cur, ok := e.shadowPos[p.Symbol]
	if !ok || !p.Shadow || p.Closing {
		e.mu.Unlock()
		return false
	}
	// [2026-10-27 P0 修复] 原判据 cur != p 要求传入同一个指针, 但两个调用点
	//   (engine_core.go wsOnPrice / engine_price.go) 都传 *pos 的**副本** posCopy,
	//   副本指针永远不等于表里的指针 → 影子仓的 SL/TP 一次都没触发过
	//   (实测 DOOD 冲破止损 5 个百分点仍在持仓, 浮亏 -17%)。
	// 改为身份等价校验: 同 symbol + 同入场价 + 同开仓时刻 = 同一笔;
	//   若不一致说明这是已被平掉/重开后的陈旧副本, 拒绝结算。
	if cur != p && (cur.EntryPrice != p.EntryPrice || !cur.FilledAt.Equal(p.FilledAt)) {
		e.mu.Unlock()
		return false
	}
	p = cur // 后续一律操作表里的真身(副本上的 ShadowLastPx 更新会丢)
	staleSec := 0.0
	if !p.ShadowLastPx.IsZero() {
		staleSec = time.Since(p.ShadowLastPx).Seconds()
	}
	p.ShadowLastPx = time.Now()
	e.mu.Unlock()

	tag := ""
	if staleSec > 300 {
		tag = fmt.Sprintf("(数据缺口%.0fs)", staleSec)
	}
	if p.Side == "sell" {
		if p.StopLoss > 0 && price >= p.StopLoss {
			mv := p.StopLoss/p.EntryPrice - 1
			slipPx := p.EntryPrice * (1 + mv + shadowSlipPct)
			exit := slipPx
			why := "影子OCO止损"
			if price > slipPx {
				exit = price
				why = "影子OCO止损(跳空)"
			}
			e.shadowClose(p, why+tag, exit)
			return true
		}
		if p.TakeProfit > 0 && price <= p.TakeProfit {
			e.shadowClose(p, "影子OCO止盈"+tag, p.TakeProfit)
			return true
		}
		return false
	}
	if p.StopLoss > 0 && price <= p.StopLoss {
		mv := 1 - p.StopLoss/p.EntryPrice
		slipPx := p.EntryPrice * (1 - mv - shadowSlipPct)
		exit := slipPx
		why := "影子OCO止损"
		if price < slipPx {
			exit = price
			why = "影子OCO止损(跳空)"
		}
		e.shadowClose(p, why+tag, exit)
		return true
	}
	if p.TakeProfit > 0 && price >= p.TakeProfit {
		e.shadowClose(p, "影子OCO止盈"+tag, p.TakeProfit)
		return true
	}
	return false
}

// RestoreShadowPositions [2026-10-26] 启动时把落盘的影子持仓装回本地表(床不"放飞")。
// 由 main 在 SetObserveOnly 之后显式调用(避免在 GetPositions 热路径里做锁升级)。
func (e *Executor) RestoreShadowPositions() {
	if !observeOnly.Load() {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.shadowAcctLocked()
}
