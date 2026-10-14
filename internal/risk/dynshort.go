package risk

import (
	"fmt"

	"quant-engine/internal/contract"
)

// shortDynCapGate [动态空闸 2026-10-15] 滚动战绩转负 → 空单并发收至 cap, 均值转正即恢复。
//
//	依据(2026-10-15 recon_layers/_dyn_cap 回测, 2年×419币, 现役闸栈+SL12/TP36地板+穿仓1.5x):
//	  现状4空全开: 2026 sumF +599% / 死收2: +826% / 动态w10: +940%(单量1316保89%); 2y空单 -214%→+483%。
//	  刹车学费≈-8%(均值翻负即停, 非等N笔全亏), 中位30小时自动恢复, 最长15天(深红期连亏段, 收着是对的)。
//	  零挨打触发器(信号扎堆限流/在仓浮亏闸/2连亏即收)全被证伪, 已实现均值是唯一有效判别源。
//	语义: 只拦新开空单(lr_short/funding_short); 多单与在仓单零影响; 样本<window 不收紧(fail-open)。
//	开关: short_dyn_on=false 一键关闭(cap=0/window=0 同效), 与日亏熔断相互独立。
type shortDynCapGate struct {
	on     bool
	cap    int
	window int
}

func (g shortDynCapGate) Name() string { return "short_dyn_cap" }

func (g shortDynCapGate) Enabled() bool { return g.on && g.cap > 0 && g.window > 0 }

func (g shortDynCapGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if !g.Enabled() || sig == nil || sig.Side != contract.SideSell {
		return true, ""
	}
	n := len(st.RecentPnls)
	if n < g.window {
		return true, "" // 样本不足: fail-open(与回测 len(hist)>=win 才收紧逐位一致)
	}
	w := st.RecentPnls[n-g.window:]
	sum := 0.0
	for _, v := range w {
		sum += v
	}
	mean := sum / float64(g.window)
	if mean >= 0 {
		return true, "" // 均值>=0 恢复全开(边界0放行, 与回测 <0 才收逐位一致)
	}
	if st.ShortCount < g.cap {
		return true, ""
	}
	return false, fmt.Sprintf("动态空闸: 最近%d笔均值%.2fU<0, 空单床位 %d/%d", g.window, mean, st.ShortCount, g.cap)
}
