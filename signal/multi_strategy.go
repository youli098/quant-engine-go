package signal

import (
	"fmt"
	"log"
	"quant-engine/okx"
	"strings"
	"time"
)

// vetoH4Mom 返回入场时刻的 4H 动量% (最近两根4H收盘涨跌幅).
// 口径与回测 backtest_oos 的 h4mom / 特征 f44 完全一致:
//   j = 最后一根 ts <= nowMs 的 4H K线(含当前未收完的那根, 与回测一致)
//   mom = (c4[j]/c4[j-2] - 1) * 100
// 数据不足(<3根)或价格非正时返回 0(中性), 保证不会误杀.
func vetoH4Mom(c4H []okx.Candle, nowMs int64) float64 {
	if len(c4H) < 3 {
		return 0
	}
	j := -1
	for i := len(c4H) - 1; i >= 0; i-- {
		if c4H[i].Ts <= nowMs {
			j = i
			break
		}
	}
	if j < 2 {
		return 0
	}
	prev := c4H[j-2].Close
	if prev <= 0 {
		return 0
	}
	return (c4H[j].Close/prev - 1) * 100
}

// StrategyRouter 策略路由：把市场状态 + K线交给具体策略。
//
// v3重构: 移除硬编码regime过滤, 改为ML多分类决策
type StrategyRouter struct {
	engine   *Engine
	mlEngine *MLEngine
	// 实时数据回调 (由engine注入)
	getRealtimeData func(symbol string) (fundingRate float64, obi float64)
	// v20特征所需的BTC收盘价序列（引擎预热时注入，提供跨币种市场上下文）
	btcCloses []float64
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
		engine:   engine,
		mlEngine: mlEngine,
	}
	// 打印 ML 引擎真实使用的阈值(来自 thresholds_go.json, 实际参与开仓决策)
	lt, st := mlEngine.GetThresholds()
	log.Printf("[ML路由] 初始化: 模型加载=%v, 实际决策阈值 long=%.2f short=%.2f (来自thresholds_go.json, 非路由层默认值)", mlEngine != nil, lt, st)
	return r
}

// MLEngine 返回路由中的ML引擎(供前端监控/API取统计)
func (r *StrategyRouter) MLEngine() *MLEngine {
	return r.mlEngine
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

	// dropLast: 剔除最后一根未收盘bar
	evalCandles := candles
	if n > 1 {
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
		zf := ExtractMLFeaturesZero(evalCandles, c1H, c4H, symbol)
		if zf == nil {
			return nil
		}
		featSlice = zf.ToSlice()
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
		mom := vetoH4Mom(c4H, time.Now().UnixMilli())
		if (direction == "sell" && mom > VetoH4MomPct) || (direction == "buy" && mom < -VetoH4MomPct) {
			log.Printf("[VETO] %s 拦截 %s: 入场4H动量 %.2f%% (阈值 ±%.2f%%)",
				symbol, direction, mom, VetoH4MomPct)
			return nil
		}
	}

	// 3. 构造信号
	sl, tp := dynamicParams(confidence, atrPct, direction)

	return &Signal{
		Direction: direction,
		Score:     confidence,
		Reason:    fmt.Sprintf("ML%s(conf=%.2f%% atr=%.2f%%)", strings.Title(direction), confidence*100, atrPct),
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

	// SL边界
	if sl < 1.5 {
		sl = 1.5
	}
	if sl > 12.0 {
		sl = 12.0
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
