// Package lr_short — LR 空头策略 (只 sell)
package lr_short

import (
	"fmt"
	"sync"

	"quant-engine/internal/contract"
	"quant-engine/signal"
)

type Strategy struct {
	pack      *LRPack
	exec      contract.ExecParams
	thr       float64 // p_long < thr → sell (基准: 平稳/弱跌)
	thrStrong float64 // [G1] 急跌段(池24h<-1%)放宽门槛; 0=关闭
	thrUp     float64 // [U2] BTC30d涨段空单门槛(超高分); 0=涨段全禁(T4)

	lastPMu sync.Mutex
	lastP   map[string]lastPRec
}

// lastPRec 同一评估bar的 LR p 缓存 (共识闸用; nowMs 不匹配=过期, 不许用)。
type lastPRec struct {
	p     float64
	nowMs int64
}

// pickThr [S3 2026-10-01] 空单门槛三态 (裁判=BTC30d 与 本币30d 双涨才收紧):
//   upBoth=true: thrUp<=0 → 全禁(T4); thrUp>0 → 收紧到 thrUp (现役0.15=conf0.85, 不得放宽于基准)。
//   upBoth=false/未知: 基准 effThr (急跌 thrStrong=0.35, 其余 0.30)。
//   E28: 该"每币有发言权"设计是用户理论主张, OOS总利润+103% vs S1 +74%; E29: 日线采样保留~90%效果。
//   非涨段/趋势未知: effThr (急跌 thrStrong=0.35, 其余 thr=0.30; 未知 fail-open)。
//   [边界注] 回测口径 conf>=0.85 (p<=0.15) 含边界; 此处 p>=thr 拒绝, p=0.15 恰好拒绝 —— 浮点恰等于0.15为零测度, 可忽略。
func pickThr(thr, thrStrong, thrUp, poolRet24h float64, btcUp bool) (float64, bool) {
	if btcUp {
		if thrUp <= 0 {
			return 0, false
		}
		t := thrUp
		if t > thr {
			t = thr // 永不放宽于基准
		}
		return t, true
	}
	return effThr(thr, thrStrong, poolRet24h), true
}

// effThr G1 双门槛 (2026-10-01 落地; 依据 dl-profit-lab E21 因果回测:
//   G1+21-23禁多 = 0.80笔/天, +0.132%/笔, PF1.39, 6/9段, 最差-0.18%, B条款过线):
//   急跌段 (池24h < -1%) 动量延续 → 放宽到 thrStrong (conf>=0.65);
//   其余 (平稳/弱跌) → thr (conf>=0.70)。
//   thrStrong <= 0 = 关闭 (恒用 thr)。
//   [注] 旧"涨regime收紧 thrUp"被 G1 的 BTC30d涨段硬禁空取代 (E21: 硬禁>收紧)。
func effThr(thr, thrStrong, poolRet24h float64) float64 {
	if thrStrong > 0 && poolRet24h < -0.01 {
		return thrStrong
	}
	return thr
}

func New(packPath string, thr, thrStrong, thrUp float64, exec contract.ExecParams) (*Strategy, error) {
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
	return &Strategy{pack: p, exec: exec, thr: thr, thrStrong: thrStrong, thrUp: thrUp, lastP: map[string]lastPRec{}}, nil
}

// LastP 取【同一评估bar】的 LR p_up (共识闸用)。nowMs 不匹配=过期 → ok=false。
func (s *Strategy) LastP(sym string, nowMs int64) (float64, bool) {
	if s == nil {
		return 0, false
	}
	s.lastPMu.Lock()
	defer s.lastPMu.Unlock()
	rec, ok := s.lastP[sym]
	if !ok || rec.nowMs != nowMs {
		return 0, false
	}
	return rec.p, true
}

func (s *Strategy) storeP(sym string, nowMs int64, p float64) {
	if s == nil {
		return
	}
	s.lastPMu.Lock()
	s.lastP[sym] = lastPRec{p: p, nowMs: nowMs}
	s.lastPMu.Unlock()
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
	s.storeP(ctx.Symbol, ctx.NowMs, p) // [G1] 共识闸用: 同bar缓存
	// [P1-6] 每次真实推理都记扫描摘要，禁止只记过线信号 → 否则无信号窗口显示「0 次推理」
	signal.RecordScanProb(p, 1.0-p)
	// [S3 空单裁判 2026-10-01] 双涨(BTC30d涨 且 本币30d涨)才收紧 thrUp, 其余放行。
	//   任一趋势未知 = fail-open 按非涨 (不收紧)。
	//   E28/29 OOS: 日线口径 2.74笔/天 +0.069%/笔, 总利润+103% (S1对照+74%); 必须限价maker纪律。
	upBoth := ctx.Btc30dOK && ctx.Btc30dChg > 0 && ctx.Coin30dOK && ctx.Coin30dChg > 0
	thr, allow := pickThr(s.thr, s.thrStrong, s.thrUp, ctx.PoolRet24h, upBoth)
	if !allow || p >= thr {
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
