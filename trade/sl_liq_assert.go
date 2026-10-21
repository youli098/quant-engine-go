package trade

// sl_liq_assert.go — [P0-2] SL 必须在强平价内侧的两道防线
//
// 事故背景(ONE 强平): 估算强平距 6.11%, 交易所实际 5.52%, SL 挂在 5.81%
// (强平线外侧) → 价格先碰强平价 → 市价强平 + 罚款 1.73U, 本地/OCO 止损一单未成交。
// 根因: liqDist = (1/杠杆 − mmr)×100 是估算, 与交易所实际强平价有偏差
// (mmr 档位/强平手续费、标记价vs最新价漂移、资金费扣减都会推近强平价)。
//
// 防线①(估算侧, 开仓链路): 保守强平距 liqDistCons = liqDist − buffer,
//   buffer = max(2×mmr, 0.15×liqDist), SL 距离必须 ≤ 0.85×liqDistCons,
//   越界收紧到该上限并 logWarn("[SL收紧]")。见 clampSLConservative。
// 防线②(事后校验): SyncFromOKX 恢复仓位 / placeOCO·PlaceOCOWithPrice 挂 OCO 时
//   拿到 OKX 实际强平价(liqPx)后, 若 SL 距强平价不足强平距的 15%, 立即收紧 SL
//   (必要时换挂 OCO) 并 logWarn("[SL越界]")。见 tightenSLToActualLiqPx。
//
// 两条防线都在 clampSLToLiquidation 之上【只收紧、绝不放宽】:
//   最终 SL = min(原SL, clampSLToLiquidation 结果, 防线①上限, 防线②上限)。

import (
	"math"
	"strconv"
)

// slSafetyCap 防线①纯计算: 估算保守强平距与 SL 安全上限(单位统一为百分比 %)。
//
//	liqDist     = (1/L − mmr)×100           估算强平距(%), 由调用方算好传入
//	buffer      = max(2×mmr, 0.15×liqDist)  估算误差余量(mm² 见下, mmr 为小数×100 换百分点)
//	liqDistCons = liqDist − buffer          保守强平距(%)
//	maxSL       = 0.85 × liqDistCons        SL 距离上限(%), 下限 0.2%(可挂单下限)
//
// buffer 两项各覆盖一类误差源(数学推导见函数注释末尾与修复报告):
//   - 2×mmr(百分点): liqDist = 1/L − mmr, mmr 的绝对误差 1:1 传导进 liqDist。
//     交易所强平时实际执行的维持保证金(档位 mmr + 强平手续费)可偏离查询值约 2×mmr,
//     高杠杆时 liqDist 与 mmr 同量级, 绝对误差项主导。
//   - 0.15×liqDist: 标记价/最新价漂移、资金费扣减把强平价按比例推近,
//     低杠杆时 liqDist 大、mmr 小, 比例误差项主导。
//     取 max 而非相加: 一个仓位的误差形态要么是绝对项主导(高杠杆)要么是比例项
//     主导(低杠杆), 相加会双重计数、把安全的低杠杆 SL 也白白收紧。
//
// 取大者作为 buffer 后再乘 0.85: buffer 本身只是误差上界的估计, 0.85 是对
// "buffer 可能仍低估"的第二重保险, 保证 SL 到强平价还留 ≥15%×强平距 的余量。
//
// maxSL 下限 0.2%: 与 clampSLTarget 的 minSL 一致 —— 止损必须挂得出去,
// 算出 0/负值时 OKX 会拒单(51000), 仓位反而裸奔。
//
// 数值验证(ONE 事故): L=14x, mmr≈1.03% → liqDist_est=6.11%, 实际 5.52%。
//
//	buffer = max(2.06, 0.92) = 2.06 → liqDistCons = 4.05 → maxSL = 3.44%。
//	旧逻辑 SL=0.95×6.11=5.81%(实际强平线 5.52% 外侧, 即事故形态);
//	新逻辑 SL=3.44% < 5.52%, 在实际强平价内侧留 2.08pp, 断言成立。
func slSafetyCap(liqDistPct, mmr float64) (liqDistConsPct, maxSLPct float64) {
	buf := math.Max(mmr*2*100, liqDistPct*0.15)
	liqDistConsPct = liqDistPct - buf
	maxSLPct = 0.85 * liqDistConsPct
	if maxSLPct < 0.2 {
		maxSLPct = 0.2
	}
	return liqDistConsPct, maxSLPct
}

// clampSLConservative 防线①: 在 clampSLToLiquidation 之上加严(绝不放宽)。
// SL 距离(%)必须 ≤ 0.85×保守强平距, 超出即收紧到该上限并 logWarn("[SL收紧]")。
// 位置要求: 必须在 clampSLToLiquidation 之后调用(在其结果上继续收, 不会放宽)。
// liqDist<=0 时不动(估算已崩, 由 clampSLToLiquidation 的 0.5% 兜底分支负责)。
func (e *Executor) clampSLConservative(symbol string, leverage int, slPct float64, sz float64) float64 {
	if leverage <= 0 || slPct <= 0 {
		return slPct
	}
	mmr := e.client.GetMMR(symbol, sz)
	liqDist := (1.0/float64(leverage) - mmr) * 100
	if liqDist <= 0 {
		return slPct
	}
	liqDistCons, maxSL := slSafetyCap(liqDist, mmr)
	if slPct <= maxSL {
		return slPct
	}
	logWarn("executor", "[SL收紧] %s %dx 估算强平距%.2f%%(mmr=%.2f%%) buffer=%.2f%% → 保守强平距%.2f%%, "+
		"SL %.2f%% 超上限 %.2f%%(=0.85×保守强平距), 收紧SL→%.2f%%",
		symbol, leverage, liqDist, mmr*100, liqDist-liqDistCons, liqDistCons, slPct, maxSL, maxSL)
	return maxSL
}

// previewFinalSLFrom 纯计算: 复算 OpenPosition 的止损收窄链终值(杠杆封顶 → clampSLTarget
// → slSafetyCap 防线①), 返回 (生效杠杆, 最终SL%)。供开仓前风险配仓用——必须与
// OpenPosition 实际落单口径逐位一致(单测对拍 clampSLTarget/slSafetyCap 组合)。
//
// 与实仓链的对应关系:
//   - 杠杆封顶: [2026-10-12] 实仓改用实际SL距离 levMax = int(100/(slPct/0.85 + 300×mmr))
//     (executor.openLeverageCap); 本预演保守沿用 2% 地板口径 levMax = int(100/(slFloorPct/0.85 + 300×mmr)) ——
//     地板口径封顶更宽(生效杠杆更高=强平距更窄), 预演只会多要保证金不会少要, 且实仓封顶更低
//     (强平更远), 预演放行的止损在实仓一定放得下。方向安全, 不追平公式。
//   - 第一段:   min(slPct, 0.95×liqDist)            (= clampSLTarget, 其 minSL 抬升分支恒不触发)
//   - 第二段:   min(·, max(0.2, 0.85×保守强平距))     (= clampSLConservative → slSafetyCap)
//   - liqDist<=0: 实仓返回 0.5 (clampSLToLiquidation 兜底), 这里同值
//
// mmr<=0(查不到): 实仓跳过杠杆封顶并按 mmr=0 走钳制, 这里逐位同款。
func previewFinalSLFrom(mmr float64, leverage int, slPct float64) (int, float64) {
	if leverage <= 0 || slPct <= 0 {
		return leverage, slPct
	}
	effLev := leverage
	if mmr > 0 {
		if levMax := int(100.0 / (slFloorPct/0.85 + 300.0*mmr)); levMax >= 1 && effLev > levMax {
			effLev = levMax
		}
	}
	liqDist := (1.0/float64(effLev) - mmr) * 100
	if liqDist <= 0 {
		return effLev, 0.5
	}
	out := slPct
	if t := liqDist * 0.95; t < out { // clampSLTarget 等价: min(slPct, 0.95×liqDist)
		out = t
	}
	_, maxSL := slSafetyCap(liqDist, mmr)
	if out > maxSL {
		out = maxSL
	}
	return effLev, out
}

// PreviewFinalSL [2026-10-11 用户铁律] 止损=回测目标值, 永不收窄 —— 返回 (杠杆, slPct 原值)。
// 旧钳链(previewFinalSLFrom)保留为验证数学(RequiredMarginRate/StopFitsAt 反解用),
// 不再用于收窄止损; 强平距放不下由 EnsureStopMargin 加保证金/降杠杆解决。
func (e *Executor) PreviewFinalSL(symbol string, leverage int, slPct float64, sz float64) (int, float64) {
	_ = symbol
	_ = sz
	return leverage, slPct
}

// tightenSLToActualLiqPx 防线②纯计算: 用交易所实际强平价复核 SL。
//
// 输入: direction buy/sell; ref=入场价(锚); liqPx=OKX 实际强平价(liqPx); sl=现 SL 价。
// 判据: SL 到强平价的距离 < 15%×强平距 → 越界, 收紧 SL 到 0.85×强平距(以 ref 为锚)。
// 返回: (收紧后的SL, 是否越界)。未越界/数据非法时原样返回 sl, false。
//
// 符号处理(sell 方向尤其注意):
//
//	buy: 强平价在 ref 下方, SL 也在下方。liqDist=(ref−liqPx)/ref×100,
//	     slToLiq=(sl−liqPx)/ref×100, 越界 ⟺ slToLiq < 0.15×liqDist,
//	     新 SL = ref×(1 − 0.85×liqDist/100) (比旧 SL 更高=更紧)。
//	sell: 强平价在 ref 上方, SL 也在上方。liqDist=(liqPx−ref)/ref×100,
//	     slToLiq=(liqPx−sl)/ref×100, 越界 ⟺ slToLiq < 0.15×liqDist,
//	     新 SL = ref×(1 + 0.85×liqDist/100) (比旧 SL 更低=更紧)。
//
// 强平价出现在持仓有利侧(liqPx>=ref 做多 / <=ref 做空)属数据异常, 不动。
//
// 单调性: 越界 ⟺ slPct > 0.85×liqDist(价格距离口径), 故新 SL 必比旧 SL 更靠近
// 入场价 —— 只收紧, 永不放宽。
func tightenSLToActualLiqPx(direction string, ref, liqPx, sl float64) (float64, bool) {
	if ref <= 0 || liqPx <= 0 || sl <= 0 {
		return sl, false
	}
	if direction == "buy" {
		if liqPx >= ref {
			return sl, false
		}
		liqDist := (ref - liqPx) / ref * 100
		if slToLiq := (sl - liqPx) / ref * 100; slToLiq >= 0.15*liqDist {
			return sl, false
		}
		newSL := ref * (1 - 0.85*liqDist/100)
		if newSL <= sl+1e-9*ref {
			// 浮点边界: 收紧没有实际空间(已在 0.85×强平距 上), 不动, 防止每轮同步重复换 OCO
			return sl, false
		}
		return newSL, true
	}
	// sell: 空单 SL 与强平价都在入场价上方
	if liqPx <= ref {
		return sl, false
	}
	liqDist := (liqPx - ref) / ref * 100
	if slToLiq := (liqPx - sl) / ref * 100; slToLiq >= 0.15*liqDist {
		return sl, false
	}
	newSL := ref * (1 + 0.85*liqDist/100)
	if newSL >= sl-1e-9*ref {
		return sl, false
	}
	return newSL, true
}

// tightenSLToExchangeLiqPx 防线②(挂 OCO 前): 查 OKX 实际强平价并复核 SL。
// 查到 liqPx 且越界 → 收紧 SL 并 logWarn("[SL越界]"), 同步修正本地记录的 StopLoss
// (记录值与实际挂单价保持一致, 否则下次 SyncFromOKX 复核会重复触发换 OCO)。
// 查询失败只 logWarn("[SL校验]"), 返回原 SL —— 防线②是尽力而为的加严, 不阻断挂单。
func (e *Executor) tightenSLToExchangeLiqPx(symbol, direction string, ref, sl float64) float64 {
	ops, err := e.client.GetPositions("SWAP")
	if err != nil {
		logWarn("executor", "[SL校验] %s 查OKX实际强平价失败, 事后校验本轮跳过(不阻断挂OCO): %v", symbol, err)
		return sl
	}
	for _, op := range ops {
		if op.Symbol != symbol {
			continue
		}
		if op.LiquidPrice <= 0 {
			// 净持仓/全仓模式下 OKX 偶发不回 liqPx, 没有 ground truth 不硬判
			return sl
		}
		liqDist := math.Abs(op.LiquidPrice-ref) / ref * 100
		if newSL, bad := tightenSLToActualLiqPx(direction, ref, op.LiquidPrice, sl); bad {
			logWarn("executor", "[SL越界] %s %s SL=%s 距实际强平价%s 不足强平距15%%(强平距%.2f%%, 锚=%s), 收紧SL→%s",
				symbol, direction, formatPrice(sl), formatPrice(op.LiquidPrice), liqDist, formatPrice(ref), formatPrice(newSL))
			// 本地记录同步收紧(仅当记录的就是这档 SL 时), 防下次复核重复换 OCO
			e.mu.Lock()
			if p := e.positions[symbol]; p != nil && p.StopLoss == sl {
				p.StopLoss = newSL
			}
			e.mu.Unlock()
			sl = newSL
		}
		return sl
	}
	return sl
}

// retightenSLAgainstLiq 防线②(已有持仓, SyncFromOKX 恢复路径):
// 本地 SL 对照 OKX 实际强平价复核, 越界则撤旧 OCO、按收紧后的 SL 换挂新 OCO,
// logWarn("[SL越界]")。在 goroutine 里跑(含网络往返), 调用方不要持锁调用。
// 换挂失败标 NeedsStopGuard 交看门狗兜底; 全程身份校验(pos 指针), 不盲写易主仓位。
//
// 交易所真相优先: 若 OKX 上已挂的 OCO 其实合规(开仓链路的防线②已收紧过、只是本地
// 记录偏宽), 只纠正本地记录, 不做撤单/换挂 —— 避免每轮同步都无谓换 OCO。
func (e *Executor) retightenSLAgainstLiq(sym string, pos *Position, liqPx float64) {
	// [P2 retighten单飞去重] 同 symbol 的收紧不重叠: 上一轮还在撤单/换挂时本轮直接跳过,
	// 防两轮并发互相撤掉对方刚挂的新单/重复换 OCO(每次 SyncFromOKX 都可能起一轮)。
	// 跳过是安全的: 越界状态还在, 下一轮会再判再收。
	if !e.tryBeginRetighten(sym) {
		logInfo("executor", "[SL越界] %s 上一轮收紧仍在进行, 本轮跳过(单飞去重)", sym)
		return
	}
	defer e.endRetighten(sym)
	e.mu.RLock()
	cur, ok := e.positions[sym]
	side, ref, sl, tp, sz, algoID := "", 0.0, 0.0, 0.0, 0.0, ""
	if ok && cur == pos {
		side, ref, sl, tp, sz, algoID = pos.Side, pos.EntryPrice, pos.StopLoss, pos.TakeProfit, pos.Size, pos.AlgoID
	}
	e.mu.RUnlock()
	if !ok || cur != pos || ref <= 0 || sl <= 0 {
		return
	}
	// 交易所实际挂的 SL(slTriggerPx)才是真实保护线, 优先以它为基准
	algoSl := 0.0
	if algos, aerr := e.client.GetPendingProtectAlgos(sym); aerr == nil {
		for _, a := range algos {
			if v, ok2 := a["slTriggerPx"].(string); ok2 {
				if px, perr := strconv.ParseFloat(v, 64); perr == nil && px > 0 {
					algoSl = px
					break
				}
			}
		}
	} else {
		logWarn("executor", "[SL越界] %s 查已有保护单失败(%v), 按本地SL继续复核", sym, aerr)
	}
	if algoSl > 0 {
		if _, bad := tightenSLToActualLiqPx(side, ref, liqPx, algoSl); !bad {
			// 实际挂的 SL 合规, 仅本地记录偏宽 → 纠正记录即可, 不换 OCO
			e.mu.Lock()
			if cur2, ok2 := e.positions[sym]; ok2 && cur2 == pos && pos.StopLoss != algoSl {
				logInfo("executor", "[SL越界] %s 交易所已挂SL=%s 合规, 仅修正本地记录(原%s)", sym, formatPrice(algoSl), formatPrice(sl))
				pos.StopLoss = algoSl
			}
			e.mu.Unlock()
			return
		}
		sl = algoSl // 越界: 以交易所实际 SL 为基准收紧
	}
	newSL, bad := tightenSLToActualLiqPx(side, ref, liqPx, sl)
	if !bad {
		return
	}
	liqDist := math.Abs(liqPx-ref) / ref * 100
	logWarn("executor", "[SL越界] %s %s 持仓SL=%s 距实际强平价%s 不足强平距15%%(强平距%.2f%%), 立即换OCO收紧SL→%s",
		sym, side, formatPrice(sl), formatPrice(liqPx), liqDist, formatPrice(newSL))
	if algoID != "" {
		if cerr := e.client.CancelAlgos(algoID, sym); cerr != nil {
			logWarn("executor", "[SL越界] %s 撤旧OCO失败(algoId=%s): %v, 仍尝试挂新OCO(PlaceOCOWithPrice含查重)", sym, algoID, cerr)
		}
	}
	newAlgo, reused, placedTP := e.placeOCOWithPrice(sym, side, sz, newSL, tp)
	e.mu.Lock()
	if cur2, ok2 := e.positions[sym]; ok2 && cur2 == pos {
		switch {
		case newAlgo != "" && reused:
			// [P1-2b] 撤旧OCO失败后 placeOCOWithPrice 的"成功"其实是查重复用旧单:
			// 挂着的仍是旧SL, 写 newSL 就是误报已收紧(本地记录说 SL 已收, 交易所其实没有)。
			// 只回填 algoId(旧单ID=当前真实保护单), 不动 StopLoss; 越界还在, 下一轮继续收。
			pos.AlgoID = newAlgo
			logWarn("executor", "[SL越界] %s 撤旧OCO失败后复用旧单(algoId=%s), 实际SL未收窄(仍%s), 不回写新SL, 下一轮继续",
				sym, newAlgo, formatPrice(sl))
		case newAlgo != "":
			pos.AlgoID = newAlgo
			pos.StopLoss = newSL
			// [P0-2 占位TP语义] 换挂的是"本次实际挂单"的TP腿: 占位腿 placedTP=0 = 不挂止盈,
			// 本地记录必须同步存 0, 否则占位价/旧TP 冒充真实止盈(读回路径全失真)。
			pos.TakeProfit = placedTP
		default:
			// 没换成(限流/查重失败/被撤) → 标记交看门狗确认真实保护状态
			pos.NeedsStopGuard = true
			logError("executor", "[SL越界] %s 收紧OCO未挂上, 标记NeedsStopGuard交看门狗", sym)
		}
	}
	e.mu.Unlock()
}
