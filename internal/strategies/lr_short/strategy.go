// Package lr_short — LR 空头策略 (只 sell)
package lr_short

import (
	"quant-engine/internal/strategies/lr_short/v4feat"
	"fmt"
	"log"
	"sync"

	"quant-engine/internal/contract"
	"quant-engine/signal"
)

// logWarn 包内日志 (与 trade/engine 同格式)。本包不依赖 engine 包 (engine 反向依赖本包, 防 import 环)。
func logWarn(module, format string, args ...interface{}) {
	log.Printf("[WARN ] [%s] %s", module, fmt.Sprintf(format, args...))
}

type Strategy struct {
	pack      *LRPack
	exec      contract.ExecParams
	thr       float64 // p_long <= thr → sell (含边界; 基准: 平稳/弱跌)
	thrStrong float64 // [G1] 急跌段(池24h<-1%)放宽门槛; 0=关闭
	thrUp     float64 // [S3] 双涨(BTC30d涨 且 本币30d涨)空单门槛; 0=双涨全禁(T4)。
	//   [真话] 不是"BTC涨段禁空": 涨段硬禁已删, 空头方向性裁判唯一入口=pickThr 双涨收紧。
	//   [P2-11 口径刷新] 现役 thr_up=0.30 = 与基准同(E55 终审取消涨段收紧), 双涨仅禁急跌放宽;
	//   旧注释"现役0.15=conf>0.85"是 0.15 时代口径, 已作废。

	v4 *V4Pack // [2026-10-27 集成] 可选: 非空时 p = 0.5*(pA + pV4)

	lastPMu sync.Mutex
	lastP   map[string]lastPRec
}

// SetV4 [2026-10-27] 挂载 v4 集成包(14维)。为空 = 只用 7 维单模型(现役行为不变)。
func (s *Strategy) SetV4(p *V4Pack) {
	if s == nil {
		return
	}
	s.v4 = p
}

// V4 返回当前挂载的集成包(nil=未启用)
func (s *Strategy) V4() *V4Pack {
	if s == nil {
		return nil
	}
	return s.v4
}

// lastPRec 同一评估bar的 LR p 缓存 (共识闸用; nowMs 不匹配=过期, 不许用)。
type lastPRec struct {
	p     float64
	nowMs int64
}

// pickThr [S3 2026-10-01] 空单门槛三态 (裁判=BTC30d 与 本币30d 双涨才收紧):
//
//	upBoth=true: thrUp<=0 → 全禁(T4); thrUp>0 → 门槛取 thrUp
//	  [P2-11 口径刷新] 现役 thr_up=0.30 = 与基准同(E55 终审取消涨段收紧): 双涨不再比基准更严,
//	  双涨段的唯一效果 = 禁急跌放宽(不走 thrStrong=0.35); thr_up 不得放宽于基准(见 New 钳制)。
//	upBoth=false/未知: 基准 effThr (急跌 thrStrong=0.35, 其余 0.30)。
//	E28: 该"每币有发言权"设计是用户理论主张, OOS总利润+103% vs S1 +74%; E29: 日线采样保留~90%效果。
//	非涨段/趋势未知: effThr (急跌 thrStrong=0.35, 其余 thr=0.30; 未知 fail-open)。
//	[边界口径 统一 P2-10] 出线含边界: p<=thr ⇔ conf>=1-thr 含边界, p==thr 出线(与过线计数同口径)。
//	  旧注释"严格 >, p==thr 拒绝"与实现(:174 p>thr 才拒)矛盾, 以实现为准, 该表述作废。
//	[参数名] upBoth = BTC30d涨 且 本币30d涨 (双涨), 不是单看 BTC。
func pickThr(thr, thrStrong, thrUp, poolRet24h float64, upBoth bool) (float64, bool) {
	if upBoth {
		if thrUp <= 0 {
			return 0, false
		}
		t := thrUp
		if t > thr {
			t = thr // 兜底: 永不放宽于基准 (New() 已钳制+logWarn, 此处防直构实例)
		}
		return t, true
	}
	return effThr(thr, thrStrong, poolRet24h), true
}

// effThr G1 双门槛 (2026-10-01 落地; 依据 dl-profit-lab E21 因果回测:
//
//	G1+21-23禁多 = 0.80笔/天, +0.132%/笔, PF1.39, 6/9段, 最差-0.18%, B条款过线):
//	急跌段 (池24h < -1%) 动量延续 → 放宽到 thrStrong (conf>=0.65);
//	其余 (平稳/弱跌) → thr (conf>=0.70)。
//	thrStrong <= 0 = 关闭 (恒用 thr)。
//	[真话] "涨段硬禁空"(G1时代)已删 —— 那版把 U2/E24 涨段放行整个架空;
//	现役空头方向性裁判 = pickThr 双涨收紧 thrUp, 本函数只服务非双涨/趋势未知场景。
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
	// [P1-10 2026-10-01] thrUp>thr 语义自相矛盾: "收紧门槛"比基准还宽 = 实际放宽。
	//   旧实现只在 pickThr 里静默 min(thr) 钳制, 配置错误全程无感。此处钳制并 logWarn 留痕。
	if thrUp > thr {
		logWarn("lr_short", "[lr_short] thr_up=%.4f > thr=%.4f 会放宽而非收紧, 钳制为 %.4f —— 请修 config (thr_up 应 < thr)",
			thrUp, thr, thr)
		thrUp = thr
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
	// [集成 2026-10-27] 启用 v4 时: p = 0.5*(p_packA + p_v4); v4 特征不全 → fail-closed 不出信号
	if s.v4 != nil {
		bars := make([]v4feat.Bar, len(ctx.C5m))
		for i, c := range ctx.C5m {
			bars[i] = v4feat.Bar{High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume, QuoteVol: c.QuoteVol}
		}
		pb, ok := s.v4.Blend(ctx.Symbol, p, feats, bars)
		if !ok {
			return nil
		}
		p = pb
	}
	s.storeP(ctx.Symbol, ctx.NowMs, p) // [G1] 共识闸用: 同bar缓存
	// [P1-6] 每次真实推理都记扫描摘要，禁止只记过线信号 → 否则无信号窗口显示「0 次推理」
	signal.RecordScanProb(p, 1.0-p)
	// [S3 空单裁判 2026-10-01] 双涨(BTC30d涨 且 本币30d涨)才收紧 thrUp, 其余放行。
	//   任一趋势未知 = fail-open 按非涨 (不收紧)。
	//   E28/29 OOS: 日线口径 2.74笔/天 +0.069%/笔, 总利润+103% (S1对照+74%); 必须限价maker纪律。
	upBoth := ctx.Btc30dOK && ctx.Btc30dChg > 0 && ctx.Coin30dOK && ctx.Coin30dChg > 0
	thr, allow := pickThr(s.thr, s.thrStrong, s.thrUp, ctx.PoolRet24h, upBoth)
	// [P2-10] 近线拒绝日志条件改 p>thr(原 p>=thr): p==thr 现在是出线(含边界),
	//   旧条件会让 p==thr 同 bar 既打[LR空·出线]又打[LR空·近线拒绝] = 同bar双日志。
	// [10-23 日志治理] 近线拒绝日志已关(用户: 一堆说是过线的分不清) —— 只在 v2桥 [仅差时段] 报真正可开的。
	// [边界口径 统一 P2-10] 出线含边界: 放行 ⇔ p<=thr ⇔ conf>=1-thr, p==thr 出线。
	//   旧注释"严格>, p==thr 拒绝"与实现矛盾, 以实现为准(见 pickThr 注释)。
	if !allow || p > thr { // [口径统一 10-10] 出线与过线计数同含边界(过线=sp>=1-thr 含边界), 消灭 p==thr 整被计过线却永不出线的测度缝隙
		return nil
	}
	// [2026-11-30 连涨1天禁空] 昨涨且前日不涨(=刚启动)的币不做空, 见 streak.go / docs §1.15
	if blocked, st := streak1Blocked(ctx.C5m); blocked {
		logWarn("lr_short", "[连涨1天拒开] %s p=%.4f streak=%d (UTC日线)", ctx.Symbol, p, st)
		return nil
	}
	conf := 1.0 - p
	// [10-23 日志治理] 出线日志已关(定案早已完成); 可观察性改由 v2桥 [仅差时段] 提供。
	sig, err := contract.NewSignal(s.Name(), contract.SideSell, ctx.Symbol, contract.SideSell,
		conf, s.exec, fmt.Sprintf("LR p=%.4f conf=%.4f", p, conf), ctx.NowMs, ctx.Price)
	if err != nil {
		logWarn("lr_short", "[LR信号构建失败] %s p=%.4f err=%v", ctx.Symbol, p, err)
		return nil
	}
	return sig
}
