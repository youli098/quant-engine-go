package trade

import (
	"fmt"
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
		LotSz:      lot,
		Shadow:     true,
	}
	e.positions[symbol] = p
	e.noPosRounds[symbol] = 0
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
