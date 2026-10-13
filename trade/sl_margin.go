package trade

import (
	"fmt"
	"math"
)

// sl_margin.go — 止损保证金保障 [2026-10-11 用户铁律]
//
// 铁律: 止损=回测最优几何(sig.SLPct, 12×ATR封顶8%地板2%), 任何外部因素不得把止损改窄。
//   强平距放不下宽止损时, 用保证金把强平线推远, 而不是把止损钳窄(旧钳链行为)。
//
// 失败链(用户定 [10-12 改序]): ①SetLeverage 降杠杆(逐仓降杠杆=自动加保证金到 notional×m;
//   降杠杆优先: 不占用可用余额, 保证金留着开新仓) ②降不上→AddPositionMargin 加保证金
//   (补到 notional×m, 名义杠杆不动) ③都失败(余额不足)→止损照挂目标值+告警
//   (此时强平线≈止损位, 最坏≈穿仓1.5x 预算内, 绝不平仓/绝不改窄止损)。
//   数学等价: 两序终态保证金都是 notional×m(m=RequiredMarginRate 反解, 闭式 ≈ slPct/0.85+3×mmr),
//   顺序只影响失败 fallback 路径。
//
// RequiredMarginRate 反解钳链: 求使回测止损 slWant% 完整通过实仓钳链(不被收窄)的
//   最低保证金率(占名义, 小数)。判定复用 previewFinalSLFrom 同一份函数 = 与实仓同源,
//   杜绝两套公式漂移。逐 0.5% 步进搜索, 单调(保证金越多强平距越远), 取首个通过点。

// RequiredMarginRate 返回止损 slWantPct(%) 不被收窄所需的最低保证金率(小数, 占名义)。
// mmr 为维持保证金率(小数)。验证用 Ceil(1/m) 整数杠杆(=假设保证金≤实际, 保守方向,
// 杜绝 floor 取整"假设保证金比实际多"的乐观偏差)。失败兜底: 50% 保证金率。
func RequiredMarginRate(slWantPct, mmr float64) float64 {
	if slWantPct <= 0 {
		return 0.10 // 无止损要求时给 10% 名义保证金(≥10x 安全垫), 不允许 0
	}
	// 保证金率 m ↔ 整数杠杆 lev = ceil(1/m)(保守)。previewFinalSLFrom(mmr, lev, slWant)
	// 若返回 finalSL == slWant(±1e-9) 即"止损完整表达, 未被收窄"。
	for m := 0.005; m <= 0.50; m += 0.005 {
		levReal := 1.0 / m
		levInt := int(math.Ceil(levReal))
		if levInt < 1 {
			levInt = 1
		}
		_, finalSL := previewFinalSLFrom(mmr, levInt, slWantPct)
		if finalSL >= slWantPct-1e-9 {
			return m
		}
	}
	return 0.50
}

// MarginTopUp 计算实际需要补加的保证金(USDT)。
//
//	notional      仓位名义(USDT)
//	nominalLever  名义杠杆(4-15动态档, 只决定初始保证金=notional/lever)
//	slWantPct     回测止损目标(%)
//	mmr           维持保证金率(小数)
//
// 返回 (needMargin 需要的总保证金, topUp 需补加量)。topUp<=0 表示初始保证金已够。
func MarginTopUp(notional float64, nominalLever int, slWantPct, mmr float64) (need, topUp float64) {
	if notional <= 0 {
		return 0, 0
	}
	m := RequiredMarginRate(slWantPct, mmr)
	need = notional * m
	initial := 0.0
	if nominalLever > 0 {
		initial = notional / float64(nominalLever)
	}
	topUp = need - initial
	if topUp < 0 {
		topUp = 0
	}
	return need, topUp
}

// StopFitsAt 校验给定有效杠杆(=名义/实际保证金)下, 回测止损 slWant% 是否完整表达(不被钳窄)。
// 与 RequiredMarginRate 同一份钳链数学(previewFinalSLFrom)。
func StopFitsAt(lever int, slWantPct, mmr float64) bool {
	if lever < 1 {
		lever = 1
	}
	_, finalSL := previewFinalSLFrom(mmr, lever, slWantPct)
	return finalSL >= slWantPct-1e-9
}

// EnsureStopMargin [2026-10-11 铁律] 止损保证金保障 —— 一次性算清, 无副作用循环:
//
//	m = RequiredMarginRate(slWant, mmr) 纯计算(无IO)出最低保证金率 → 目标有效杠杆 = 1/m;
//	① 一次 SetLeverage(ceil(1/m)) 降杠杆(逐仓降杠杆=自动补足到 notional/targetLev ≈ notional×m)
//	  [2026-10-12 用户定序] 降杠杆优先 —— 加保证金占用可用余额, 降杠杆不动余额, 保证金留着开新仓;
//	② 失败 → 一次 AddPositionMargin(补到 notional×m) 加保证金(名义杠杆不动);
//	③ 两次都失败(余额不足/API挂) → 返回 false: 调用方挂目标止损+告警,
//	   绝不平仓、绝不把止损改窄(此时强平线≈止损位, 最坏≈穿仓1.5x 预算内)。
//
// 两序数学等价: 终态保证金均为 notional×m(m ≈ slPct/0.85+3×mmr 反解), 顺序只决定失败 fallback 路径。
//
// [并发安全] 纯网络调用+纯计算, 不获取任何互斥锁 —— 调用方必须处于无锁上下文
// (OCO goroutine/同步预取段), 遵守 executor"[网络调用移出锁外]"铁律(09-28 死锁教训)。
type MarginEnsurer interface {
	GetMMR(instID string, targetSz ...float64) float64
	AddPositionMargin(instID string, amt float64) error
	SetLeverage(instID, lever, mgnMode string) error
}

func EnsureStopMargin(cli MarginEnsurer, symbol string, notional, sz float64, lever int, slWantPct float64) (effLever int, ok bool) {
	effLever = lever
	if cli == nil || notional <= 0 || slWantPct <= 0 {
		return lever, true
	}
	// [2026-10-13 TTMI 事故] mmr 必须带实际张数查档: 不带张数=selectMMR 取最高档,
	//   顶档 mmr 对小仓是垃圾值(TTMI 顶档 46% vs 实际 1.7 张档 3.5%) → StopFitsAt
	//   全判"放不下" → RequiredMarginRate 搜到底 50% 兜底 → 有效杠杆 2x → 保证金
	//   多锁 3 倍($26.6 需求锁 $93, 可用余额被抽干, 后续开不了仓)。
	//   sz<=0(张数真未知)时 GetMMR 维持"取最高档"保守语义不变; 张数取绝对值
	//   (net 空单 Size 为负, 防再触发顶档垃圾档)。
	mmr := cli.GetMMR(symbol, math.Abs(sz))
	if StopFitsAt(lever, slWantPct, mmr) {
		return lever, true // 本来就放得下: 零操作
	}
	// 一次性算清目标保证金率/等效杠杆
	m := RequiredMarginRate(slWantPct, mmr)
	targetLev := int(1.0 / m)
	if targetLev < 2 {
		targetLev = 2
	}
	if targetLev >= lever {
		targetLev = lever - 1 // 防御(不该到这): 至少降一档
	}
	if targetLev < 2 {
		targetLev = 2
	}
	// ① 一次降杠杆(=自动补足到 notional/targetLev ≈ notional×m) [2026-10-12 用户定序: 降杠杆优先,
	//    不占用可用余额, 保证金留着开新仓]
	if err := cli.SetLeverage(symbol, fmt.Sprintf("%d", targetLev), "isolated"); err == nil {
		return targetLev, true
	}
	// ② 降杠杆失败 → 一次加保证金(名义杠杆不动, 补到 notional×m)
	if _, topUp := MarginTopUp(notional, lever, slWantPct, mmr); topUp > 0.01 {
		if err := cli.AddPositionMargin(symbol, topUp); err == nil {
			return targetLev, true // 保证金=notional×m → 有效杠杆=1/m → 止损完整表达(数学保证)
		}
	}
	// ③ 都失败: 不平仓不改窄
	return lever, false
}
