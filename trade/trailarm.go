package trade

// [2026-11-07 p分层TRAIL] 按信号分给本仓定 TRAIL 启动线 —— 盈亏不对称结构修正。
//
// 动机(回测 D:/text/short_retrain_cache2/results/struct_1107i2/ 五关验证):
//   现役 TRAIL 1.25% 全市场一刀切 = 强单也被 1.25% 就锁, 赢单赢均 +1.56%, 亏/赢 4.08。
//   p<=0.32 的强信号子集(占 43%)本就跑得远(P90 +2.85% vs 弱单 +2.32%), 给它们 arm 2.5%
//   后子集每笔 +0.739%→+1.088%(+47%); 弱单维持 1.25% 早锁保住胜率。
//   双独立实现逐位一致(4014笔/+0.822%/PF1.97/WR85.6%/亏赢3.02), 邻域 0.30/0.32/0.34 单调,
//   packA/v4/blend 三模型同号, 剔除top50仍 +0.989% 非彩票。
//
// 口径:
//   - 仅 LR 路径信号(Strategy==signal.LRStrategyName)走分层; 其余策略/手动单/恢复仓 = 0(不覆盖)。
//   - 返回 0 = 不覆盖, trailStep 用全局 TRAIL_ARM_PCT(=默认档, 现 1.25)。
//   - 返回 >0 = 本仓专用启动线(强单档, config risk.TRAIL_ARM_PCT_STRONG)。
//   - TRAIL_P_SPLIT 或 TRAIL_ARM_PCT_STRONG 未配置/非法 = 分层关闭(恒 0), 行为与旧版逐位一致。
//   - 恢复仓(SyncFromOKX)拿不到策略分 → 0 → 全局档(保守方向: 早锁)。
//
// 两个阈值都从 env 读(config.json risk 段启动注入): 开仓发生在注入之后, 无需 Once 缓存。

import (
	"quant-engine/signal"
)

// TrailArmForScore 开仓时按 (策略, 信号分) 定本仓 TRAIL 启动线(%浮盈)。
// 0=不覆盖(全局档); >0=本仓档。
// ⚠️ score 是 LR 信号的 conf = 1-p(strategy.go: conf := 1.0-p 后 NewSignal), 越高=空信号越强。
//    split 是 p 空间阈值(回测 pv<=P_SPLIT 同口径), 强空 ⟺ p<=split ⟺ score>=1-split。
//    [11-07 修复] 首版误按 score<=split 判(p 空间), 而 conf∈[1-thr,1]≈[0.64,1] 永不低于 0.32
//    → 分层自 17:42 上线起静默失效, 18:31 BLEND(score=0.6842 即 p=0.3158)被错记全局档。
// StrongLRShort "强空信号"判定的唯一出处 —— 一切按信号强度分流的代码(分层/豁免)
// 必须走这里, 禁止再内联第二套 score/p 转换(11-07 score=conf 口径事故: 首版误按
// score<=split 判, 而 conf 恒>=0.64, 强单档永不触发静默失效)。
//   score 是 conf = 1-p(strategy.go conf:=1.0-p 后 NewSignal), 越高=空信号越强;
//   split 是 p 空间阈值(回测 pv<=P_SPLIT 同口径, 含边界);
//   强空 ⟺ p<=split ⟺ score>=1-split。仅 LR 路径信号, 其余策略/手动/恢复仓恒 false。
func StrongLRShort(strategy string, score, split float64) bool {
	if strategy != signal.LRStrategyName || split <= 0 {
		return false
	}
	return 1.0-score <= split
}

func TrailArmForScore(strategy string, score float64) float64 {
	split := envFloat("TRAIL_P_SPLIT", 0)
	strong := envFloat("TRAIL_ARM_PCT_STRONG", 0)
	if strong <= 0 {
		return 0 // 未配置 = 分层关闭
	}
	if StrongLRShort(strategy, score, split) { // p = 1-conf; 与回测 pv<=P_SPLIT 同形(含边界)
		return strong
	}
	return 0
}
