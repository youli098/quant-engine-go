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

// btcDayLongGate [A方案 2026-10-01] 多单只在 BTC 当日涨时开 (回测判赢格: rel12up 多单仅涨日赚钱)。
//   与 btcUpPauseShortGate 对称: 该门管空(BTC涨2%禁空), 本门管多(BTC跌日禁多)。
//   fail-open: 无 BTC 数据不拦 (与现役门一致)。
type btcDayLongGate struct{ on bool }

func (g btcDayLongGate) Name() string  { return "btc_day_long" }
func (g btcDayLongGate) Enabled() bool { return g.on }
func (g btcDayLongGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideBuy {
		return true, ""
	}
	if st.BtcDayOpen <= 0 || st.BtcPrice <= 0 {
		return true, ""
	}
	chg := (st.BtcPrice/st.BtcDayOpen - 1) * 100
	if chg < 0 {
		return false, fmt.Sprintf("BTC day %+.2f%% < 0", chg)
	}
	return true, ""
}

// maxLongPosGate [A方案 2026-10-01] 多单床位上限 (默认2): 保赚钱空单的床位, 防多单挤仓。
//   max<=0 = 不限。
type maxLongPosGate struct{ max int }

func (g maxLongPosGate) Name() string  { return "max_long_pos" }
func (g maxLongPosGate) Enabled() bool { return g.max > 0 }
func (g maxLongPosGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideBuy {
		return true, ""
	}
	if st.LongCount >= g.max {
		return false, fmt.Sprintf("多单床位满 %d/%d", st.LongCount, g.max)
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
	// [2026-10-04 落地] 原1h/4h>1.5%语义从未验证且六臂教训=小动量拦截有毒(pre6h>3%禁空-614%),
	//   换成回测验证语义: 前6h(72根5m)>20% 禁空。187天对账: 914→863笔(-5%) 连乘1362→4980(3.66x),
	//   拦的是极端拉升追空(SAND类pre6h+31~42%被轧空屠杀), 床位由正常币回填=量不掉。
	if mom, ok := momPct(ctx.C5m, 72); ok && mom > g.pct {
		return false, fmt.Sprintf("chase6h +%.2f%% > %.1f%%", mom, g.pct)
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
