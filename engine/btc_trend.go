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

// ===== BTC 6h 涨跌幅簿 [10-22 山寨阴跌闸 longCrashGate] =====
// 口径: 最近【已收盘】5m bar 收盘 vs 72 根前 (6 小时), 单位=百分点, 与 risk.momPct(C5m,72) 完全同构。
// 用途: longCrashGate = 本币 6h 跌 > X% 且 |BTC 6h| < Y% → 禁多 (山寨阴跌, 无大盘支撑)。
//   回测(5908 笔, 真实成本-10bp, ATR_MIN 0.3): 基线 +197.2%/5908笔 -> 跌>5%且|BTC|<1% 留 5182 笔 +332.1%,
//   拦下 726 笔均笔 -18.6bp; 两时代同向(早 +5.3 / 晚 +10.7bp)。
//   对照组: 只按本币跌拦 = 拦单均笔 +21.3~+74.4bp(砍利润) -> 必须带 BTC 横盘条件才成立。
// 未知语义: fail-open(不拦) —— 与 StockBreadthOK/Btc30dOK 空头侧同惯例, 避免预热期把多单全灭。

// btc6hFrom5m 由 5m K线(已收盘)算 6h 涨跌幅(百分点)。纯函数, 单测覆盖。
func btc6hFrom5m(cs []okx.Candle) (float64, bool) {
	if len(cs) < 73 {
		return 0, false
	}
	last := cs[len(cs)-1].Close
	ref := cs[len(cs)-1-72].Close
	if last <= 0 || ref <= 0 {
		return 0, false
	}
	return (last/ref - 1) * 100, true
}

// btc6hBook 6h 涨跌幅簿 (Engine 持有; 1分钟节流 = 5m bar 内至多变一次值)。
type btc6hBook struct {
	mu   sync.RWMutex
	pct  float64
	ok   bool
	set  bool
	last int64
}

func (t *btc6hBook) get() (float64, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.pct, t.ok && t.set
}

func (t *btc6hBook) update(pct float64, ok bool) {
	t.mu.Lock()
	t.pct, t.ok, t.set, t.last = pct, ok, true, time.Now().UnixMilli()
	t.mu.Unlock()
}

const btc6hRefreshMs = 60 * 1000 // 1分钟拉一次 BTC 5m (80根, 单请求)

// refreshBtc6h 拉 BTC 5m 更新 6h 簿并推给 v2 桥。失败保留旧值(下轮立即重试)。
func (e *Engine) refreshBtc6h() {
	e.btc6h.mu.RLock()
	last := e.btc6h.last
	e.btc6h.mu.RUnlock()
	if last > 0 && time.Now().UnixMilli()-last < btc6hRefreshMs {
		return
	}
	cs, err := e.client.GetCandles("BTC-USDT-SWAP", "5m", 80)
	if err != nil || len(cs) == 0 {
		logError("engine", "[btc6h] 5m拉取失败(保留旧值): err=%v n=%d", err, len(cs))
		return
	}
	pct, ok := btc6hFrom5m(cs)
	e.btc6h.update(pct, ok)
	if e.v2Bridge != nil {
		e.v2Bridge.SetBtc6h(pct, ok)
	}
	if ok {
		logInfo("engine", "[btc6h] 更新: %+.2f%% (5m %d根)", pct, len(cs))
	}
}
