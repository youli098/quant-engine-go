// Package lgb_long — LGB 多头策略 (只 buy)
package lgb_long

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"quant-engine/internal/contract"
	"quant-engine/signal"
)

// minBars5m 特征所需最短 5m K线根数(与 feat.go 的 n < 1200 同源)。
const minBars5m = 1200

// [2026-09-25 P0] 历史深度不足导致的跳过 —— 此前完全静默。
// 引擎侧只能看到「0 次ML推理」, 与「主循环卡死」「模型不认可」在日志上无法区分,
// 2026-09-25 全天「做多不开仓」因此被反复误判为阈值/截面口径问题。
// 实测该日 cache_5m.gob: 419 币中位 335 根、最大 336 根, 无一达到 1200。
var (
	skipShortN atomic.Int64
	skipShortT atomic.Int64 // 上次打印的 Unix 秒
)

func noteShortHistory(n int) {
	c := skipShortN.Add(1)
	last := skipShortT.Load()
	now := time.Now().Unix()
	if now-last < 600 {
		return
	}
	if !skipShortT.CompareAndSwap(last, now) {
		return
	}
	log.Printf("[LGB多头][深度不足] 需要 ≥%d 根5mK线, 实到 %d 根; 累计跳过 %d 次 —— 做多侧不会有推理/信号(检查5m缓存深度)",
		minBars5m, n, c)
}

type Strategy struct {
	pack *LGBLongPack
	exec contract.ExecParams
	thr  float64
}

// New 加载模型包; thr/exec 覆盖以 config 为准 (S2.5)
func New(packPath string, thr float64, exec contract.ExecParams) (*Strategy, error) {
	p, err := LoadLGBLongPack(packPath)
	if err != nil {
		return nil, err
	}
	if thr <= 0 {
		thr = p.LongP()
	}
	// 逐字段缺省回填模型包默认 (config 可只覆盖部分字段)
	def := contract.ExecParams{
		SLAtr: p.Exec().SLAtr, SLCapPct: p.Exec().SLCapPct, TPAtr: p.Exec().TPAtr,
		MaxHoldMin: p.Exec().MaxHoldMin, StakePct: p.Exec().Stake,
	}
	if exec.SLAtr <= 0 {
		exec.SLAtr = def.SLAtr
	}
	if exec.SLCapPct <= 0 {
		exec.SLCapPct = def.SLCapPct
	}
	if exec.TPAtr <= 0 {
		exec.TPAtr = def.TPAtr
	}
	if exec.MaxHoldMin <= 0 {
		exec.MaxHoldMin = def.MaxHoldMin
	}
	if exec.StakePct <= 0 {
		exec.StakePct = def.StakePct
	}
	// MaxPosHint 0=用全局槽, 不回填
	return &Strategy{pack: p, exec: exec, thr: thr}, nil
}

func (s *Strategy) Name() string                  { return "lgb_long" }
func (s *Strategy) Side() contract.Side           { return contract.SideBuy }
func (s *Strategy) Enabled() bool                 { return s != nil && s.pack != nil }
func (s *Strategy) Exec() contract.ExecParams     { return s.exec }
func (s *Strategy) Threshold() float64            { return s.thr }

func (s *Strategy) Evaluate(ctx contract.MarketCtx) *contract.Signal {
	if s == nil || s.pack == nil {
		return nil
	}
	if len(ctx.C5m) < minBars5m {
		noteShortHistory(len(ctx.C5m))
		return nil
	}
	feats, ok := ExtractLGBLongFeatures(ctx.C5m, ctx.C1H, ctx.C4H, ctx.NowMs, ctx.PoolMom)
	if !ok {
		return nil
	}
	p, ok2 := s.pack.PredictLong(feats[:])
	if !ok2 {
		return nil
	}
	// [P1-6] 每次真实推理都记扫描摘要
	signal.RecordScanProb(p, 0)
	if p < s.thr {
		return nil
	}
	sig, err := contract.NewSignal(s.Name(), contract.SideBuy, ctx.Symbol, contract.SideBuy,
		p, s.exec, fmt.Sprintf("LGB p=%.4f", p), ctx.NowMs, ctx.Price)
	if err != nil {
		return nil
	}
	return sig
}
