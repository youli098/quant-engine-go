package engine

import (
	"fmt"
	"math"
	"quant-engine/okx"
	"quant-engine/signal"
	"time"
)


func (e *Engine) calcDynamicLeverage(sig *signal.Signal, balance float64, openPos int) int {
	base := 10.0 // [2026-10-01 用户] 一般杠杆10左右(基准); 高确定性信号经conviction升到15
	// 余额因子：钱越少杠杆越低(防小资金归零); 大资金更敢玩(本金厚, 单笔亏1%伤不筋骨)
	balFactor := 1.0
	if balance < 3 {
		balFactor = 0.6
	} else if balance < 30 {
		balFactor = 0.8
	} else if balance >= 200 {
		balFactor = 1.2 // 大资金微升: 钱多了反而该更敢用杠杆, 而非惩罚性降杠杆
	} else {
		balFactor = 1.0
	}
	// [2026-10-01] 信号强度因子已并入conviction分档(一般10/高确定15)
	// 持仓数因子：每多1仓-10%
	posFactor := 1.0 - float64(openPos)*0.1
	if posFactor < ScoreBase {
		posFactor = ScoreBase
	}
	// 【2026-08-29 修复】波动率因子：ATR%越高杠杆越低（波动率与杠杆负相关）。
	// 旧逻辑杠杆仅由余额/信号强度/持仓数决定，高波动币(ATR%=5%)与低波动币(ATR%=0.5%)
	// 拿到相同基础杠杆15x，高波动市况下止损被噪音击穿→爆仓风险被低估。
	// 设计：ATR%≤1%（基准点）不惩罚；ATR%>1% 线性降杠杆，阻尼 atrLeverDamp（env可配，默认0.25）。
	// 例：ATR=3%→volFactor=1.0-2.0*0.25=0.5；ATR=5%→1.0-4.0*0.25=0.0→夹到下限 atrLeverFloor(0.4)。
	volFactor := 1.0
	atrLeverDamp := envFloat("ATR_LEVER_DAMP", 0.25)
	atrLeverFloor := envFloat("ATR_LEVER_FLOOR", 0.4)
	if sig != nil && sig.AtrPct > 0 {
		if sig.AtrPct > 1.0 {
			volFactor = 1.0 - (sig.AtrPct-1.0)*atrLeverDamp
		}
		if volFactor < atrLeverFloor {
			volFactor = atrLeverFloor
		}
		if volFactor > 1.0 {
			volFactor = 1.0
		}
	}
	// [2026-10-01 用户] 杠杆分档: 一般10左右, 系统更确定能盈利(信号分数高)可开到15。
	// 确定性映射: score 0.5→0分(杠杆10), score 1.0→满分(杠杆15), 线性。
	conviction := 0.0
	if sig != nil {
		conviction = (sig.Score - 0.5) / 0.5
		if conviction < 0 {
			conviction = 0
		}
		if conviction > 1 {
			conviction = 1
		}
	}
	lever := base + 5.0*conviction // 10~15
	lever *= balFactor * posFactor * volFactor
	// [2026-09-30] 杠杆让位止损(用户: 杠杆必须动态+止损要放宽): 动态因子不动, 但杠杆被"止损所需空间"封顶。
	// 止损=8×ATR(封顶8%, 与sl_atr8/sl_cap8口径一致)必须放进强平距离内, 否则先强平后止损
	// (ONE案例: SL挂强平外=白挂+罚款1.73U; LIT案例: 15x下止损被压到5%档9分钟被噪音扫掉)。
	// 例: ATR=3%→止损8%顶格→杠杆自动≤9x(强平距~11%>8%从容); ATR=0.5%→止损4%→15x不受限。
	if sig != nil && sig.AtrPct > 0 {
		slWant := math.Min(sig.AtrPct*8.0/100.0, 0.08) // 目标止损宽度(小数)
		if levCapForSL := math.Floor(1.0/(slWant*1.2 + 0.005)); levCapForSL < lever {
			lever = levCapForSL
		}
	}
	// 杠杆优先，止损跟着杠杆走（不反过来用SL卡杠杆）。
	// clampSLToLiquidation 会在开仓时根据实际杠杆自适应SL宽度。
	const maxLeverHard = 15.0 // [2026-10-01 用户] 一般10左右, 高确定性可到15 → 硬顶15(确定性封顶)
	if lever > maxLeverHard {
		lever = maxLeverHard
	}
	if lever < 2 {
		lever = 2
	}
	// [2026-09-01 修复] math.Round替代int()截断：杠杆14.9999应取15而非14
	// 避免浮点精度导致杠杆偏低→保证金占用偏高→资金效率降低
	lev := int(math.Round(lever))
	// 合约自身杠杆上限：股票类合约（MSFT/ADBE等）只有5-20x，
	// 超了 SetLeverage 报 59102，之后下单必然失败。
	// [P3 修复] 上限必须夹在取整**之后**：旧顺序「先夹后Round」会让 10.6(instLever=10)
	// Round 成 11 越过合约上限 → 59102。取整后再截断，保证返回值不越 instLever。
	if instLever := e.maxLeverOf(sig.Symbol); instLever >= 1 && float64(lev) > instLever {
		lev = int(instLever)
	}
	return lev
}

// maxLeverOf 查合约允许的最大杠杆（0=查不到）
func (e *Engine) maxLeverOf(symbol string) float64 {
	lever, _ := e.instOf(symbol)
	return lever
}

// lotSzOf 查合约最小下单单位（查不到返回1=整数张）
func (e *Engine) lotSzOf(symbol string) float64 {
	_, l := e.instOf(symbol)
	if l <= 0 {
		return 1
	}
	return l
}

// instOf 从缓存取 (lever, lotSz)
func (e *Engine) instOf(symbol string) (lever, lotSz float64) {
	e._warmupCacheMu.RLock()
	insts := e._instrumentsCache
	e._warmupCacheMu.RUnlock()
	for _, i := range insts {
		if i.InstID == symbol {
			return i.Lever, i.LotSz
		}
	}
	return 0, 0
}

// ctValOf 查合约面值（算名义值用）。查不到返回0，调用方会跳过该仓。
func (e *Engine) ctValOf(symbol string) float64 {
	e._warmupCacheMu.RLock()
	insts := e._instrumentsCache
	e._warmupCacheMu.RUnlock()
	for _, i := range insts {
		if i.InstID == symbol {
			return i.CtVal
		}
	}
	return 0
}

// minSzOf 查合约最小下单张数。查不到回 lotSz（与 calcPositionSizeFixed 同策略）。
func (e *Engine) minSzOf(symbol string) float64 {
	e._warmupCacheMu.RLock()
	insts := e._instrumentsCache
	e._warmupCacheMu.RUnlock()
	for _, i := range insts {
		if i.InstID == symbol {
			if i.MinSz > 0 {
				return i.MinSz
			}
			break
		}
	}
	return e.lotSzOf(symbol)
}

// accountNotionalUsed Σ(当前持仓名义值) = Σ size×entryPrice×ctVal, 即账户已用名义敞口。
// [P1-②] max_account_leverage 的分子口径(Σ持仓名义/权益): 按单仓名义封顶永远测不到
//   账户级风险。注: 同轮并发开仓时各候选 sizing 读到的 Σ 可能略滞后(仓位异步登记),
//   属 best-effort; 硬兜底仍是 max_positions 数量闸与单笔风险闸。
func (e *Engine) accountNotionalUsed() float64 {
	if e.executor == nil {
		return 0
	}
	total := 0.0
	for _, p := range e.executor.GetPositions() {
		// [P2复查] Size带符号(OKX net模式空单pos<0): <=0跳过会漏掉全部空单
		//   -> Σ名义对空单失明 -> 杠杆刹车失效; 累加也必须取绝对值。
		if p == nil || p.EntryPrice <= 0 || p.Size == 0 {
			continue
		}
		total += math.Abs(p.Size) * p.EntryPrice * e.ctValOf(p.Symbol)
	}
	return total
}

// alignOrderSize 按 OKX 合约的最小下单单位向下对齐张数。
// 不能直接 math.Floor：部分合约的 lotSz 不是 1，直接取整会导致下单数量不合法。
func alignOrderSize(size, lotSz float64) float64 {
	if size <= 0 {
		return 0
	}
	if lotSz <= 0 {
		return math.Floor(size)
	}
	return math.Floor(size/lotSz+1e-9) * lotSz
}

// alignOrderSizeUp 按 lotSz 向上对齐（下限类计算用）。
//
// 不能用 math.Ceil：它向上取到整数，而 lotSz 可以是 0.1/0.01（股票类合约全是 0.01）。
// 实测 BEAT(lotSz=0.1, ctVal=10, 9x) 的 0.2173 张被 Ceil 拉到 1.0 张，保证金放大 4.6 倍。
func alignOrderSizeUp(size, lotSz float64) float64 {
	if size <= 0 {
		return 0
	}
	if lotSz <= 0 {
		return math.Ceil(size)
	}
	return math.Ceil(size/lotSz-1e-9) * lotSz
}

// riskCutSize 单笔最坏亏损口径缩仓 (2026-10-11 风险口径修正):
//   perUnitRisk = price×ctVal×finalSL%/100×slipK (每张最坏美元亏损, 含穿仓系数)
//   worst = size×perUnitRisk ≤ maxDollarRisk 时原样返回(本函数只砍不加, 除法爆仓在结构上不存在);
//   超阈值按比例缩并对齐 lotSz(向下), 对齐后最坏亏损必 ≤ 阈值。
func riskCutSize(size, perUnitRisk, maxDollarRisk, lotSz float64) float64 {
	if size <= 0 || perUnitRisk <= 0 || maxDollarRisk <= 0 {
		return size
	}
	worst := size * perUnitRisk
	if worst <= maxDollarRisk {
		return size
	}
	return alignOrderSize(size*(maxDollarRisk/worst), lotSz)
}

// calcPositionSizeFixed 用预计算的固定保证金计算仓位大小（Phase 2均分保证金用）
func (e *Engine) calcPositionSizeFixed(symbol string, price float64, leverage int, strength float64, fixedMargin float64) float64 {
	// 获取合约面值(缓存，加锁防并发竞争)——和calcPositionSize同样的填充逻辑
	e._warmupCacheMu.RLock()
	cacheValid := e._instrumentsCache != nil && time.Now().Unix()-e._instrumentsCacheTs <= 3600
	e._warmupCacheMu.RUnlock()
	if !cacheValid {
		e._warmupCacheMu.Lock()
		if e._instrumentsCache == nil || time.Now().Unix()-e._instrumentsCacheTs > 3600 {
			// [P1-1] 规格必须与下单盘一致：模拟盘 lotSz/minSz/ctVal 与实盘不同（51121）。
			// 实盘用 Live（币池更全）；模拟盘用 GetInstruments（跟 x-simulated-trading 头）。
			var insts []okx.Instrument
			var err error
			if e.client.IsDemo() {
				insts, err = e.client.GetInstruments("SWAP")
			} else {
				insts, err = e.client.GetInstrumentsLive("SWAP")
			}
			if err == nil && len(insts) > 0 {
				e._instrumentsCache = insts
				e._instrumentsCacheTs = time.Now().Unix()
				e.addLog(fmt.Sprintf("[合约缓存] 已加载%d个SWAP合约(%s)", len(insts), map[bool]string{true: "模拟盘", false: "实盘"}[e.client.IsDemo()]))
			} else {
				e.addLog(fmt.Sprintf("[合约缓存] 加载失败: %v", err))
			}
		}
		e._warmupCacheMu.Unlock()
	}
	e._warmupCacheMu.RLock()
	instruments := e._instrumentsCache
	e._warmupCacheMu.RUnlock()
	if instruments == nil {
		e.addLog(fmt.Sprintf("[跳过] %s 合约缓存为nil", symbol))
		return 0
	}
	ctVal := 0.0 // 找不到合约就不开仓（之前默认0.01导致保证金算错）
	lotSz := 0.0
	minSz := 0.0
	maxLmtSz := 0.0
	for _, inst := range instruments {
		if inst.InstID == symbol {
			ctVal = inst.CtVal
			lotSz = inst.LotSz
			minSz = inst.MinSz
			maxLmtSz = inst.MaxLmtSz
			break
		}
	}
	if ctVal <= 0 {
		e.addLog(fmt.Sprintf("[跳过] %s 合约不在缓存中(共%d个)", symbol, len(instruments)))
		return 0
	}
	// 诊断: 打印计算参数
	_rawSize := fixedMargin * float64(leverage) / (price * ctVal)
	e.addLog(fmt.Sprintf("[尺寸计算] %s margin=$%.2f lever=%d price=%.6f ctVal=%.2g lotSz=%.4g rawSize=%.4g minSz=%.4g",
		symbol, fixedMargin, leverage, price, ctVal, lotSz, _rawSize, minSz))
	if lotSz <= 0 {
		lotSz = 1
	}
	if minSz <= 0 {
		minSz = lotSz
	}

	marginPerPos := fixedMargin

	// 回撤缩仓：用户2026-08-15明确要求彻底移除（"回撤刹车直接去掉不要"）。
	// 该机制仅在权益>=varExemptEquity(200)时生效，小账户运行时是no-op，
	// 但代码层面不再保留任何回撤触发的缩仓/禁开仓逻辑。
	// 账户级风险交由用户自负（见SOUL/USER约束：风控可取消，用户自行承担风险）。

	if strength <= 0 {
		strength = 1.0
	}
	if strength > 1.5 {
		strength = 1.5
	}

	// 回撤缩仓保留（只会缩小，不会放大）。
	// strength 不在这里乘：调用方已经用 scoreFactor 调过保证金了，
	// 两处都乘会双重放大。
	size := marginPerPos * float64(leverage) / (price * ctVal)
	size = alignOrderSize(size, lotSz)

	// 名义值上限。
	//
	// 旧代码这里卡"总权益50%"，它是保证金变小的真凶：$113权益 → 名义值封顶$57，
	// 16x 下实占保证金只有 $57/16 = $3.56，杠杆越高保证金越少（完全反直觉）。
	// 现在改成两条真正有意义的约束：
	//   1) 保证金约束 —— 名义值 = 目标保证金 × 杠杆（这才是"每仓$20保证金"的定义）
	//   2) 账户总杠杆刹车 —— 全部持仓名义值之和不超过 权益 × maxAccountLeverage
	// 可用余额约束保留（不能超过账户真实能拿出的钱）。
	notional := size * price * ctVal
	totalEq := e.getTotalEq()
	if totalEq <= 0 {
		totalEq = e.getPaperBal()
	}
	maxNotionalByMargin := marginPerPos * float64(leverage)
	// 改用 totalEq（总权益）而非 paperBal（扣减后可用余额）：
	// 预算 fixedMargin 本就是按 totalEq 算的（Phase2 targetPerPos=totalEquity×stake_pct(0.10)），
	// 若这里再用 paperBal 卡关，前面仓开完会把可用余额吃光，后面仓被砍到$1~2（ZRO实测13张/$1.9）。
	// 改用 totalEq 后每个仓都按预算独立开，顺序不再影响单仓大小。账户总杠杆由 maxNotionalByAccount 兜底。
	maxNotionalByAvailable := totalEq * MarginSafetyPct * float64(leverage)
	// 账户总杠杆刹车。[2026-09-12 P0-5修复] 原硬编码 10.0 使 config 的
	// max_account_leverage 成为死参数, 现读取配置; 配置值<=0 时回落 10.0(宽上限)。
	// [P1-② 修复] 口径必须是「账户级总杠杆 = Σ持仓名义/权益」, 不能按单仓名义封顶:
	//   旧实现 maxNotionalByAccount = totalEq×13 被当成**单仓名义值上限**, 而单仓名义
	//   ≈ 权益×0.5×杠杆 ≈ 5×权益, 永远摸不到 13×权益 → 该闸自上线从未触发,
	//   config 调多小都不生效(死参数)。现改为: 允许新开名义 = 权益×max_account_leverage
	//   − Σ(已持仓名义), 触顶即砍单/拒单(与下方 maxNotional 夹取同一通道)。
	maxNotionalByAccount := totalEq * 10.0
	if e.maxAccountLeverage > 0 {
		usedNotional := e.accountNotionalUsed()
		maxNotionalByAccount = totalEq*e.maxAccountLeverage - usedNotional
		if maxNotionalByAccount < 0 {
			maxNotionalByAccount = 0
		}
	}
	maxNotional := math.Min(maxNotionalByMargin,
		math.Min(maxNotionalByAvailable, maxNotionalByAccount))
	if notional > maxNotional && maxNotional > 0 {
		size = alignOrderSize(maxNotional/(price*ctVal), lotSz)
	}
	if maxNotional <= 0 {
		e.addLog(fmt.Sprintf("[跳过] %s 账户名义值上限为0(权益$%.2f)", symbol, totalEq))
		return 0
	}
	if maxLmtSz > 0 && size > maxLmtSz {
		size = alignOrderSize(maxLmtSz, lotSz)
	}

	// 保证金下限$1：仓位太小时抬到能占约$1保证金的张数。
	//
	// 两个必须遵守的约束（旧代码都违反了）：
	//  1) 向上对齐必须按 lotSz，不能用 math.Ceil 取整数
	//     —— BEAT(lotSz=0.1) 的 0.2173 张被 Ceil 拉到 1.0 张，保证金放大 4.6 倍。
	//  2) 抬完必须重新夹一次 maxNotional
	//     —— 否则这一步会把上面所有名义值上限（保证金/可用余额/账户总杠杆）全部覆盖。
	//     实测 BEAT 上限算出来只允许 $28.89，实际开到 $41.42，超限 1.4 倍。
	const minMarginTarget = 1.0
	needSizeForMinMargin := alignOrderSizeUp(minMarginTarget*float64(leverage)/(price*ctVal), lotSz)
	if needSizeForMinMargin < minSz {
		needSizeForMinMargin = minSz
	}
	if size < needSizeForMinMargin {
		needMargin := needSizeForMinMargin * price * ctVal / float64(leverage)
		availMargin := totalEq * MarginSafetyPct
		needNotional := needSizeForMinMargin * price * ctVal
		// 抬到 $1 保证金不能突破名义值上限：宁可保持小仓，也不让单笔敞口失控
		if needMargin <= availMargin && (maxNotional <= 0 || needNotional <= maxNotional) {
			size = needSizeForMinMargin
		} else if needNotional > maxNotional && maxNotional > 0 {
			e.addLog(fmt.Sprintf("[仓位] %s 抬到$1保证金需名义值$%.2f>上限$%.2f，保持%.8g张",
				symbol, needNotional, maxNotional, size))
		}
	}

	// 兜底：任何路径都不允许超过名义值上限（防止后续再加逻辑时又被绕过）
	if maxNotional > 0 && size*price*ctVal > maxNotional {
		size = alignOrderSize(maxNotional/(price*ctVal), lotSz)
	}

	// 最终检查：minSz + 可用余额
	if size < minSz {
		e.addLog(fmt.Sprintf("[跳过] %s 数量%.8g低于最小下单量%.8g", symbol, size, minSz))
		return 0
	}
	finalMargin := size * price * ctVal / float64(leverage)
	availableMargin := totalEq * MarginSafetyPct
	if finalMargin > availableMargin {
		e.addLog(fmt.Sprintf("[跳过] %s 所需保证金$%.4f超过可用预算$%.4f", symbol, finalMargin, availableMargin))
		return 0
	}
	return size
}

// 插针保护：价格急变时短暂暂停止损，躲过影线打掉盈利仓位。
//
// 07-30 ACH 强平事故（-3.21，占六天亏损 40%）：做空浮亏 -2.61% 时价格连续急涨，
// 保护在 09:05~09:12 触发 7 次、每次把 PinProtectedCount 重置为 3，而
// checkPositionPrice 见 Count>0 即 return —— 止损被永久豁免，一路涨到强平。
// 保护的本意是别让影线打掉盈利仓，不是让亏损仓免于止损。
const (
	pinPauseCycles    = 3   // 每次授予暂停几个检查周期
	pinMaxGrants      = 3   // 单仓累计授予上限，防连续急变把计数器反复续期
	pinMinStopDistPct = 1.0 // 距止损线不足此比例时不再授予（ACH 当时只差 0.34%）
	pinSpikePct       = ScoreBase // 急变判定：与上一次报价相差超过此比例
)

// pinGrantable 判断是否该授予插针保护。price 为当前报价。
