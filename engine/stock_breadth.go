package engine

// stock_breadth.go — 美股币板块24h上涨占比 [灾难闸 2026-10-11]
//
// 口径与 disaster_gate_bt.py 回测逐位同源(也是 oct 训练口径):
//
//	breadth = (#美股币 有效close[t]且close[t-288]且close[t]>close[t-288]) / (#美股币 有效对)
//	有效对 = 两个锚点 Ts 都存在且 close>0 (缺bar=NaN, 与网格语义一致)
//	有效对 <20 → 视为未知(OK=false, 空头侧 fail-open)
//
// 数据源: e.cache5m(与扫描同源)。5 分钟桶缓存一次(与 pool_mom.go 同款)。

import (
	"sort"
	"sync"

	"quant-engine/internal/risk"
	"quant-engine/okx"
)

const (
	stockBreadthMinCoins = 20 // 有效对低于此数 = 未知(fail-open)
	stockBreadthLagBars  = 288
)

type stockBreadthCache struct {
	mu     sync.Mutex
	bucket int64
	val    float64
	ok     bool
}

var _stockBreadth stockBreadthCache

// StockBreadth24h 美股币板块24h上涨占比 (nowMs=最后已收盘 5m bar 开盘 ts, 与 PoolMomMedian 同锚)。
// 返回 (占比, 是否可信)。5m 桶内复用。
func (e *Engine) StockBreadth24h(nowMs int64) (float64, bool) {
	bucket := nowMs / 300000
	_stockBreadth.mu.Lock()
	defer _stockBreadth.mu.Unlock()
	if _stockBreadth.bucket == bucket {
		return _stockBreadth.val, _stockBreadth.ok
	}
	upT := nowMs - stockBreadthLagBars*300000

	e._cache5mMu.RLock()
	var num, den int
	for sym, cs := range e.cache5m {
		if !risk.IsStockToken(sym) {
			continue // 只统计美股币 — 加密不进本口径
		}
		c1, ok1 := candleAt(cs, nowMs)
		c0, ok0 := candleAt(cs, upT)
		if !ok1 || !ok0 || c1.Close <= 0 || c0.Close <= 0 {
			continue // 缺锚点 = NaN 语义剔除
		}
		den++
		if c1.Close > c0.Close {
			num++
		}
	}
	e._cache5mMu.RUnlock()

	ok := den >= stockBreadthMinCoins
	val := 0.0
	if ok {
		val = float64(num) / float64(den)
	}
	_stockBreadth.bucket = bucket
	_stockBreadth.val = val
	_stockBreadth.ok = ok
	return val, ok
}

// candleAt 取 Ts 精确命中的 bar (缺bar即不存在, 不做就近回退 — 与网格 NaN 语义一致)。
func candleAt(cs []okx.Candle, ts int64) (okx.Candle, bool) {
	i := sort.Search(len(cs), func(k int) bool { return cs[k].Ts >= ts })
	if i < len(cs) && cs[i].Ts == ts {
		return cs[i], true
	}
	return okx.Candle{}, false
}
