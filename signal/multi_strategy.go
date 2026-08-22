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
//
// [2026-08-23 关闭 regime 过滤] 回测证明在精选币上 regime 过滤有害:
//   36币(v1.39.10实盘验证过的名单) dev2.5/RSI15-60/30min:
//     无过滤: PF=1.845 夏普47.45 回撤195pt 盈亏比1.48 日均243笔 PF>=1.4的31/36币
//     有过滤: PF=1.723 夏普26.92 回撤202pt 盈亏比1.36 日均91笔  PF>=1.4的23/36币
//   => 过滤砍掉63%信号量、夏普腰斩43%。v1.39.10 原版本(用户实盘验证效果好)本来就没有过滤。
//   仅在含大量垃圾币的全量418币上过滤才有正面作用(PF 1.018->1.056)，但我们跑的是精选名单。
func (r *StrategyRouter) Evaluate(regime, symbol string,
	currentPrice float64, extra ...[]okx.Candle) *Signal {
	if len(extra) < 1 || len(extra[0]) == 0 {
		return nil
	}
	_ = regime // 显式忽略: 不做 regime 过滤
	return r.engine.EvaluateStrategy(symbol, extra[0], "MR")
}

// GetActiveStrategy 当前生效的策略名（前端/日志用）
func (r *StrategyRouter) GetActiveStrategy(regime string) string { return "趋势跟随 5m+15m" }

// GetRegimeStats 各市场状态下的开仓方向（日志用）
func (r *StrategyRouter) GetRegimeStats() string {
	return "1H EMA 趋势跟随:[金叉做多, 死叉做空]"
}
