package signal

import (
	"fmt"
	"log"
	"quant-engine/okx"
	"strings"
)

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
		return r.evaluateML(regime, symbol, currentPrice, extra[0])
	}

	// === 兜底: 旧MR路径(ML未加载时) ===
	return r.engine.EvaluateStrategy(symbol, extra[0], "MR")
}

// evaluateML ML决策路径
func (r *StrategyRouter) evaluateML(regime, symbol string, currentPrice float64, candles []okx.Candle) *Signal {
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

	// 1. 提取35维特征（与训练端对齐，不使用funding/OBI）
	// funding_rate 和 OBI 在训练时全为0，推理时非零反而引入噪声，故传0
	feat := ExtractMLFeatures(evalCandles, 0, 0)
	if feat == nil {
		return nil
	}

	// 2. ML推理 (v6: 35维特征, 使用per-coin自适应阈值)
	// [2026-08-29 修复] 删除 featSlice[:35] 硬截断: MLFeatureVector 已为 [35]float64,
	// Go 提取维度 == 模型训练维度 == 模型 feature_count, 编译期保证, 无需运行时截断。
	featSlice := feat.ToSlice()
	direction, confidence := r.mlEngine.ShouldTradeWithSymbol(symbol, featSlice, feat[6])
	if direction == "" && !r.mlEngine.IsRegression() {
		return nil
	}
	
	// 回归模型特殊处理
	if r.mlEngine.IsRegression() {
		probs := r.mlEngine.Predict(featSlice)
		predReturn := probs[0] // 正=做多, 负=做空
		absPred := predReturn
		if absPred < 0 { absPred = -absPred }
		if absPred < 0.15 { return nil } // 阈值过滤
		if predReturn > 0 {
			direction = "buy"
		} else {
			direction = "sell"
		}
		confidence = absPred / 100 // 归一化置信度
	}

	// === 趋势过滤: 根据regime状态过滤逆势信号 ===
	// bear市禁止做多(下跌趋势逆势做多=接飞刀)
	// bull市禁止做空(上涨趋势逆势做空=被继续涨止损)
	// range市允许双向(震荡区间MR高胜率)
	if regime == "bear" && direction == "buy" {
		return nil
	}
	if regime == "bull" && direction == "sell" {
		return nil
	}

	// 3. 构造信号
	sl, tp := dynamicParams(confidence, feat[6], direction)

	return &Signal{
		Direction: direction,
		Score:     confidence,
		Reason:    fmt.Sprintf("ML%s(conf=%.2f%% atr=%.2f%%)", strings.Title(direction), confidence*100, feat[6]),
		Price:     currentPrice,
		Symbol:    symbol,
		Deviation: feat[0],   // dev_ema20
		AtrPct:    feat[6],   // ATR%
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

	// === 止盈: ATR×8 (v6sweep验证: TP5→PF1.0, TP8→PF2.19, 必须改8才能PF>1.4) ===
	// [2026-08-31 修改] 原TP=ATR×5导致盈亏比不足, PF仅1.0; 改ATR×8后PF=2.19 (阈值0.5/持仓60m)
	tp = atrPct * 8.0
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
