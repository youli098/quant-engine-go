package risk

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"quant-engine/internal/contract"
)

type sessionGate struct {
	on        bool
	buy, sell string
}

// AsiaShanghai 交易时段门时区（UTC+8，与训练端 TRADE_HOURS 口径一致）。
var AsiaShanghai = time.FixedZone("CST", 8*3600)

func (g sessionGate) Name() string  { return "session" }
func (g sessionGate) Enabled() bool { return g.on }
func (g sessionGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	win := g.sell
	if sig.Side == contract.SideBuy {
		win = g.buy
	}
	if ok := inHours(win, time.UnixMilli(ctx.NowMs).In(AsiaShanghai)); ok {
		return true, ""
	}
	return false, fmt.Sprintf("outside %s", win)
}

func inHours(spec string, t time.Time) bool {
	if spec == "" || !strings.Contains(spec, "-") {
		return true
	}
	parts := strings.Split(spec, "-")
	a, e1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	b, e2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if e1 != nil || e2 != nil {
		return true
	}
	h := t.Hour()
	if a < b {
		return h >= a && h < b
	}
	return h >= a || h < b
}

type btcUpPauseShortGate struct {
	on  bool
	pct float64
}

func (g btcUpPauseShortGate) Name() string  { return "btc_up_pause_short" }
func (g btcUpPauseShortGate) Enabled() bool { return g.on }
func (g btcUpPauseShortGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideSell {
		return true, ""
	}
	if st.BtcDayOpen <= 0 || st.BtcPrice <= 0 {
		return true, "" // 无 BTC 则不拦 (fail-open 与现役一致; 有数据才拦)
	}
	chg := (st.BtcPrice/st.BtcDayOpen - 1) * 100
	if chg >= g.pct {
		return false, fmt.Sprintf("BTC day +%.2f%% >= %.1f%%", chg, g.pct)
	}
	return true, ""
}

type lossCooldownGate struct {
	on   bool
	n    int
	bars int
}

func (g lossCooldownGate) Name() string  { return "loss_cooldown" }
func (g lossCooldownGate) Enabled() bool { return g.on }
func (g lossCooldownGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if st.CdUntil[sig.Symbol] > ctx.NowMs {
		return false, "in cooldown"
	}
	if st.Held[sig.Symbol] {
		return false, "already held"
	}
	return true, ""
}

type chaseShortGate struct {
	on  bool
	pct float64
}

func (g chaseShortGate) Name() string  { return "chase_short" }
func (g chaseShortGate) Enabled() bool { return g.on && g.pct > 0 }
func (g chaseShortGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideSell {
		return true, ""
	}
	// 1h=12 bar, 4h=48 bar of 5m
	for _, lag := range []int{12, 48} {
		if mom, ok := momPct(ctx.C5m, lag); ok && mom > g.pct {
			return false, fmt.Sprintf("chase +%.2f%% > %.1f%%", mom, g.pct)
		}
	}
	return true, ""
}

func momPct(cs []contract.OHLC, lag int) (float64, bool) {
	n := len(cs)
	if n < lag+1 {
		return 0, false
	}
	ref := cs[n-1-lag].Close
	cur := cs[n-1].Close
	if ref <= 0 || cur <= 0 {
		return 0, false
	}
	return (cur/ref - 1) * 100, true
}


type volGateKGate struct{ k float64 }

func (g volGateKGate) Name() string  { return "vol_gate_k" }
func (g volGateKGate) Enabled() bool { return g.k > 0 }
func (g volGateKGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	// BTC 1h 振幅 / ATR% > K → 整轮停开 (与实盘 btcVolRatio 同义)
	if st == nil || st.BtcVolRatio <= 0 {
		return true, ""
	}
	if st.BtcVolRatio > g.k {
		return false, "vol spike"
	}
	return true, ""
}
