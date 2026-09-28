package engine

// pool_mom.go — 全池 4H 中位动量聚合 (LR mtf7b 特征的去β输入)
// [2026-09-21] 训练端口径 (mtf_prep2.py): 每 5m bar t, 对全池每币算
//   mom_lag = (c4[j]/c4[j-lag]-1)*100 (j=最后一根开盘≤t-4h 的已收盘 4H bar),
//   特征 = mom − nanmedian(全池). 本文件在引擎侧复现 nanmedian 部分。
//
// 缓存: 按 5 分钟桶 (nowMs/300000) 缓存一次计算 — 与训练端"每 bar 一算"同粒度,
//   419 币×3 lag 单次计算 <1ms。4H bar 集合只在 4H 边界变化, 桶内复用零偏差。

import (
	"quant-engine/signal"
	"sort"
	"sync"
	"time"
)

var poolMomLagBars = [3]int{1, 6, 18} // mom4 / mom24 / mom72 (4H bar)

const (
	poolMomMinBars = 19 // j≥18 才有效 (mom72 需要 18 根回看)
	// poolMomMinCoins 去β中位数的最小可信样本量。
	// 训练端是在全池(419)上取 nanmedian；实盘若只有几十个币的 4H 达标，
	// 算出来的"中位动量"是另一回事，减完之后的特征 31-33(LGB) / 4-6(LR)
	// 与训练分布不一致 —— 但输出仍然是一个正常数字，看不出问题。
	poolMomMinCoins = 200
)

// poolMomWarnAt 告警节流（10 分钟一条；扫描每 5m 桶算一次，不节流会刷屏）
var poolMomWarnAt time.Time

type poolMomCache struct {
	mu     sync.Mutex
	bucket int64
	val    [3]float64
}

var _poolMom poolMomCache

// PoolMomMedian 全池中位动量 [mom4,mom24,mom72] (nanmedian 语义:
// 每列只在"该值有效"的币集合上取中位, 偶数个取中间两数平均 = numpy.median)
// nowMs: 评估时点 (最后一根已收盘 5m bar 的开盘 ts)
func (e *Engine) PoolMomMedian(nowMs int64) [3]float64 {
	bucket := nowMs / 300000
	_poolMom.mu.Lock()
	defer _poolMom.mu.Unlock()
	if _poolMom.bucket == bucket {
		return _poolMom.val
	}

	// warmupCache 快照
	e._warmupCacheMu.RLock()
	n := len(e.warmupCache)
	cols := [3][]float64{{}, {}, {}}
	if n > 0 {
		cut := nowMs - 4*3600000
		for _, c4H := range e.warmupCache {
			if len(c4H) < poolMomMinBars {
				continue
			}
			j := -1
			for k := len(c4H) - 1; k >= 0; k-- {
				if c4H[k].Ts <= cut {
					j = k
					break
				}
			}
			if j < poolMomMinBars-1 {
				continue
			}
			for pi, lag := range poolMomLagBars {
				base := c4H[j-lag].Close
				if base > 0 && c4H[j].Close > 0 {
					cols[pi] = append(cols[pi], (c4H[j].Close/base-1.0)*100.0)
				}
			}
		}
	}
	e._warmupCacheMu.RUnlock()

	// [2026-09-25 2-1] 样本量可见性。
	//   median() 对空集返回 0（= 不去β），对"只有 30 个币"也照样返回一个数。
	//   两种情况都会让特征偏离训练口径，但日志上完全看不出来。
	//   这里只告警不改值：拿不到更好的样本时，编一个数比用真实小样本更糟。
	if nCoin := len(cols[0]); nCoin < poolMomMinCoins {
		if time.Since(poolMomWarnAt) > 10*time.Minute {
			poolMomWarnAt = time.Now()
			logInfo("pool-mom", "[全池动量] 告警: 有效样本仅 %d 币(需≥%d)，去β中位不可靠 "+
				"[mom4=%d mom24=%d mom72=%d] → LGB特征31-33/LR特征4-6 偏离训练口径",
				nCoin, poolMomMinCoins, len(cols[0]), len(cols[1]), len(cols[2]))
		}
	}
	var out [3]float64
	for pi := range cols {
		out[pi] = median(cols[pi])
	}
	_poolMom.bucket = bucket
	_poolMom.val = out
	return out
}

// median numpy.median 语义: 偶数个取中间两数平均; 空集返回 0 (中性,
// 等价训练端 nan_to_num 填 0 — 极端场景: 整池 4H 未就绪时特征退化为原始动量)
func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := make([]float64, len(xs))
	copy(s, xs)
	sort.Float64s(s)
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return s[mid]
	}
	return (s[mid-1] + s[mid]) / 2.0
}

// lrMode 当前是否处于 LR 冠军模式 (engine.go 时段门等处判断用)
// [2026-09-21 P1-4] LR 模式下 engine 层 TRADE_HOURS 门必须跳过:
//   该门参数(v6 老线 TRADE_HOURS_BUY=6-23 北京时间)会拦掉 ASIA=UTC21-23
//   即北京 5-7 点的 LR 合法多头时段; LR 的时段过滤由 signal 层 EvaluateLR
//   的 ASIA 门独立承担, 两门并存 = 双重过滤偏离训练口径。
func (e *Engine) lrMode() bool {
	if e.v2Bridge != nil && e.v2Bridge.Active() {
		return true
	}
	return e.strategyRouter != nil && e.strategyRouter.LRActive()
}

// SetLGBLongEngine 注入 LGB 多头引擎
func (e *Engine) SetLGBLongEngine(eng *signal.LGBLongEngine) {
	if e.strategyRouter == nil {
		e.addLog("[LGB多头] strategyRouter 未初始化, 无法注入")
		return
	}
	e.strategyRouter.SetLGBLongEngine(eng)
}

// SetLREngine 注入 mtf7b LR 策略引擎
func (e *Engine) SetLREngine(lr *signal.LREngine) {
	if e.strategyRouter == nil {
		e.addLog("[LR] strategyRouter 未初始化, 无法注入 LR 引擎")
		return
	}
	e.strategyRouter.SetLREngine(lr)
	e.strategyRouter.SetPoolMomProvider(e.PoolMomMedian)
	e.addLog("[LR] LR 引擎 + 全池中位动量 provider 已接线")
}
