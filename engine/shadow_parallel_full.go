package engine

import (
	"fmt"
	"math"

	"quant-engine/trade"
)

// openParallelShadowOnFullBeds [2026-11-24] 实盘满仓时给影子独立开仓。
//
// 为什么必须单独一条路径:
//
//	Phase2 在 `remainingSlots <= 0` 时整轮 return(engine_scan.go "[满仓] N个候选未开仓"), 而并行
//	影子分支在主循环里 → 实盘一旦满仓就永远走不到。可"影子做实盘因满仓漏掉的单"恰恰是本次
//	对照的核心: 回测里 OKTA/AI#2 两笔就是实盘没床而漏掉、随后各自止损的。
//	实测 2026-11-24 14:33 上产后实盘 4/4 满仓, 全程没有任何 [并行影子] 行 —— 就是这个原因。
//
// 仓位口径:
//
//	与主循环同一条公式 min(POSX, RISK_PCT/(SL×1.5), NOTIONAL_CAP), 但基数用【影子自己的权益】。
//	影子是独立账户(权益 ~2249, 与实盘 389 完全无关), 拿实盘权益算会把它饿死或撑爆。
//	百分比口径的对照(止损率、出场价差)与绝对名义无关, 所以这里不追求与实盘同张数。
//

// shadowSizeFor [2026-11-24 尺寸口径唯一出处] 影子独立尺寸。
//
//	公式与满仓钩子、实盘同一条: min(POSX, RISK_PCT/(SL×1.5), NOTIONAL_CAP), 但基数用【影子自己的权益】。
//	为什么必须用影子权益: 旧实现主循环那条路直接复用实盘 size —— 实测 FLNC/POET 影子保证金各 $46,
//	与实盘持平, 而影子权益 $2168 按公式应为 $378。结果同一影子账户里 BOT/ROK 是 $1570(满仓钩子开的)、
//	FLNC/POET 是 $184(主循环开的), 差 8.1 倍, 绝对盈亏混在一起无法对比。
func (e *Engine) shadowSizeFor(symbol string, slPct, price float64) (size, frac float64) {
	if slPct <= 0 || price <= 0 {
		return 0, 0
	}
	ctv := e.ctValOf(symbol)
	if ctv <= 0 {
		return 0, 0
	}
	eq, _ := e.executor.ShadowAccount()
	if eq <= 0 {
		return 0, 0
	}
	posx := envFloat("POSX", 0.698)
	riskPct := envFloat("RISK_PCT", 0.144)
	capX := envFloat("NOTIONAL_CAP", 0.70)
	frac = math.Min(posx, math.Min(riskPct/((slPct/100)*1.5), capX))
	size = alignOrderSize(eq*frac/(price*ctv), e.lotSzOf(symbol))
	return size, frac
}

// 上限: 影子自己的 4 床由 OpenShadowPosition 内部检查, 满了会返回错误并打 [并行影子跳过]。
func (e *Engine) openParallelShadowOnFullBeds(cands []sigResult) {
	if !shadowParallel() || trade.IsObserveOnly() {
		return
	}
	// 合约规格缓存是懒加载的(ensureInstrumentsCache), 平时只在真实 sizing 时预热;
	// 实盘满仓时 sizing 不跑 → 缓存空 → ctVal 恒 0 → 影子永远算不出张数。这里显式预热。
	e.ensureInstrumentsCache()
	eq, _ := e.executor.ShadowAccount()
	if eq <= 0 {
		return
	}
	posx := envFloat("POSX", 0.698)
	riskPct := envFloat("RISK_PCT", 0.144)
	capX := envFloat("NOTIONAL_CAP", 0.70)
	// [2026-11-24] 入口一行诊断: 没有它, "影子满仓不开仓"只能靠猜(实测首版上产后 4/4 满仓、
	//   有候选、零 [并行影子] 行, 完全看不出卡在哪一步)。
	e.addLog(fmt.Sprintf("[并行影子·满仓] 候选%d个 影子权益$%.0f 公式 POSX=%.3f RISK=%.3f CAP=%.2f",
		len(cands), eq, posx, riskPct, capX))
	for _, c := range cands {
		// [2026-11-24 必修] 满仓分支拿到的是【未过逐币闸】的原始候选(ATR/组合风控/流动性闸
		//   都在下面 remainingSlots>0 才进入的 per-candidate 循环里)。至少先过 ATR 地板 ——
		//   实测漏过一次: ROK(代币化美股, 美东休市) ATR=0.0056% 被影子开仓, 价格冻住白占床 10h。
		if am := atrGateMin(c.symbol); am > 0 && c.sig.AtrPct < am {
			e.addLog(fmt.Sprintf("[并行影子跳过] %s atr=%.3f%% < %.2f (ATR地板, 满仓分支需自行判)",
				c.symbol, c.sig.AtrPct, am))
			continue
		}
		// [2026-11-24 必修] 冷却检查: 主循环那条路候选已过实盘全部闸(含 IsInCooldown),
		//   满仓分支没走那条路 —— 不补的话影子平掉一个币后下一轮立刻重开,
		//   同一币反复开仓会污染样本(用户直接问过"一个币开好几次?")。
		if e.executor.ShadowInCooldown(c.symbol) {
			e.addLog(fmt.Sprintf("[并行影子跳过] %s 冷却中(平仓后不重开)", c.symbol))
			continue
		}
		sl := c.sig.SLPct
		if sl <= 0 || c.price <= 0 {
			e.addLog(fmt.Sprintf("[并行影子跳过] %s SL=%.2f%% price=%.8g (几何非法)", c.symbol, sl, c.price))
			continue
		}
		// [2026-11-24] 尺寸统一走 shadowSizeFor(唯一出处), 不再本函数内联一份。
		size, frac := e.shadowSizeFor(c.symbol, sl, c.price)
		notional := eq * frac
		if size <= 0 {
			e.addLog(fmt.Sprintf("[并行影子跳过] %s 算不出张数 notional=%.2f frac=%.4f", c.symbol, notional, frac))
			continue
		}
		holdMin := c.sig.HoldMin
		if holdMin <= 0 {
			holdMin = 360
			if c.sig.Direction == "buy" {
				holdMin = 180
			}
		}
		if err := e.executor.OpenShadowPosition(c.symbol, c.sig.Direction, size, c.price,
			c.sig.SLPct, c.sig.TPPct, 4, holdMin, c.sig.LossExtend,
			trade.TrailArmForScore(c.sig.Strategy, c.sig.Score)); err != nil {
			e.addLog(fmt.Sprintf("[并行影子跳过] %s %v (实盘满仓, 影子独立判断)", c.symbol, err))
			continue
		}
		sn, sp, spf, swr := e.executor.ShadowStats()
		e.addLog(fmt.Sprintf("[并行影子] %s %s 张数=%g 入=%.8g SL=%.2f%% 名义≈$%.0f (实盘满仓, 影子独立床位; 累计%d笔 %+.1f%% PF%.2f 胜率%.0f%%)",
			c.symbol, c.sig.Direction, size, c.price, c.sig.SLPct, notional, sn, sp, spf, swr*100))
	}
}
