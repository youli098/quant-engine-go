package engine

import (
	"fmt"
	"math"
	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
	"time"
)

func (e *Engine) calcDynamicLeverage(sig *signal.Signal, balance float64, openPos int) int {
	// ===== [2026-12-06 用户拍板 · 杠杆固定档] =====
	// 线上统一 LEVER_FIX(默认 4x)，与回测「实盘同构」SIZE_LEVER=4 逐位对齐
	//   (12-04 1m/5seeds 实测: 期末 $71,082 / 最低权益 $441 / MDD −33.85% / 每笔 +0.920%)。
	// 语义边界(改前必读):
	//   ① 本层只做"选档"，不做风险封顶 —— 止损放不下的单由 trade/executor.go 的
	//     openLeverageCap(SL%/mmr) 在执行层二次封顶(例: 极端接多 SL=25% 会被落回 3x，
	//     4x 的强平距 23% 装不下 25% 止损)。删掉那层封顶才是真事故。
	//   ② 仍受合约自身上限约束(maxLeverOf: 部分新币/股票代币只有 3x/10x)。
	//   ③ 杠杆同时是仓位因子(名义 = 保证金×杠杆): 固定 4x 会把第 5 单起的名义放大
	//     33%~100% —— 这是被验证过的加仓口径，不是装饰性改动。
	//   回滚: 环境变量 LEVER_FIX=0 → 走下方旧动态公式(余额/持仓数/波动率三因子)，逐位不变。
	if fix := envFloat("LEVER_FIX", 4); fix > 0 {
		lev := int(math.Round(fix))
		if lev < 2 {
			lev = 2
		}
		if lev > 15 { // 与动态档硬顶同源，防非法配置把杠杆抬过 15
			lev = 15
		}
		if sig != nil {
			if instLever := e.maxLeverOf(sig.Symbol); instLever >= 1 && float64(lev) > instLever {
				lev = int(instLever)
			}
		}
		return lev
	}
	// ===== 以下为 LEVER_FIX=0 的旧动态公式(2026-08~12 生产口径，勿删) =====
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
	// 地板线夹取 [0,1]: 防非法配置把"下限"抬成杠杆放大器(>1)或负数。
	if atrLeverFloor > 1.0 {
		atrLeverFloor = 1.0
	}
	if atrLeverFloor < 0 {
		atrLeverFloor = 0
	}
	// [P1 修复 2026-10-11] ATR 缺失/为零 = 波动未知 ≠ 低波动, 绝不放行 volFactor=1.0 满杠杆:
	//   旧逻辑 `if sig != nil && sig.AtrPct > 0` 整块跳过(含"高波动封杠杆"整段) → ATR 缺失的
	//   候选无惩罚拿满杠杆, 是「缺失当安全」的激进方向, 违反 fail-safe 铁律(数据缺失宁可少开)。
	//   现改为: 缺失时 volFactor 取下限 ATR_LEVER_FLOOR(保守档, 与高波动封顶同一条地板线)并
	//   logWarn 留痕 —— 与已知低波动(ATR≤1% → volFactor=1.0)明确区分。
	if sig == nil || sig.AtrPct <= 0 {
		volFactor = atrLeverFloor
		sym, atrVal := "", 0.0
		if sig != nil {
			sym, atrVal = sig.Symbol, sig.AtrPct
		}
		logWarn("risk", "[杠杆] %s ATR缺失(AtrPct=%.4g<=0), volFactor取下限%.2f(保守档), 不按低波动放行",
			sym, atrVal, volFactor)
	} else {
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
	// [2026-10-11 用户铁律] 杠杆动态 4~15x 按信号质量(一般~10, 高确定15, 弱信号4);
	//   止损=回测最优几何(12×ATR封顶8%)雷打不动 —— 强平距放不下宽止损时由保证金层兜
	//   (MarginTopUp 加保证金/降杠杆, 见 trade/sl_margin.go), 杠杆档不参与止损收窄。
	//   确定性映射: score 0.5→4x, score 1.0→15x, 线性。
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
	lever := 4.0 + 11.0*conviction // 4~15
	lever *= balFactor * posFactor * volFactor
	// 杠杆优先级: 质量档(4~15)×动态因子, 硬顶15。
	const maxLeverHard = 15.0 // [2026-10-11 用户] 杠杆4-15动态, 硬顶15
	//   [2026-10-24 复核] 不要再手动压这个值: 宽止损放不下强平距时,
	//   引擎自己会走 EnsureStopMargin(AddPositionMargin 加保证金 → 失败则 SetLeverage 降杠杆),
	//   且 executor.go 明文「止损不许非强平原因收窄」。开仓前 openLeverageCap 已按
	//   levMax = 100/(slPct/0.85 + 300×mmr) 自适应(SL18%→约3x, SL2%→8x+), 硬改上限只会误伤窄止损单。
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

// perTradeRiskGate 单笔最大账户风险检查(美元最坏亏损不超总权益的 MAX_RISK_PCT)。
// 整块提取自 scanCycle 以便直接单测 —— 测试必须调本函数, 禁止在测试里复刻副本(假证)。
// 返回 (缩仓后张数, 是否放行): allow=false 时调用方必须跳过该候选, 绝不硬开。
//
// [P1 修复 2026-10-11] 数据不全不开仓: ctVal<=0 或 slPct<=0(数据缺失) → 拒开(allow=false)。
//   旧实现 `if ctVal > 0 && c.sig.SLPct > 0` 数据缺失时整段单笔风险检查(MAX_RISK_PCT 上限
//   + riskCutSize 缩仓)被静默跳过 → 无单笔风险上限裸开仓(fail-safe 反向,「缺失当安全」)。
//
// 历史口径演进(自 scanCycle 原注释保留):
//   ZBT实例: $8.42名义×6.1%SL=$0.51亏=7.3%账户 → 降到$0.35亏=5%账户
//   【2026-09-11 推翻该修复: 它是错的】止损时亏的是名义xSL%(价格反向走SL%), 保证金xSL%
//   只在1x杠杆成立——旧代码低估真实风险=杠杆倍数(7~13x)。实例 CNPY: 保证金$1.67x6%=$0.10
//   过门(阈值$0.27), 名义$11.70x6%=$0.70=权益13%, 实亏-0.715 完全吻合。
//   正确: 美元风险=最坏亏损口径(见下), 杠杆已扣。
//   [2026-10-11 风险口径修正] 最坏亏损按【收窄后最终止损×穿仓系数】计:
//   旧口径拿收窄前 SLPct(=8%) 砍仓, 而真止损在 OpenPosition 才被强平钳收到
//   2.6%~6.9% → 风险预算只用掉 31%(MAGIC 10-11 实证 $4.2/$13.4)。现口径: 最坏亏损
//   (含 RISK_SLIP_K 穿仓)恒 ≤ MAX_RISK_PCT×权益; 本块只砍不加, 预算配仓
//   (dynamicMargin→size)是结构上的硬顶, 除法放大在结构上不存在。
//   [2026-09-14] 硬编码 0.05 → 可配置 MAX_RISK_PCT(config.json risk 段), <=0 回落 0.05:
//   否则 maxDollarRisk=0 会让 `maxDollarRisk > 0` 判断直接跳过缩减 → 完全没有单笔风险上限
//   (静默失效, 危险)。
func (e *Engine) perTradeRiskGate(symbol string, slPct, price float64, lever int, size, dynamicMargin, totalEquity, minNotional float64) (float64, bool) {
	ctVal := e.ctValOf(symbol)
	if ctVal <= 0 || slPct <= 0 {
		e.addLog(fmt.Sprintf("[跳过] %s 数据不全不开仓: ctVal=%.4g SLPct=%.4g%% (单笔风险闸输入缺失, 拒开)", symbol, ctVal, slPct))
		logError("risk", "[风险闸] %s 数据不全不开仓: ctVal=%.4g SLPct=%.4g%%", symbol, ctVal, slPct)
		return size, false
	}
	effLev, finalSL := e.executor.PreviewFinalSL(symbol, lever, slPct, size)
	sizeAtFill := size
	if effLev > 0 && effLev != lever {
		sizeAtFill = size * float64(effLev) / float64(lever) // 与 OpenPosition 杠杆封顶等比换算同款(保证金不变)
	}
	slipK := envFloat("RISK_SLIP_K", 1.5)
	if slipK < 1 {
		slipK = 1.5
	}
	perUnitRisk := price * ctVal * finalSL / 100 * slipK // 每张最坏美元亏损(含穿仓)
	notionalRiskReal := sizeAtFill * perUnitRisk
	maxRiskPct := envFloat("MAX_RISK_PCT", 0.05)
	if maxRiskPct <= 0 {
		maxRiskPct = 0.05
	}
	maxDollarRisk := totalEquity * maxRiskPct
	if notionalRiskReal > maxDollarRisk && maxDollarRisk > 0 {
		// 缩减size使最坏亏损降到阈值内(风险对 size 线性, 杠杆封顶等比换算不改变比例)
		riskScale := maxDollarRisk / notionalRiskReal
		lotSz := e.lotSzOf(symbol)
		origSize := size
		size = riskCutSize(size, perUnitRisk, maxDollarRisk, lotSz)
		// [P0-1] 禁止抬到 lotSz 硬开：低于 minSz 直接跳过
		if minSz := e.minSzOf(symbol); size < minSz {
			e.addLog(fmt.Sprintf("[跳过] %s 风险缩仓后 %g < minSz %g", symbol, size, minSz))
			return size, false
		}
		// [P2 修复] 风险缩仓后复查 min_notional: 缩后名义可能跌破$5下限,
		//   手续费覆盖不了 → 与上方 min_notional 检查同口径走拒单分支, 不硬开。
		if notionalAfter := size * price * e.ctValOf(symbol); notionalAfter < minNotional {
			e.addLog(fmt.Sprintf("[跳过] %s 风险缩仓后名义$%.0f < 下限$%.0f, 跳过（碎片化保护）",
				symbol, notionalAfter, minNotional))
			return size, false
		}
		e.addLog(fmt.Sprintf("[风险限额] %s 最坏风险$%.2f(止损%.2f%%×穿仓%.1f)>阈值$%.2f(%.0f%%账户), 缩减%.0f%% %g→%g张",
			symbol, notionalRiskReal, finalSL, slipK, maxDollarRisk, maxRiskPct*100, riskScale*100, origSize, size))
	} else {
		e.addLog(fmt.Sprintf("[风险限额] %s 通过 最坏风险$%.2f ≤ 阈值$%.2f (止损%.2f%%×穿仓%.1f, 保证金$%.2f)",
			symbol, notionalRiskReal, maxDollarRisk, finalSL, slipK, dynamicMargin))
	}
	// [2026-10-22 ④] 单笔名义硬顶 = 权益 × MAX_NOTIONAL_X_EQUITY (默认 1.0; <=0 关闭)。
	// 依据(2年×419币×三种穿仓口径扫描): k=1.0 对多腿 ±2pp/2年、空腿 -1%/年 ≈ 零成本保险;
	// k<=0.8 多腿 -20%(=全面降仓, 用户明确反对) → 默认 1.0, 严禁下调到 0.8 以下。
	// 触发面: 仅 SL<8%(≈ATR<0.5%) 的低波动币 —— 风险闸按"等风险"配仓把它们名义放到 1.67~4 倍权益;
	//         SL>=8% 的币名义恰好 <=1.0 倍 → 零影响。削是等比缩张, 不拒单(除非跌破 minSz/min_notional)。
	if capX := envFloat("MAX_NOTIONAL_X_EQUITY", 1.0); capX > 0 && totalEquity > 0 && price > 0 {
		fillSize := size
		if effLev > 0 && effLev != lever {
			fillSize = size * float64(effLev) / float64(lever) // 与上方 sizeAtFill 同口径(杠杆封顶换算)
		}
		if notional := fillSize * price * ctVal; notional > totalEquity*capX {
			lotSz := e.lotSzOf(symbol)
			origSize := size
			size = alignOrderSize(size*(totalEquity*capX)/notional, lotSz)
			// fail-closed: 削到低于 minSz / 跌破 min_notional 一律拒开(不硬开碎片单)
			if minSz := e.minSzOf(symbol); size < minSz {
				e.addLog(fmt.Sprintf("[跳过] %s 名义硬顶削后 %g < minSz %g", symbol, size, minSz))
				return size, false
			}
			if na := size * price * ctVal; na < minNotional {
				e.addLog(fmt.Sprintf("[跳过] %s 名义硬顶削后名义$%.0f < 下限$%.0f, 跳过（碎片化保护）", symbol, na, minNotional))
				return size, false
			}
			e.addLog(fmt.Sprintf("[名义硬顶] %s 名义$%.0f(权益×%.2f)>上限$%.0f(权益×%.2f), 缩减 %g→%g张",
				symbol, notional, notional/totalEquity, totalEquity*capX, capX, origSize, size))
		}
	}
	return size, true
}

// ensureInstrumentsCache 确保合约规格缓存已加载(懒加载, 1 小时有效)。
//
// [2026-11-24 抽取] 原逻辑内联在 calcPositionSizeFixed 里 —— 而 sizing 只在真正要开仓时跑,
// 实盘满仓时 Phase2 在 remainingSlots<=0 处直接 return, 永远走不到 → 缓存永不预热 →
// ctValOf/lotSzOf 全返回 0 → 并行影子算不出张数(实测 14:42 ROK ctVal=0 被跳过,
// 且重启后 5 分钟都没有 [合约缓存] 行)。抽成独立方法供两处调用。
func (e *Engine) ensureInstrumentsCache() {
	e._warmupCacheMu.RLock()
	cacheValid := e._instrumentsCache != nil && time.Now().Unix()-e._instrumentsCacheTs <= 3600
	e._warmupCacheMu.RUnlock()
	if cacheValid {
		return
	}
	e._warmupCacheMu.Lock()
	defer e._warmupCacheMu.Unlock()
	if e._instrumentsCache != nil && time.Now().Unix()-e._instrumentsCacheTs <= 3600 {
		return
	}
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

// calcPositionSizeFixed 用预计算的固定保证金计算仓位大小（Phase 2均分保证金用）
func (e *Engine) calcPositionSizeFixed(symbol string, price float64, leverage int, strength float64, fixedMargin float64) float64 {
	// 获取合约面值(缓存，加锁防并发竞争)——和calcPositionSize同样的填充逻辑
	e.ensureInstrumentsCache()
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
	// [2026-10-28 P1 修复 · 影子权益同源] 观察模式下本函数的名额封顶必须与 scanCycle 同源。
	//
	//	事故(06:00:24 DATA): dynamicMargin 按影子权益 $961.42 算出 $399.59, 但这里用真实
	//	账户权益 $148.96 封顶 → size 从 1138 张砍到 403 张(名义 $566), 实际敞口 0.59x 而设计
	//	0.90x; 又因名义 $566 < 名义硬顶 $865, 连 [名义硬顶] 都不打, 全程无任何异常日志。
	//	影子的收益率因此被系统性低估 26%, 且总杠杆刹车按虚高保证金提前触发(4 床只能开 2 床)。
	//	修法: 与 engine_scan.go 里 totalEquity 的影子覆盖逐字一致(getTotalEq 恒为真账户)。
	if trade.IsObserveOnly() {
		if seq := e.executor.ShadowEquityOr(totalEq); seq > 0 {
			totalEq = seq
		}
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
	pinPauseCycles    = 3         // 每次授予暂停几个检查周期
	pinMaxGrants      = 3         // 单仓累计授予上限，防连续急变把计数器反复续期
	pinMinStopDistPct = 1.0       // 距止损线不足此比例时不再授予（ACH 当时只差 0.34%）
	pinSpikePct       = ScoreBase // 急变判定：与上一次报价相差超过此比例
)

// pinGrantable 判断是否该授予插针保护。price 为当前报价。
