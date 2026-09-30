// cmd/engine — 影子模式: 评估+过门+日志, 禁止下单 (architecture-flex T10)
package main

import (
	"fmt"
	"os"
	"time"

	"quant-engine/internal/config"
	"quant-engine/internal/contract"
	"quant-engine/internal/risk"
	"quant-engine/internal/strategies/lgb_long"
	"quant-engine/internal/strategies/lr_short"
)

// evalOne 构造 MarketCtx 并跑策略+Pipeline; 只打印, 不下单
func evalOne(name string, st contract.Side, ev func(contract.MarketCtx) *contract.Signal,
	pipe *risk.Pipeline, ctx contract.MarketCtx, stt *risk.PortfolioState) {
	sig := ev(ctx)
	if sig == nil {
		return
	}
	ok, reason := pipe.Check(sig, stt, ctx, false)
	if !ok {
		fmt.Printf("[v2][gate] %s %s BLOCK %s\n", sig.Symbol, name, reason)
		return
	}
	fmt.Printf("[v2][signal] %s %s %s score=%.3f — WOULD OPEN (shadow: no submit)\n",
		sig.Symbol, name, sig.Side, sig.Score)
}

func main() {
	cfgPath := "configs/config.flex.json"
	if len(os.Args) > 1 {
		cfgPath = os.Args[1]
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Println("[v2] config load fail:", err)
		os.Exit(1)
	}
	pipe := risk.NewPipeline(cfg.Risk())
	pc := cfg.Portfolio()
	fmt.Printf("[v2] SHADOW MODE — never submits orders\n")
	fmt.Printf("[v2] config thr L=%.2f S=%.2f slL=%.1f slS=%.1f tp=%.1f hold=%d max_pos=%d\n",
		cfg.Strategies["lgb_long"].Thr, cfg.Strategies["lr_short"].Thr,
		cfg.Strategies["lgb_long"].Exec.SLAtr, cfg.Strategies["lr_short"].Exec.SLAtr,
		cfg.Strategies["lgb_long"].Exec.TPAtr, cfg.Strategies["lgb_long"].Exec.MaxHoldMin, pc.MaxPos)

	var lr *lr_short.Strategy
	if s := cfg.Strategies["lr_short"]; s.Enabled {
		e := contract.ExecParams{SLAtr: s.Exec.SLAtr, SLCapPct: s.Exec.SLCapPct, TPAtr: s.Exec.TPAtr,
			MaxHoldMin: s.Exec.MaxHoldMin, StakePct: cfg.Account.StakePct}
		st, err := lr_short.New(s.Model, s.Thr, s.ThrStrong, s.ThrUp, e)
		if err != nil {
			fmt.Println("[v2] lr_short fail:", err)
			os.Exit(1)
		}
		lr = st
		fmt.Printf("[v2] lr_short coins=%d thr=%.2f\n", len(st.CoinList()), st.Threshold())
	}
	var lg *lgb_long.Strategy
	if s := cfg.Strategies["lgb_long"]; s.Enabled {
		e := contract.ExecParams{SLAtr: s.Exec.SLAtr, SLCapPct: s.Exec.SLCapPct, TPAtr: s.Exec.TPAtr,
			MaxHoldMin: s.Exec.MaxHoldMin, StakePct: cfg.Account.StakePct}
		st, err := lgb_long.New(s.Model, s.Thr, e)
		if err != nil {
			fmt.Println("[v2] lgb_long fail:", err)
			os.Exit(1)
		}
		lg = st
		fmt.Printf("[v2] lgb_long thr=%.2f side=%s\n", st.Threshold(), st.Side())
	}

	// 影子自检: 合成上下文过一遍 Pipeline (证明 evaluate→gate→log 链路)
	stt := &risk.PortfolioState{Held: map[string]bool{}, CdUntil: map[string]int64{}, Equity: 10}
	cs := make([]contract.OHLC, 1300)
	for i := range cs {
		cs[i] = contract.OHLC{Ts: time.Now().UnixMilli() + int64(i)*300000, Close: 100, High: 100.2, Low: 99.8, Volume: 1}
	}
	ctx := contract.MarketCtx{Symbol: "SELFTEST", NowMs: cs[len(cs)-1].Ts, C5m: cs, Price: 100}
	if lr != nil {
		evalOne("lr_short", contract.SideSell, lr.Evaluate, pipe, ctx, stt)
	}
	if lg != nil {
		evalOne("lgb_long", contract.SideBuy, lg.Evaluate, pipe, ctx, stt)
	}
	fmt.Println("[v2] shadow self-check done — wire OKX feed here for 24h shadow (T10b live-data)")
	fmt.Println("[v2] order submit path: ABSENT (correct for shadow)")
}
