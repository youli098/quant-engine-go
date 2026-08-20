package signal

import (
	"quant-engine/okx"
)

// StrategyRouter 策略路由：把市场状态 + K线交给具体策略。
//
// 当前只有一条路：EvaluateMTF（5m EMA crossover + 1H方向过滤 + 评分器出场）。
//
// 要加策略请先出回测。
type StrategyRouter struct {
	engine *Engine
}

// NewStrategyRouter 创建策略路由器
func NewStrategyRouter(engine *Engine) *StrategyRouter {
	return &StrategyRouter{engine: engine}
}

// Evaluate 生成信号。extra 依次是 5m / 1H / 15m K线缓存。
// 缓存未就绪（启动初期）返回 nil —— 宁可不开仓，也不用单周期的旧逻辑凑一个劣质信号。
func (r *StrategyRouter) Evaluate(regime, symbol string,
	currentPrice float64, extra ...[]okx.Candle) *Signal {
	if len(extra) < 3 || len(extra[0]) == 0 || len(extra[1]) == 0 || len(extra[2]) == 0 {
		return nil
	}
	return r.engine.EvaluateMTF(symbol, extra[0], extra[1], extra[2], currentPrice, regime, true)
}

// GetActiveStrategy 当前生效的策略名（前端/日志用）
func (r *StrategyRouter) GetActiveStrategy(regime string) string { return "趋势跟随 5m+15m" }

// GetRegimeStats 各市场状态下的开仓方向（日志用）
func (r *StrategyRouter) GetRegimeStats() string {
	return "1H EMA 趋势跟随:[金叉做多, 死叉做空]"
}
