package engine

import (
	"sync"
	"time"

	"quant-engine/okx"
)

// btc_trend.go — BTC 30天趋势簿 [G1 2026-10-01]
// 口径: 最近【已完成】日线收盘 vs 30日前收盘 (GetCandles 丢弃未收盘bar, 天然因果)。
// 用途: G1 多头"只涨段"前置 + 空头"涨段禁开"硬闸 (dl-profit-lab E21 因果回测)。
// 未知(预热/API失败)语义: 多头 fail-closed, 空头 fail-open (见 v2_bridge)。

// trendFromDaily 由日线(已收盘)算30天趋势。纯函数, 单测覆盖。
func trendFromDaily(ds []okx.Candle) (float64, bool) {
	if len(ds) < 31 {
		return 0, false
	}
	last := ds[len(ds)-1].Close
	ref := ds[len(ds)-1-30].Close
	if last <= 0 || ref <= 0 {
		return 0, false
	}
	return last/ref - 1, true
}

// btcTrendBook 趋势簿 (Engine 持有; 30分钟节流)。
type btcTrendBook struct {
	mu   sync.RWMutex
	chg  float64
	ok   bool
	set  bool
	last int64 // 上次成功刷新 ts (节流用)
}

func (t *btcTrendBook) get() (float64, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.chg, t.ok && t.set
}

func (t *btcTrendBook) update(chg float64, ok bool) {
	t.mu.Lock()
	t.chg, t.ok, t.set, t.last = chg, ok, true, time.Now().UnixMilli()
	t.mu.Unlock()
}

const btcTrendRefreshMs = 30 * 60 * 1000 // 30分钟拉一次日线 (单请求, 便宜)

// refreshBtcTrend 拉 BTC 1D 日线更新趋势簿并推给 v2 桥。失败保留旧值。
func (e *Engine) refreshBtcTrend() {
	e.btcTrend.mu.RLock()
	last := e.btcTrend.last
	e.btcTrend.mu.RUnlock()
	if last > 0 && time.Now().UnixMilli()-last < btcTrendRefreshMs {
		return
	}
	cs, err := e.client.GetCandles("BTC-USDT-SWAP", "1D", 40)
	if err != nil || len(cs) == 0 {
		// [P3 注释澄清] 失败路径的真实行为:
		//  1) 簿里旧值继续生效(get 照常返回), 从未成功过=未知(ok=false);
		//  2) 不推 v2Bridge —— 桥里保留上一次 SetBtcTrend 的值, 不会被失败覆盖;
		//  3) last 不前移 → 30 分钟节流不生效, 下个主循环周期立即重试,
		//     避免 API 抖动期间还要干等 30 分钟才拿到 BTC 趋势。
		logError("engine", "[btc30d] 日线拉取失败(保留旧值): err=%v n=%d", err, len(cs))
		return
	}
	chg, ok := trendFromDaily(cs)
	e.btcTrend.update(chg, ok)
	if e.v2Bridge != nil {
		e.v2Bridge.SetBtcTrend(chg, ok)
	}
	logInfo("engine", "[btc30d] 趋势更新: %+.2f%% (涨段=%v, 日线%d根)", chg*100, ok && chg > 0, len(cs))
}
