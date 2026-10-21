// Package lr_long — LR 多头策略 (只 buy)。[2026-10-22 X21 终测落地]
//
// 信号: mtf7b LR 模型 P(up) ∈ [0.65, 0.90) 开多 (下含上不含)。
// 判决依据: 746 天 4 仓组合终测 X21 = +1651.7% vs 现役 +703.3%; 两时代双正; 0.60 带两时代翻脸出局。
// 几何(扫参定案): SL=min(16×ATR, 8%) 地板 2% / TP=24×ATR 地板 4% / 180min 超时 (反弹落袋型, 与空侧相反)。
// 复用: 打分走 lr_short 同 bar 缓存 (LastP), 零重复推理、零扫描摘要双记; 缺席时回退自算。
package lr_long

import (
	"fmt"
	"log"

	"quant-engine/internal/contract"
	"quant-engine/internal/strategies/lr_short"
)

func logWarn(module, format string, args ...interface{}) {
	log.Printf("[WARN ] [%s] %s", module, fmt.Sprintf(format, args...))
}

// bandOK 带制判定 (下含上不含: lo <= p < hi)。why: "below"|"hot"|""
// [边界口径] 与回测 X21 逐字一致: 0.6499 拒 / 0.65 收 / 0.8999 收 / 0.90 拒。
func bandOK(p, lo, hi float64) (bool, string) {
	if p < lo {
		return false, "below"
	}
	if hi > 0 && p >= hi {
		return false, "hot"
	}
	return true, ""
}

type Strategy struct {
	pack  *lr_short.LRPack // 回退打分用 (lr_short 缺席时)
	short *lr_short.Strategy
	exec  contract.ExecParams
	lo    float64 // p >= lo 开多 (含)
	hi    float64 // p <  hi 开多 (不含); hi<=0 = 不封顶
}

func New(short *lr_short.Strategy, packPath string, lo, hi float64, exec contract.ExecParams) (*Strategy, error) {
	if lo <= 0 {
		lo = 0.65
	}
	if hi > 0 && hi <= lo {
		logWarn("lr_long", "[lr_long] thr_hi=%.4f <= thr=%.4f 会永不开单, 钳制为不封顶 —— 请修 config", hi, lo)
		hi = 0
	}
	exec = backfillExec(exec)
	s := &Strategy{short: short, exec: exec, lo: lo, hi: hi}
	if short == nil {
		// 回退路径需要自己的 pack (lr_short 未启用时)
		p, err := lr_short.LoadLRPack(packPath)
		if err != nil {
			return nil, err
		}
		s.pack = p
	}
	return s, nil
}

// X21 审定出场几何(扫参定案, config 漏键/写 0 时的缺省回填真源):
//
//	SL=min(16×ATR, 8%) 地板 2% / TP=24×ATR 地板 4% / 180min 超时(反弹落袋型, 与空侧相反)。
const (
	x21SLAtr      = 16.0
	x21SLCapPct   = 8.0
	x21TPAtr      = 24.0
	x21MaxHoldMin = 180
)

// backfillExec [P2-9 缺省回填] exec 字段缺失/零值逐字段回填 X21 审定几何并 logWarn 留痕。
//
//	why: config 漏写 tp_atr 时旧实现直接把 TPAtr=0 传下去 → TP=0×ATR=0 = TP 价=入场价, 一开仓即"止盈"
//	(或走极远占位), 出场几何整个失真。零值=漏键, 不是合法配置(0 无"关闭"语义), 一律回填。
//	StakePct/MaxPosHint 不在此回填: 仓位口径走全局(engine sizing), 0 有"用全局槽"语义。
func backfillExec(exec contract.ExecParams) contract.ExecParams {
	if exec.SLAtr <= 0 {
		logWarn("lr_long", "[lr_long] exec.sl_atr 缺失/为0, 回填 X21 审定值 %.0f —— 请补 config", x21SLAtr)
		exec.SLAtr = x21SLAtr
	}
	if exec.SLCapPct <= 0 {
		logWarn("lr_long", "[lr_long] exec.sl_cap_pct 缺失/为0, 回填 X21 审定值 %.0f —— 请补 config", x21SLCapPct)
		exec.SLCapPct = x21SLCapPct
	}
	if exec.TPAtr <= 0 {
		logWarn("lr_long", "[lr_long] exec.tp_atr 缺失/为0, 回填 X21 审定值 %.0f (防 TP=入场价) —— 请补 config", x21TPAtr)
		exec.TPAtr = x21TPAtr
	}
	if exec.MaxHoldMin <= 0 {
		logWarn("lr_long", "[lr_long] exec.hold_min 缺失/为0, 回填 X21 审定值 %d —— 请补 config", x21MaxHoldMin)
		exec.MaxHoldMin = x21MaxHoldMin
	}
	return exec
}

func (s *Strategy) Name() string              { return "lr_long" } // 侧锁: _long 后缀 → SideBuy (contract.strategySideOf)
func (s *Strategy) Side() contract.Side       { return contract.SideBuy }
func (s *Strategy) Enabled() bool             { return s != nil }
func (s *Strategy) Exec() contract.ExecParams { return s.exec }
func (s *Strategy) Threshold() float64        { return s.lo }

// Evaluate 带制开多: lo <= p < hi。同 bar 打分优先取 lr_short 缓存 (零重复推理)。
func (s *Strategy) Evaluate(ctx contract.MarketCtx) *contract.Signal {
	if s == nil {
		return nil
	}
	if len(ctx.C5m) < 120 {
		return nil
	}
	var p float64
	ok := false
	if s.short != nil {
		p, ok = s.short.LastP(ctx.Symbol, ctx.NowMs)
	}
	if !ok {
		// 回退: 自算 (lr_short 缺席或同 bar 缓存未命中; 无 pack 则跳过该 bar)
		if s.pack == nil {
			return nil
		}
		feats, ok2 := lr_short.ExtractLRFeatures(ctx.C5m, ctx.C4H, ctx.NowMs, ctx.PoolMom)
		if !ok2 {
			return nil
		}
		pp, err := s.pack.PredictLongLR(ctx.Symbol, feats)
		if err != nil {
			return nil
		}
		p = pp
	}
	// [边界口径] 下含上不含: lo <= p < hi (与回测 X21 逐字一致)
	if ok2, why := bandOK(p, s.lo, s.hi); !ok2 {
		if why == "hot" {
			logWarn("lr_long", "[LR多·拒绝] %s p=%.4f >= thr_hi=%.4f (狂热尾巴)", ctx.Symbol, p, s.hi)
		}
		return nil
	}
	logWarn("lr_long", "[LR多·出线] %s p=%.4f band=[%.2f,%.2f)", ctx.Symbol, p, s.lo, s.hi)
	sig, err := contract.NewSignal(s.Name(), contract.SideBuy, ctx.Symbol, contract.SideBuy,
		p, s.exec, fmt.Sprintf("LR_long p=%.4f", p), ctx.NowMs, ctx.Price)
	if err != nil {
		logWarn("lr_long", "[LR多头信号构建失败] %s p=%.4f err=%v", ctx.Symbol, p, err)
		return nil
	}
	return sig
}
