// Package extreme_dip_long — BTC 极端崩盘接刀做多 (2026-10-29)
//
// 信号: BTC 24h 跌幅 <= thr (默认 -8.0, 单位百分点) 时, 对【流动性前 N 大】的币做多。
//
// 回测依据 (short-retrain-lab/long_extreme2.py + long_extreme3.py, OKX 3年 479币):
//
//	前20大 + BTC24h<=-8% + 持156根(13h) + 不设止损:
//	  全期 1341笔 每笔 +3.275% 胜率70% | 验证段(2026-01-15后) 349笔 +3.229% 胜率66%
//	  阈值邻域单调 -6%/+0.22% → -7%/+1.20% → -8%/+3.23% → -9%/+4.57% → -10%/+4.48%
//	  持有邻域单调 96根/+0.75% → 120/+1.77% → 156/+3.23% → 192/+4.68%
//	  剔除最好5笔后验证段仍 +2.96% (非肥尾彩票)
//	对照: 同一个形态套在全池 419 币 = 每笔 -0.59% (小币接刀是毒) → 池子是这个策略的核心
//
// 几何 (long_extreme3.py MAE 审计):
//
//	持有期最大浮亏 MAE: 中位 -4.2% / P10 -13.9% / P1 -22.0% / 最坏 -26.8%
//	SL 25% 触发率仅 0.1%, 与"不设止损"经济等价(+3.259% vs +3.275%) → 用 SL 25% 而非裸奔
//	杠杆由引擎 openLeverageCap 自动算: 100/(25/0.85+300*mmr) ≈ 3.2x, 强平距 32.8% > MAE 最坏 26.8%
//
// 三条实盘铁律:
//
//	① 未知 fail-closed: Btc24hOK=false (预热/拉取失败) 一律不出单 —— 这是低频高置信形态,
//	   宁可错过一次崩盘也不在数据盲区里接刀。
//	② 事件去重: 同一币在 cooldown (默认 4h) 内只开一次。BTC 跌超 8% 通常持续 1-2 天,
//	   不做去重会让同一个币在几小时里反复开仓、把 1-2 个床位占满整轮事件。
//	③ 池子白名单 fail-closed: 空池 = 永不出单 (配置漏 pool 时不许退化成全池接刀)。
package extreme_dip_long

import (
	"fmt"
	"log"
	"math"
	"strings"
	"sync"

	"quant-engine/internal/contract"
)

// newSignal 信号构建入口(可注入, 测试用): 与 contract.NewSignal 同签名。
var newSignal = contract.NewSignal

// Strategy BTC 极端崩盘接刀做多 (side 锁死 buy — 命名约定 *_long)
type Strategy struct {
	thrPct   float64 // BTC 24h 跌幅阈值 (百分点, 负数; -8.0 = 跌超 8%)
	cooldown int64   // 同币事件去重窗口 (毫秒)
	exec     contract.ExecParams
	pool     map[string]bool // 前 N 大裸名白名单 (BTC / BTC-USDT-SWAP 均可)

	mu   sync.Mutex
	last map[string]int64 // symbol -> 上次出信号的 NowMs
}

// New thrPct=BTC24h跌幅阈值(百分点, 负值); pool=裸名或全名白名单(空=策略永不生效);
// cooldownMs<=0 时回落 4h。
func New(thrPct float64, pool []string, cooldownMs int64, exec contract.ExecParams) *Strategy {
	if thrPct >= 0 {
		thrPct = -8.0
	}
	if cooldownMs <= 0 {
		cooldownMs = 4 * 60 * 60 * 1000
	}
	s := &Strategy{
		thrPct:   thrPct,
		cooldown: cooldownMs,
		exec:     exec,
		pool:     map[string]bool{},
		last:     map[string]int64{},
	}
	for _, p := range pool {
		if b := bareName(p); b != "" {
			s.pool[b] = true
		}
	}
	return s
}

// bareName "BTC-USDT-SWAP" -> "BTC"; 大小写不敏感; 空串/纯空白返回 ""。
func bareName(sym string) string {
	s := strings.TrimSpace(sym)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "-"); i > 0 {
		s = s[:i]
	}
	return strings.ToUpper(s)
}

func (s *Strategy) Name() string              { return "extreme_dip_long" }
func (s *Strategy) Side() contract.Side       { return contract.SideBuy }
func (s *Strategy) Enabled() bool             { return s != nil && len(s.pool) > 0 }
func (s *Strategy) Exec() contract.ExecParams { return s.exec }
func (s *Strategy) Threshold() float64        { return s.thrPct }

// PoolSize 白名单币数 (启动日志用)
func (s *Strategy) PoolSize() int {
	if s == nil {
		return 0
	}
	return len(s.pool)
}

// Evaluate 每次扫描被调。返回 nil = 不出单(常态; 本策略一年只有 5-6 次事件)。
func (s *Strategy) Evaluate(ctx contract.MarketCtx) *contract.Signal {
	if s == nil || ctx.Symbol == "" || len(s.pool) == 0 {
		return nil
	}
	// ① 池限定 (fail-closed: 不在白名单 = 永不出单)
	if !s.pool[bareName(ctx.Symbol)] {
		return nil
	}
	// ② BTC 24h 跌幅: 未知 fail-closed; 边界含等号 (与回测 chg <= thr 严格一致)
	if !ctx.Btc24hOK {
		return nil
	}
	if !(ctx.Btc24hPct <= s.thrPct) {
		return nil
	}
	// ③ 同币事件去重
	if !s.tryMark(ctx.Symbol, ctx.NowMs) {
		return nil
	}
	// ④ 出信号: score = 跌幅深度 (到 -2×thr 深度线性拉满), 仅用于排序展示, 不是阈值
	score := math.Min((-ctx.Btc24hPct)/(-s.thrPct*2), 1.0)
	if score < 0 {
		score = 0
	}
	reason := fmt.Sprintf("BTC24h=%.2f%% <= %.1f%% 极端崩盘接刀 (前%d大池)",
		ctx.Btc24hPct, s.thrPct, len(s.pool))
	logInfo("extreme_dip_long", "[极端多] %s %s score=%.3f", ctx.Symbol, reason, score)
	sig, err := newSignal(s.Name(), contract.SideBuy, ctx.Symbol, contract.SideBuy,
		score, s.exec, reason, ctx.NowMs, ctx.Price)
	if err != nil {
		// 信号没出成 = 本次不计数, 撤销占位让下一轮可重试 (与 funding_short P2-8 同惯例)
		s.mu.Lock()
		delete(s.last, bareName(ctx.Symbol))
		s.mu.Unlock()
		logWarn("extreme_dip_long", "[极端多] %s 信号构建失败(占位已回滚): %v", ctx.Symbol, err)
		return nil
	}
	return sig
}

// tryMark 事件去重: 未被占用则写入时间戳并返回 true。
func (s *Strategy) tryMark(sym string, nowMs int64) bool {
	k := bareName(sym)
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.last[k]; ok && nowMs-last < s.cooldown {
		return false
	}
	s.last[k] = nowMs
	return true
}

func logInfo(tag, format string, args ...interface{}) {
	log.Printf("[INFO ] [%s] %s", tag, fmt.Sprintf(format, args...))
}
func logWarn(tag, format string, args ...interface{}) {
	log.Printf("[WARN ] [%s] %s", tag, fmt.Sprintf(format, args...))
}
