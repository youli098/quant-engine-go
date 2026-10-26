package trade

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"
)

// ===== [2026-10-26 纯影子·占床] =====
//
// 用户要求「影子必须和实盘一模一样」。原 observe_only 只打 🟢🟢 日志不开仓, 结果是:
//   ① 不占床位 -> 影子记的信号比真开多 20~30%;
//   ② 没有持仓 -> 没有出场、没有连亏、没有冷却 -> 后面所有行为都不可能等价。
//
// 本文件的语义: 影子仓位是**真仓位的本地镜像**
//   - 建仓即写入 e.positions(与真开仓同一张表) -> 占床/slot 复检/一币一仓/配额全部自动生效
//   - SL/TP 由 CheckShadowPositions 按交易所 OCO 语义判定(2s 一轮, 触发价成交, 止损再吃穿仓 0.3pp)
//   - 超时走既有 ClosePositionLimit 分支 -> 落到 shadowClose(市价=当前ticker)
//   - 平仓复用生产 setCooldownByPnl: 15min/多单4h 冷却 + 逐币连亏 2 笔->24h, 与实盘同一套状态机
//   - 交易所侧零写操作(okx.SetShadowNoWrite 在客户端层 fail-closed 再兜一层)
const shadowSlipPct = 0.003 // 止损穿仓 0.3pp(与回测/实盘同口径)

// OpenShadowPosition 影子开仓(不入交易所, 只写本地表占床)。
// 入参全部来自引擎扫描时点: 与真开仓同一批值(price=当时参考价, slPct/tpPct=已过地板/帽钳的终值)。
func (e *Executor) OpenShadowPosition(symbol, side string, size, price, slPct, tpPct float64, lever, holdMin int) error {
	if symbol == "" || size <= 0 || price <= 0 || slPct <= 0 {
		return fmt.Errorf("影子开仓参数非法: %s size=%g px=%g sl=%g", symbol, size, price, slPct)
	}
	if side != "buy" && side != "sell" {
		return fmt.Errorf("影子开仓方向非法: %s", side)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, dup := e.positions[symbol]; dup {
		return fmt.Errorf("影子: %s 已有持仓", symbol)
	}
	if len(e.positions) >= e.maxPos {
		return fmt.Errorf("影子: 满仓 %d/%d", len(e.positions), e.maxPos)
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
		Symbol:     symbol,
		Side:       side,
		EntryPrice: price,
		Size:       size,
		StopLoss:   sl,
		TakeProfit: tp,
		AlgoID:     "SHADOW", // 看门狗据此跳过(影子无需交易所保护单)
		EntryTime:  now,
		FilledAt:   now,
		Filled:     true,
		HoldMaxMin: holdMin,
		HoldFixed:  true,
		CtVal:      ctv,
		Leverage:   lever,
		LotSz:        lot,
		Shadow:       true,
		ShadowMargin: marginNeed,
	}
	e.shadowMarginUsed += marginNeed
	e.positions[symbol] = p
	e.noPosRounds[symbol] = 0
	e.saveShadowLocked()
	notional := size * price * p.CtVal
	logWarn("executor", "[影子开仓·占床] %s %s 入=%s 张数=%g %dx SL=%.2f%%(%.6g) TP=%.2f%%(%.6g) 名义≈$%.0f 持仓=%d/%d",
		symbol, side, formatPrice(price), size, lever, slPct, sl, tpPct, tp, notional, len(e.positions), e.maxPos)
	return nil
}

// CheckShadowPositions 影子 OCO: 逐影子仓比对最新价与 SL/TP, 命中即按触发价平(止损再吃 0.3pp 穿仓)。
// 由 CheckNakedPositions 每轮(主循环 ~2s)调用; 只读 ticker, 不写交易所。
func (e *Executor) CheckShadowPositions() {
	if !observeOnly.Load() {
		return
	}
	e.mu.RLock()
	syms := make([]string, 0, len(e.positions))
	for s, p := range e.positions {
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
		p := e.positions[s]
		e.mu.RUnlock()
		if p == nil || !p.Shadow || p.Closing {
			continue
		}
		if p.Side == "sell" {
			if p.StopLoss > 0 && price >= p.StopLoss {
				mv := p.StopLoss/p.EntryPrice - 1
				e.shadowClose(p, "影子OCO止损", p.EntryPrice*(1+mv+shadowSlipPct))
				continue
			}
			if p.TakeProfit > 0 && price <= p.TakeProfit {
				e.shadowClose(p, "影子OCO止盈", p.TakeProfit)
				continue
			}
		} else {
			if p.StopLoss > 0 && price <= p.StopLoss {
				mv := 1 - p.StopLoss/p.EntryPrice
				e.shadowClose(p, "影子OCO止损", p.EntryPrice*(1-mv-shadowSlipPct))
				continue
			}
			if p.TakeProfit > 0 && price >= p.TakeProfit {
				e.shadowClose(p, "影子OCO止盈", p.TakeProfit)
				continue
			}
		}
		if p.HoldMaxMin > 0 && time.Since(p.FilledAt) >= time.Duration(p.HoldMaxMin)*time.Minute {
			e.shadowClose(p, fmt.Sprintf("影子超时平仓:%dmin", p.HoldMaxMin), price)
			continue
		}
	}
}

// shadowClose 按给定成交价结算影子仓: 复用生产冷却/连亏状态机, 不写交易所、不写真账。
func (e *Executor) shadowClose(p *Position, reason string, price float64) {
	if p == nil || price <= 0 {
		return
	}
	e.mu.Lock()
	cur, ok := e.positions[p.Symbol]
	if !ok || cur != p || p.Closing {
		e.mu.Unlock()
		return
	}
	p.Closing = true
	e.mu.Unlock()

	var pnl float64
	if p.Side == "buy" {
		pnl = (price/p.EntryPrice - 1) - e.fee*2
	} else {
		pnl = (1 - price/p.EntryPrice) - e.fee*2
	}
	// 与实盘同一条状态机: 平仓冷却 + 逐币连亏 2 笔 -> 24h 冷却 + 风险状态落盘
	e.setCooldownByPnl(p.Symbol, pnl, p.Side)

	e.mu.Lock()
	delete(e.positions, p.Symbol)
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
	e.saveShadowLocked()
	n := len(e.positions)
	e.shadowClosed++
	e.shadowPnlSum += pnl
	if pnl > 0 {
		e.shadowWinGross += pnl
		e.shadowWins++
	} else {
		e.shadowLossGross += -pnl
	}
	e.mu.Unlock()

	notional := p.Size * p.EntryPrice * p.CtVal
	logWarn("executor", "[影子平仓] %s %s 入=%s 出=%s 盈亏=%+.2f%%≈%+.2fU 原因=%s 持仓=%d/%d | 影子累计 %d笔 合计%+.1f%% PF%.2f 胜率%.1f%%",
		p.Symbol, p.Side, formatPrice(p.EntryPrice), formatPrice(price), pnl*100, pnl*notional, reason, n, e.maxPos,
		e.shadowClosed, e.shadowPnlSum*100, e.shadowPF(), e.shadowWR()*100)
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

// 以下三个小函数要求调用方已持锁。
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
	p := e.positions[symbol]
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

type shadowStateJSON struct {
	StartEquity float64 `json:"startEquity"`
	Equity      float64 `json:"equity"`
	Peak        float64 `json:"peak"`
	MarginUsed  float64 `json:"marginUsed"`
	StartedAt   int64   `json:"startedAt"`
	SavedAt     int64   `json:"savedAt"`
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
				if e.shadowPeak < e.shadowEquity {
					e.shadowPeak = e.shadowEquity
				}
				logWarn("executor", "[影子账户·恢复] 启动资金 $%.2f → 当前权益 $%.2f (已用保证金 $%.2f)",
					e.shadowStartEq, e.shadowEquity, e.shadowMarginUsed)
			}
		} else {
			logWarn("executor", "[影子账户·新开] 虚拟启动资金 $%.2f (不读真实权益)", e.shadowEquity)
			e.saveShadowLocked()
		}
	}
	return e.shadowEquity, e.shadowMarginUsed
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

// saveShadowLocked 落盘影子账户。调用方必须已持 e.mu。
func (e *Executor) saveShadowLocked() {
	st := shadowStateJSON{StartEquity: e.shadowStartEq, Equity: e.shadowEquity, Peak: e.shadowPeak,
		MarginUsed: e.shadowMarginUsed, StartedAt: time.Now().Unix(), SavedAt: time.Now().Unix()}
	b, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return
	}
	_ = os.WriteFile(e.shadowStatePath(), b, 0o644)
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
