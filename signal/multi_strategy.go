package signal

import (
	"fmt"
	"math"
	"sync"
	"time"

	"quant-engine/okx"
)


// [2026-09-18 A4] CS universe 未就绪时的节流日志（包级，跨 evaluate 调用保持）
var (
	csGateMu      sync.Mutex
	csGateLastLog time.Time
	csGateSkip    int64
)

// vetoH4Mom 返回入场时刻的 4H 动量% (最近两根4H收盘涨跌幅).
// [2026-09-14 P0修复] 时间口径对齐。原实现用 `c4H[i].Ts <= nowMs`, 即把"正在形成中"的
//   未收盘 4H bar 也算进去 —— 该 bar 的 Close 是抓取瞬间的浮动价, 且随每次扫描漂移,
//   导致:
//     1) 与同文件 coinMom8hPct(nowMs-14400000) / longGateBlocked(nowMs-14400000) 口径不一致
//     2) 与回放器 aligned_rigid.py:218 (`ts5[i]-14400000`) 口径不一致 -> train-serve skew
//        => 9/4 记录"veto 让 PF 6.913->7.901"是正确口径下测的, 生产从未复现过
//     3) 实测 2026-09-14 06:08 事故: 5 个币 8h 动量真实 -0.69%~-6.90% (4/5 应被拦),
//        但生产一次未拦 -> 用 OKX 真实数据反手做空 +8.05% vs 实际做多 -10.39%
//   现改为 `nowMs-14400000`, 与另两处门及回放器完全一致(只用已收盘 4H bar)。
//   注: 该 bar 的 Close 在 ts+4h 时刻即为最终收盘价, 故 nowMs 落在 [ts, ts+4h) 时取前一根是正确的。
// vetoH4Mom 4H动量(单位%, 与回测 sig[13] 同口径: close[j]/close[j-2]-1, j=最后一根已收盘4H)
// 返回 (动量, ok)。ok=false 表示 4H 数据缺失/不足 —— 【调用方必须 fail-closed】。
//
// [2026-09-17 P0 修复·fail-open 事故] 原实现在数据缺失时返回 0:
//   0 会被调用方判为 "动量=0 ≤ 阈值" => VETO 静默放行。
//   实盘事故(09-17 08:33-08:38, 重启预热窗口): PUMP/RLS/OL 三个币 4H 数据未就绪,
//   VETO 被静默跳过, 3 笔本应被拦的空单(实测入场时 8h 动量 +1.34%/+2.86%/+2.61% > 阈值1.0%)
//   全部开出并亏损。铁证: 同期 DOS 动量 2.60% 被拦, OL 2.61% 放行 —— 数值几乎相同、
//   评估仅差 30 秒, 唯一区别是 4H 数据是否就绪。
//   修法: 与 coinMom8hPct 一致返回 (值, ok), 数据缺失时由调用方 fail-closed 拒绝开仓。
func vetoH4Mom(c4H []okx.Candle, nowMs int64) (float64, bool) {
	if len(c4H) < 3 {
		return 0, false
	}
	j := -1
	for i := len(c4H) - 1; i >= 0; i-- {
		if c4H[i].Ts <= nowMs-14400000 { // 4h=14400000ms, 确保已收盘(对齐其他两处门+回放器)
			j = i
			break
		}
	}
	if j < 2 {
		return 0, false
	}
	prev := c4H[j-2].Close
	if prev <= 0 {
		return 0, false
	}
	return (c4H[j].Close/prev - 1) * 100, true
}

// coinMom8hPct 个股8h动量(4h bar口径, 单位%): 最近已收盘4h bar相对前2根的涨幅
// 与重放器 aligned_rigid.py sig[13] (m) 口径一致: c4[j]/c4[j-2]-1, j=最近已收盘bar(ts<=nowMs-4h)
// 用途: 空单gate的个股暴跌绕过判断(个股自己在大跌时, 不受全市场等权指数约束)
func coinMom8hPct(c4H []okx.Candle, nowMs int64) (float64, bool) {
	if len(c4H) < 3 || nowMs <= 0 {
		return 0, false
	}
	j := -1
	for i := len(c4H) - 1; i >= 0; i-- {
		if c4H[i].Ts <= nowMs-14400000 { // 4h=14400000ms, 确保已收盘
			j = i
			break
		}
	}
	if j < 2 || c4H[j-2].Close <= 0 {
		return 0, false
	}
	return (c4H[j].Close/c4H[j-2].Close - 1) * 100, true
}

// longGateBlocked 判断当前是否处于"暴涨后的回撤中"(此时禁止开多).
// 对齐训练/回测口径: 只用已收盘4H bar(开盘ts <= nowMs-4h), 不用形成中的bar.
func longGateBlocked(c4H []okx.Candle, nowMs int64) bool {
	if LongGateR24 >= 999 || LongGateDD >= 999 || len(c4H) < 8 {
		return false
	}
	// [2026-09-08 P0修复] 4H周期自校验: 历史兜底逻辑曾把5m数据写进4H槽位(RAY事故),
	// bar间隔<1h说明不是4H数据 -> 视为未就绪, gate不做错误计算
	if len(c4H) >= 2 {
		dt := c4H[len(c4H)-1].Ts - c4H[len(c4H)-2].Ts
		if dt <= 0 || dt < 3600000 {
			return false
		}
	}
	j := -1
	for i := len(c4H) - 1; i >= 0; i-- {
		if c4H[i].Ts <= nowMs-14400000 { // 已收盘
			j = i
			break
		}
	}
	bars := int(LongGateBars)
	if j < bars || j < 6 {
		return false
	}
	c := c4H[j].Close
	base := c4H[j-bars].Close
	if base <= 0 {
		return false
	}
	r := (c/base - 1) * 100
	hh := c4H[j].High
	for k := j - 29; k <= j; k++ {
		if k >= 0 && c4H[k].High > hh {
			hh = c4H[k].High
		}
	}
	if hh <= 0 {
		return false
	}
	dd := (c/hh - 1) * 100
	return r > LongGateR24 && dd < -LongGateDD
}

// StrategyRouter 策略路由：把市场状态 + K线交给具体策略。
//
// v3重构: 移除硬编码regime过滤, 改为ML多分类决策
type StrategyRouter struct {
	engine   *Engine
	mlEngine *MLEngine
	// 等权市场指数 (2026-09-06 门控做空): 每次evaluateML喂1H增量, 空单信号查前2日累计
	marketIdx *MarketIndex
	// [2026-09-10] BTC_BEAR暂停多: 引擎每轮更新BTC regime, bear时暂停开新多单
	// 回测(最新10天窗): 微正+3.6; 起因9/10 BTC-2.12%阴跌日多头全灭(实盘STX/H等超时亏)
	BtcBearPause bool
	btcRegimeFn  func() string // 回调注入(避免signal->engine循环依赖)
	// 实时数据回调 (由engine注入)
	getRealtimeData func(symbol string) (fundingRate float64, obi float64)
	// v20特征所需的BTC收盘价序列（引擎预热时注入，提供跨币种市场上下文）
	btcCloses []float64
	// [2026-09-21 LR接线] mtf7b LR 策略引擎 (QUANT_SIGNAL=lr 时优先于 mlEngine)
	lrEngine *LREngine
	// [2026-09-24 分侧] LGB 多头引擎: 只出 buy; LR 只出 sell
	lgbLongEngine *LGBLongEngine
	// [2026-09-21 LR接线] 全池 4H 中位动量 provider (引擎聚合 419 币, 去β用)
	poolMomFn func(nowMs int64) [3]float64
}

// SetLREngine 注入 mtf7b LR 策略引擎 (main.go 启动时, QUANT_SIGNAL=lr 分支)
// LRActive 当前是否处于 LR 冠军模式 (engine 层 TRADE_HOURS 时段门跳过判断用, P1-4)
func (r *StrategyRouter) LRActive() bool { return r.lrEngine != nil }

func (r *StrategyRouter) SetLREngine(lr *LREngine) {
	r.lrEngine = lr
	logInfo("multi_strategy", "[LR路由] mtf7b LR 引擎已注入: 币数=%d", lr.pack.CoinCount())
}

// SetLGBLongEngine inject LGB long-only engine
func (r *StrategyRouter) SetLGBLongEngine(eng *LGBLongEngine) {
	r.lgbLongEngine = eng
	if eng != nil && eng.pack != nil {
		logInfo("multi_strategy", "[LGB多头] 已注入 ver=%s feat=%d thr=%.2f", eng.pack.VersionStr(), eng.pack.FeatureCount(), eng.pack.LongP())
	}
}

// LREngine 返回 LR 引擎 (监控用)
func (r *StrategyRouter) LREngineRef() *LREngine { return r.lrEngine }

// SetPoolMomProvider 注入全池中位动量 provider (engine 聚合 warmupCache)
func (r *StrategyRouter) SetPoolMomProvider(fn func(nowMs int64) [3]float64) {
	r.poolMomFn = fn
}

// SetBTCCloses 注入BTC-USDT-SWAP收盘价序列（用于v20特征的市场上下文维度）
func (r *StrategyRouter) SetBTCCloses(c []float64) {
	r.btcCloses = c
}

// NewStrategyRouter 创建策略路由器
func NewStrategyRouter(engine *Engine) *StrategyRouter {
	return &StrategyRouter{engine: engine}
}

// NewStrategyRouterML 创建带ML的策略路由器
func NewStrategyRouterML(engine *Engine, mlEngine *MLEngine) *StrategyRouter {
	r := &StrategyRouter{
		engine:    engine,
		mlEngine:  mlEngine,
		marketIdx: NewMarketIndex(),
	}
	// 打印 ML 引擎真实使用的阈值(来自 thresholds_go.json, 实际参与开仓决策)
	lt, st := mlEngine.GetThresholds()
	logInfo("multi_strategy", "[ML路由] 初始化: 模型加载=%v, 实际决策阈值 long=%.2f short=%.2f (来自thresholds_go.json, 非路由层默认值)", mlEngine != nil, lt, st)
	return r
}

// MLEngine 返回路由中的ML引擎(供前端监控/API取统计)
func (r *StrategyRouter) MLEngine() *MLEngine {
	return r.mlEngine
}

// FeedMarketIndex 独立喂等权市场指数(空单门控数据基座).
// [2026-09-16] 原先只在 evaluateML 内 Feed → 满仓/重启后 scanCycle 提前 return,
// 指数饿死 → GateValue=NaN → 空单被静默全挡。引擎侧 CS universe / 1H 缓存刷新
// 应调用本方法, 与「是否对某币做 ML 评估」解耦.
func (r *StrategyRouter) FeedMarketIndex(symbol string, c1H []okx.Candle) {
	if r == nil || r.marketIdx == nil {
		return
	}
	r.marketIdx.Feed(symbol, c1H)
}

// MarketIndexDebug 供日志/前端: 当前指数覆盖状态.
func (r *StrategyRouter) MarketIndexDebug() string {
	if r == nil || r.marketIdx == nil {
		return "nil"
	}
	return r.marketIdx.DebugStats()
}

// MarketIndexGate 当前空单门控值(供日志).
func (r *StrategyRouter) MarketIndexGate(nowMs int64) GateDetail {
	if r == nil || r.marketIdx == nil {
		return GateDetail{Value: math.NaN()}
	}
	return r.marketIdx.GateValueDetail(nowMs)
}

// Evaluate 生成信号。
// v3: 走ML多分类决策, 不再是硬编码的MR
func (r *StrategyRouter) Evaluate(
	regime, symbol string,
	currentPrice float64,
	extra ...[]okx.Candle,
) *Signal {
	if len(extra) < 1 || len(extra[0]) == 0 {
		return nil
	}

	// === LR路径 (2026-09-21 mtf7b 落地: 优先于 ML, 全新特征体系互不兼容) ===
	if r.lrEngine != nil {
		// extra[0]=5m, extra[1]=1H, extra[3]=4H
		// [2026-09-24 分侧铁律] LR 只空, LGB 只多; 同币同时命中则弃单.
		c1Hlr := []okx.Candle{}
		c4Hlr := []okx.Candle{}
		if len(extra) > 1 {
			c1Hlr = extra[1]
		}
		if len(extra) > 3 {
			c4Hlr = extra[3]
		}
		shortSig := r.EvaluateLR(symbol, currentPrice, extra[0], c4Hlr)
		longSig := r.EvaluateLGBLong(symbol, currentPrice, extra[0], c1Hlr, c4Hlr)
		if shortSig != nil && longSig != nil {
			return nil
		}
		if shortSig != nil {
			return shortSig
		}
		return longSig
	}

	// === ML路径 ===
	if r.mlEngine != nil {
		// extra[0]=5m, extra[1]=1H, extra[2]=15m, extra[3]=4H (引擎传入)
		c1H := []okx.Candle{}
		c4H := []okx.Candle{}
		if len(extra) > 1 {
			c1H = extra[1]
		}
		if len(extra) > 3 {
			c4H = extra[3]
		}
		return r.evaluateML(regime, symbol, currentPrice, extra[0], c1H, c4H)
	}

	// === 兜底: 旧MR路径(ML未加载时) ===
	return r.engine.EvaluateStrategy(symbol, extra[0], "MR")
}

// evaluateML ML决策路径
func (r *StrategyRouter) evaluateML(regime, symbol string, currentPrice float64, candles, c1H, c4H []okx.Candle) *Signal {
	n := len(candles)
	if n < 80 {
		return nil
	}

	// [2026-09-06] 喂等权市场指数: 幂等, 每币每小时只留最新一小时收益
	if len(c1H) > 1 {
		r.marketIdx.Feed(symbol, c1H)
	}

	// dropLast: 剔除最后一根未收盘bar
	// [2026-09-13 修复·重要] 原实现无条件丢弃最后一根(candles[:n-1]), 前提是"最后一根一定未收盘"。
	//   但K线缓存每约4~7分钟才刷新一次(cycle%120), 缓存滞后时最后一根本身已收盘 ->
	//   丢掉它会让信号基于【更老一根bar】。实盘实测: 2026-09-12 04:47 引擎的 LA 信号
	//   实际用的是 04:35 的bar(滞后12分钟) —— 训练语义是"信号时刻的最新已收盘bar",
	//   两端错位 = 时间维度的训练-服务偏斜, 实测 conf 因此系统性偏差 ~5pp、信号量差 2~4 倍。
	//   改为按时间判断: 只剔除 ts+barMs > now 的未收盘bar。
	const barMs5m = 300000
	evalCandles := candles
	if n > 0 && candles[n-1].Ts+barMs5m > time.Now().UnixMilli() {
		evalCandles = candles[:n-1]
	}
	if len(evalCandles) < 80 {
		return nil
	}

	// 1. 特征提取: 按模型特征数分发
	//    34维 = z1 从零特征集 (feat_zero: T5/M5/V5/F5/H1/H4/CS/CTX/FUND, 见 ml_feature_zero.go)
	//    46维 = 旧 mom46 体系 (feat41)
	var featSlice []float64
	var atrPct float64
	var devEma20 float64
	if r.mlEngine.FeatureCount() == ZeroFeatureCount {
		// [2026-09-18 A4] 截面表未就绪时禁止开新仓。
		// 训练端 init_cross 始终基于 CACHE_1H 全池；实盘若 CS 表空/过小，
		// CS/CTX 会退化成与训练分布不一致的填值，模型输出不可用。
		// 缺席币 CS=0 与训练一致后，仅「表未就绪」需要硬闸。
		if st := CSUniverseSnapshot(evalCandles[len(evalCandles)-1].Ts); !st.Ready {
			csGateMu.Lock()
			now := time.Now()
			if now.Sub(csGateLastLog) > 2*time.Minute {
				csGateLastLog = now
				csGateSkip++
				logInfo("multi_strategy", "[A4-CS闸] universe未就绪(n=%d<%d)，跳过 %s 开仓评估（累计跳过%d）",
					st.UniverseN, csReadyMinUniverse, symbol, csGateSkip)
			}
			csGateMu.Unlock()
			return nil
		}
		zf := ExtractMLFeaturesZero(evalCandles, c1H, c4H, symbol)
		if zf == nil {
			return nil
		}
		featSlice = zf.ToSlice()
		// [2026-09-08 TAKER落地] TAKER_EXTRA=1: 追加taker拥挤度2列(z=34, delta=35) -> 36维
		// 模型须为36维训练版(model_v6ab_full_b36); 34维模型忽略索引>=34, 向后兼容
		if TakerExtraEnabled() {
			if z, d := GetTakerStore().ZDelta(symbol); true {
				featSlice = append(featSlice, z, d)
			}
		}
		atrPct = zf[12]   // V5.atr_pct
		devEma20 = zf[5]  // T5.ema20_dev
	} else {
		feat := ExtractMLFeatures(evalCandles, 0, 0, c1H, c4H)
		if feat == nil {
			return nil
		}
		featSlice = feat.ToSlice()
		atrPct = feat[6]
		devEma20 = feat[0]
	}

	// 2. ML推理 (使用per-coin自适应阈值)
	// [2026-09-11 SG-P1-7修复] atrPct<=0(坏数据)不拒绝会让SL/TP落地板1.5%/2.0%
	if atrPct <= 0 {
		return nil
	}
	direction, confidence := r.mlEngine.ShouldTradeWithSymbol(symbol, featSlice, atrPct)
	if direction == "" && !r.mlEngine.IsRegression() {
		return nil
	}

	// 回归模型特殊处理
	if r.mlEngine.IsRegression() {
		probs := r.mlEngine.Predict(featSlice)
		predReturn := probs[0] // 正=做多, 负=做空
		absPred := predReturn
		if absPred < 0 {
			absPred = -absPred
		}
		if absPred < 0.15 {
			return nil
		} // 阈值过滤
		if predReturn > 0 {
			direction = "buy"
		} else {
			direction = "sell"
		}
		confidence = absPred / 100 // 归一化置信度
	}

	// [2.5] 4H动量 veto (逆势开仓硬过滤, 见 signal.go VetoH4MomPct 说明)
	// 模型给出方向后、构造信号前拦截: 4H已涨超阈值不开空, 4H已跌超阈值不开多.
	// 默认 VetoH4MomPct=0 → 完全关闭, 行为与改动前一致.
	if VetoH4MomPct > 0 && direction != "" {
		// [2026-09-17 P0 fail-closed] 4H 数据缺失/未就绪(重启预热窗口/新币/拉取失败)时
		// 必须拒绝开仓, 而不是像旧实现那样把动量当 0 放行(见 vetoH4Mom 注释的事故记录)。
		mom, ok := vetoH4Mom(c4H, time.Now().UnixMilli())
		if !ok {
			if GateLogVerbose || GateLogAudit {
				logInfo("multi_strategy", "[VETO] %s 拦截 %s: 4H数据不可用(预热未完成/数据缺失) → fail-closed",
					symbol, direction)
			}
			return nil
		}
		if (direction == "sell" && mom > VetoH4MomPct) || (direction == "buy" && mom < -VetoH4MomPct) {
			if GateLogVerbose || GateLogAudit {
				logInfo("multi_strategy", "[VETO] %s 拦截 %s: 入场4H动量 %.2f%% (阈值 ±%.2f%%)",
					symbol, direction, mom, VetoH4MomPct)
			}
			return nil
		}
	}

	// [2.55] 异常度门槛 (2026-09-10): 多头 |dev|/ATR% < MinDevAtr 不开仓
	// TOPN=3口径双窗回测: 最新窗+13.4/08-19窗+4.8; 砍贴均线低质量信号(SAHARA0.31/STX0.71/H0.52)
	if MinDevAtr > 0 && direction == "buy" {
		nd := math.Abs(devEma20) / math.Max(atrPct, 1e-9)
		if nd < MinDevAtr {
			if GateLogVerbose || GateLogAudit {
				logInfo("multi_strategy", "[DEV-GATE] %s 丢弃做多: 异常度 %.2f < %.2f (dev=%.2f%% atr=%.2f%%)",
					symbol, nd, MinDevAtr, devEma20, atrPct)
			}
			return nil
		}
	}
	// [2.56] BTC_BEAR暂停多 (2026-09-10): 大盘bear regime(ema20<ema50)时不开新多单
	// 起因: 9/10 BTC-2.12%阴跌日多头全灭(实盘STX/H超时亏), 系统纯亏日; 回测微正无负
	if BtcBearPause && direction == "buy" && r.btcRegimeFn != nil {
		if r.btcRegimeFn() == "trend_down" {
			if GateLogVerbose || GateLogAudit {
				logInfo("multi_strategy", "[BTC-BEAR] %s 丢弃做多: 大盘bear regime暂停开新多", symbol)
			}
			return nil
		}
	}

	// [2.6] 做空门控 (2026-09-06): 空头在震荡市持续磨损, 仅在市场真跌时放行.
	// [2026-09-08] 多头gate: 暴涨后回撤中不放行多单(双窗回测验证为正)
	if direction == "buy" && !r.mlEngine.IsRegression() {
		nowMs := int64(0)
		if len(candles) > 0 {
			nowMs = candles[len(candles)-1].Ts
		}
		if nowMs > 0 && longGateBlocked(c4H, nowMs) {
			if GateLogVerbose || GateLogAudit {
				logInfo("multi_strategy", "[LONG-GATE] %s 丢弃做多: 处于暴涨后回撤中(阈值 涨>%.0f%% 且 回撤>%.0f%%, %d根4H)",
					symbol, LongGateR24, LongGateDD, int(LongGateBars))
			}
			return nil
		}
	}

	// 依据见 signal.go ShortRegimePct 注释. ALLOW_SHORT=false 仍可彻底禁空.
	if direction == "sell" {
		if !ShortEnabled {
			logInfo("multi_strategy", "[SIDE] %s 丢弃做空信号 (只多模式)", symbol)
			return nil
		}
		if ShortRegimePct < 0 {
			gd := r.marketIdx.GateValueDetail(time.Now().UnixMilli())
			blocked := math.IsNaN(gd.Value) || gd.Value >= ShortRegimePct
			// [2026-09-09] 个股暴跌绕过: 全市场没跌但个股8h动量<=ShortCoinMom时放行空单
			// 双窗回测: 空头138->511笔, 空头总收益+66.3->+121.3, 多头仅-3.9%, 合计+245.3->+293.3
			// [2026-09-17 审计F2·fail-closed] 指数值 NaN(市场指数未feed/无数据)时 blocked=true,
			//   但原实现 bypass 仍可用个股深跌解封 => 在【不知道大盘状态】时也能开空。
			//   修法: 指数不可知时禁止 bypass 解封 —— 大盘门保持拦截(fail-closed)。
			//   (影响面小: 需 marketIdx 无数据 且 个股8h<=ShortCoinMom 才会走到这里)
			if blocked && ShortCoinMom < 0 && !math.IsNaN(gd.Value) {
				nowMs := int64(0)
				if len(candles) > 0 {
					nowMs = candles[len(candles)-1].Ts
				}
				if mom, ok := coinMom8hPct(c4H, nowMs); ok && mom <= ShortCoinMom {
					blocked = false
					if GateLogVerbose || GateLogAudit {
						logInfo("multi_strategy", "[SIDE-GATE-BYPASS] %s 放行做空: 个股8h动量%.2f%% <= %.1f%% (大盘%s未跌)",
							symbol, mom, ShortCoinMom, gd.String())
					}
				}
			}
			if blocked {
				if GateLogVerbose || GateLogAudit {
					logInfo("multi_strategy", "[SIDE-GATE] %s 丢弃做空: 指数前2日 %s (阈值 %.2f%%)",
						symbol, gd.String(), ShortRegimePct)
				}
				return nil
			}
			if GateLogVerbose {
				logInfo("multi_strategy", "[SIDE-GATE] %s 放行做空: 指数前2日 %s (阈值 %.2f%%)",
					symbol, gd.String(), ShortRegimePct)
			}
		}
	}

	// 3. 构造信号
	sl, tp := dynamicParams(confidence, atrPct, direction)
	// [2026-09-17 审计F5] strings.Title 已废弃(deprecated, 且对 unicode 处理有已知问题), 移除依赖
	dirTitle := "Buy"
	if direction == "sell" {
		dirTitle = "Sell"
	}

	return &Signal{
		Direction: direction,
		Score:     confidence,
		Reason:    fmt.Sprintf("ML%s(conf=%.2f%% atr=%.2f%%)", dirTitle, confidence*100, atrPct),
		Price:     currentPrice,
		Symbol:    symbol,
		Deviation: devEma20,   // dev_ema20 (zero路径=f[5] ema20偏离, legacy=f[0])
		AtrPct:    atrPct,     // ATR%
		Strength:  confidence, // 仓位调整系数=ML置信度
		SLPct:     sl,
		TPPct:     tp,
		Strategy:  "ML_v6",
	}
}

// dynamicParams 根据ML置信度+ATR动态计算SL/TP/仓位
// 核心思路:
// - 高置信度+低波动 → 宽SL/TP(给空间), 大仓位
// - 低置信度+高波动 → 紧SL/TP(保护), 小仓位
// - 盈亏比始终 >= 1.5
func dynamicParams(confidence, atrPct float64, direction string) (sl, tp float64) {
	// === 仓位已由调用方根据Signal.Strength处理 ===

	// === 止损: ATR倍数根据置信度调整 (v6原逻辑) ===
	slMult := 8.0
	if confidence > 0.7 {
		slMult = 12.0
	} else if confidence > 0.55 {
		slMult = 10.0
	} else if confidence > 0.4 {
		slMult = 8.0
	} else {
		slMult = 6.0
	}

		sl = atrPct * slMult

		// SL边界 [2026-09-06 v1.63] 上限 12→6 (SLAbsCap, 依据见 signal.go 注释):
		// 90min持仓内 TP 触不到, 12% 宽SL只放大高ATR币尾部亏损(实测z1b亏75%来自单币DOS).
		if sl < 1.5 {
			sl = 1.5
		}
		if sl > SLAbsCap {
			sl = SLAbsCap
		}

	// === 止盈: 与SL联动, 盈亏比固定1.5 (对齐回测口径) ===
	// [2026-09-03 修复] 原 tp = atrPct*8.0 为固定值, 而 SL = atrPct*slMult 随置信度放大,
	//   导致 TP/SL = 8/slMult 反而随置信度升高而恶化:
	//     conf>0.7  → 8/12 = 0.67   (打平需胜率 59.9%)
	//     conf>0.55 → 8/10 = 0.80   (打平需胜率 55.6%)   ← 绝大多数单落在这档
	//     conf 0.4~0.55 → 8/8 = 1.00
	//     conf<0.4  → 8/6  = 1.33
	//   与本函数上方注释"盈亏比始终 >= 1.5"完全相反, 高置信度单拿到最差盈亏比。
	//
	//   更关键: 回测脚本 bt_engine_strict.py:47 用的是 `tp = sl*1.5`,
	//   而实盘是 `tp = atrPct*8.0` —— 口径不一致。所有参数(入场阈值/评分器gate/特征)
	//   都是在回测口径下调出来的, 实盘用另一套TP = 调参依据失效, 这是回测/实盘落差来源之一。
	//
	//   改为 tp = sl*1.5, 与回测完全一致, 同时使"盈亏比始终>=1.5"的注释成立。
	//   注意 sl 已在上方完成 [1.5,12.0] 边界裁剪, 与回测 `sl=max(1.5,min(sl,12));tp=sl*1.5` 顺序一致。
	//   实测 RECALL(conf0.6115, atr0.515%): 修复前 SL5.15%/TP4.12%=0.80 → 修复后 TP7.73%=1.5
	tp = sl * 1.5
	// [zbt60 2026-09-07] TP_ATR env: TP改为 atr*TP_ATR (对齐60min标签障碍 atr*8 的利润目标语义)
	// 回放器口径: aligned_rigid.py TP_ATR=8 (zbt60矩阵: scale0.5+atr8 = 总+131.9 vs sl*1.5 +120.3)
	// [2026-09-11] 默认 6 -> 1: 六窗复测 6/6 全胜(合计总收益 515.2 -> 641.4, +24.5%; PF 6/6 更高)
	//   原6*ATR止盈目标在112min持仓内够不到(72%单子到期被掐, 仅4%打到止盈) -> 收紧后赢单真兑现
	//   EV +0.199%->+0.270%, 胜率60.5%->62.9%; 与 HOLD_SCALE=0.75 交互已验(TP_ATR=1下0.75仍最优)
	if tpAtr := envFloat("TP_ATR", 1); tpAtr > 0 {
		tp = atrPct * tpAtr
	}
	if tp < 2.0 {
		tp = 2.0
	}
	if tp > 12.0 {
		tp = 12.0
	}

	return sl, tp
}

// GetActiveStrategy 当前生效的策略名
func (r *StrategyRouter) GetActiveStrategy(regime string) string {
	if r.mlEngine != nil {
		return "ML v3 多分类入场"
	}
	return "趋势跟随 5m+15m"
}

// GetRegimeStats 各市场状态下的开仓方向
func (r *StrategyRouter) GetRegimeStats() string {
	if r.mlEngine != nil {
		lt, st := r.mlEngine.GetThresholds()
		return fmt.Sprintf("ML多分类(LONG/SHORT/HOLD): 实际决策阈值 long=%.2f short=%.2f", lt, st)
	}
	return "1H EMA 趋势跟随:[金叉做多, 死叉做空]"
}

// GetRealtimeData 获取实时数据回调
func (r *StrategyRouter) GetRealtimeData(symbol string) (float64, float64) {
	if r.getRealtimeData != nil {
		return r.getRealtimeData(symbol)
	}
	return 0, 0
}

// SetRealtimeDataProvider 设置实时数据回调
func (r *StrategyRouter) SetRealtimeDataProvider(fn func(string) (float64, float64)) {
	r.getRealtimeData = fn
}

// SetBtcRegimeProvider 注入BTC regime查询回调 (2026-09-10 BTC_BEAR暂停多用)
func (r *StrategyRouter) SetBtcRegimeProvider(fn func() string) {
	r.btcRegimeFn = fn
}

func (r *StrategyRouter) UpdateMLModel(path string) error {
	if r.mlEngine == nil {
		engine, err := LoadMLEngine(path)
		if err != nil {
			return err
		}
		r.mlEngine = engine
		return nil
	}
	return r.mlEngine.UpdateModel(path)
}
