package engine

import (
	"sync"
	"time"
)

// coin_trend.go — 每币30天因果趋势簿 [S3 2026-10-01]
// 口径: 最近【已完成】日线收盘 vs 30日前 (与 btc_trend 同语义)。
// E29 双采样对照: 日线采样保留 5m 滚动版 ~90% 效果 (测试段 +0.069% vs +0.079%/笔,
//   总利润 +103% vs S1 对照 +74%), 日线为实盘可实现口径。
// 用途: S3 空单裁判 = BTC30d涨 且 本币30d涨 → 双涨收紧 thr_up; 其余放行 (fail-open)。

type coinTrendEntry struct {
	chg       float64
	ok        bool
	set       bool
	fetchedAt int64
}

// coinTrendBook 逐币趋势簿 (Engine 持有)。
type coinTrendBook struct {
	mu sync.RWMutex
	m  map[string]*coinTrendEntry
}

func (b *coinTrendBook) get(sym string) (float64, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	e := b.m[sym]
	if e == nil || !e.set {
		return 0, false
	}
	return e.chg, e.ok
}

func (b *coinTrendBook) update(sym string, chg float64, ok bool) {
	b.mu.Lock()
	e := b.m[sym]
	if e == nil {
		e = &coinTrendEntry{}
		if b.m == nil {
			b.m = map[string]*coinTrendEntry{}
		}
		b.m[sym] = e
	}
	e.chg, e.ok, e.set, e.fetchedAt = chg, ok, true, time.Now().UnixMilli()
	b.mu.Unlock()
}

// stale 列出最陈旧的 n 个币 (fetchedAt 距今 >20h 或从未拉过)。
func (b *coinTrendBook) stale(syms []string, n int, minAgeMs int64) []string {
	now := time.Now().UnixMilli()
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]string, 0, n)
	for _, s := range syms {
		if len(out) >= n {
			break
		}
		e := b.m[s]
		if e == nil || !e.set || now-e.fetchedAt > minAgeMs {
			out = append(out, s)
		}
	}
	return out
}

const coinTrendMinAgeMs = 20 * 60 * 60 * 1000 // 每币至少隔20h才重拉 (趋势慢变量)
const coinTrendBatch = 2                      // 主循环每分钟处理2币 → 419币≈3.5h一轮, 远快于24h口径漂移

// refreshCoinTrends 拉陈旧币的 1D×35 日线更新趋势 (失败保留旧值)。
func (e *Engine) refreshCoinTrends() {
	if e == nil || e.client == nil {
		return
	}
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()
	for _, sym := range e.coinTrend.stale(syms, coinTrendBatch, coinTrendMinAgeMs) {
		cs, err := e.client.GetCandles(sym, "1D", 35)
		if err != nil || len(cs) == 0 {
			logError("engine", "[币30d] %s 日线拉取失败(保留旧值): %v", sym, err)
			continue
		}
		chg, ok := trendFromDaily(cs)
		e.coinTrend.update(sym, chg, ok)
	}
}

// seedCoinTrends 启动时全量灌簿 (限速 ~4/s, 419币≈2分钟), 之后交给轮询维持。
func (e *Engine) seedCoinTrends() {
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()
	cnt := 0
	for _, sym := range syms {
		cs, err := e.client.GetCandles(sym, "1D", 35)
		if err == nil && len(cs) > 0 {
			chg, ok := trendFromDaily(cs)
			e.coinTrend.update(sym, chg, ok)
			cnt++
		}
		time.Sleep(250 * time.Millisecond) // 公共桶礼貌限速
	}
	logInfo("engine", "[币30d] 启动灌簿完成: %d/%d 币有趋势", cnt, len(syms))
}
