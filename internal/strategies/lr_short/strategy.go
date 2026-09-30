// Package lr_short — LR 空头策略 (只 sell)
package lr_short

import (
	"fmt"

	"quant-engine/internal/contract"
	"quant-engine/signal"
)

type Strategy struct {
	pack  *LRPack
	exec  contract.ExecParams
	thr   float64 // p_long < thr → sell (跌/横盘 regime)
	thrUp float64 // 质量包: 涨regime(池24h中位>0)收紧门槛; 0=关闭双门槛
}

// effThr 质量包双门槛 (2026-09-30 落地; 依据 exp179 预注册 + short-opt-lab 187天全闸门回测:
//   质量包 0.70/0.75×TP16/360 = PF1.88, 10bp +0.162%/笔, 21bp 口径唯一为正 +0.049%):
//   池 24h 中位收益 > 0 (涨regime) → 用 thrUp 收紧, 否则用 thr。
//   thrUp <= 0 = 关闭双门槛 (恒用 thr, 向后兼容)。
func effThr(thr, thrUp, poolRet24h float64) float64 {
	if thrUp > 0 && poolRet24h > 0 {
		return thrUp
	}
	return thr
}

func New(packPath string, thr, thrUp float64, exec contract.ExecParams) (*Strategy, error) {
	p, err := LoadLRPack(packPath)
	if err != nil {
		return nil, err
	}
	if thr <= 0 {
		thr = p.Thresholds.ShortPLong
	}
	// 逐字段缺省回填模型包默认 (config 可只覆盖部分字段)
	def := contract.ExecParams{
		SLAtr: p.Execution.SLAtr, SLCapPct: p.Execution.SLCapPct, TPAtr: p.Execution.TPAtr,
		MaxHoldMin: p.Execution.MaxHoldMin, StakePct: p.Execution.Stake,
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
	return &Strategy{pack: p, exec: exec, thr: thr, thrUp: thrUp}, nil
}

func (s *Strategy) Name() string              { return "lr_short" }
func (s *Strategy) Side() contract.Side       { return contract.SideSell }
func (s *Strategy) Enabled() bool             { return s != nil && s.pack != nil }
func (s *Strategy) Exec() contract.ExecParams { return s.exec }
func (s *Strategy) CoinList() []string        { return s.pack.CoinList() }
func (s *Strategy) Threshold() float64        { return s.thr }
func (s *Strategy) SeqOf(sym string) int {
	if s == nil || s.pack == nil {
		return 0
	}
	return s.pack.SeqOf(sym)
}

func (s *Strategy) Evaluate(ctx contract.MarketCtx) *contract.Signal {
	if s == nil || s.pack == nil {
		return nil
	}
	if len(ctx.C5m) < 120 {
		return nil
	}
	feats, ok := ExtractLRFeatures(ctx.C5m, ctx.C4H, ctx.NowMs, ctx.PoolMom)
	if !ok {
		return nil
	}
	p, err := s.pack.PredictLongLR(ctx.Symbol, feats)
	if err != nil {
		return nil
	}
	// [P1-6] 每次真实推理都记扫描摘要，禁止只记过线信号 → 否则无信号窗口显示「0 次推理」
	signal.RecordScanProb(p, 1.0-p)
	thr := effThr(s.thr, s.thrUp, ctx.PoolRet24h) // 质量包: 涨regime收紧到 thrUp
	if p >= thr {
		return nil
	}
	conf := 1.0 - p
	sig, err := contract.NewSignal(s.Name(), contract.SideSell, ctx.Symbol, contract.SideSell,
		conf, s.exec, fmt.Sprintf("LR p=%.4f conf=%.4f", p, conf), ctx.NowMs, ctx.Price)
	if err != nil {
		return nil
	}
	return sig
}
