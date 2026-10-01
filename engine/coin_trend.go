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
	// fail 连续拉取失败计数: 连续失败多轮的币在 stale 轮转里降级, 不再每轮占坑。
	fail map[string]int
	// cursor stale 轮转游标: 每轮从上次选中位置之后继续扫, 避免头部币永远抢在前面。
	cursor int
}

// coinTrendMaxAgeMs 趋势数据最大可信年龄: fetchedAt 距今超过 48h 视为未知(fail-open)。
// 30d 趋势是慢变量, 正常 20h 内必能重拉一轮; 48h 还拉不到=数据源长期坏/簿被遗忘,
// 旧值方向已不可信, 按「未知」处理(S3 空单裁判对未知 fail-open 放行), 不拿陈旧值收紧。
const coinTrendMaxAgeMs = 48 * 60 * 60 * 1000

func (b *coinTrendBook) get(sym string) (float64, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	e := b.m[sym]
	if e == nil || !e.set {
		return 0, false
	}
	// [P2 修复] 原来无新鲜度检查: 灌过一次就永久可信, 拉取链路断掉几个月仍拿旧趋势做裁判。
	// fetchedAt > 48h 视为未知(fail-open)。
	if time.Now().UnixMilli()-e.fetchedAt > coinTrendMaxAgeMs {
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
	delete(b.fail, sym) // 拉取成功 → 连续失败计数清零
	b.mu.Unlock()
}

// markFail 记一次拉取失败(连续失败计数+1)。只计数不动簿 —— 失败保留旧值(见 refreshCoinTrends)。
func (b *coinTrendBook) markFail(sym string) {
	b.mu.Lock()
	if b.fail == nil {
		b.fail = map[string]int{}
	}
	b.fail[sym]++
	b.mu.Unlock()
}

// stale 列出最陈旧的 n 个币 (fetchedAt 距今 >minAgeMs 或从未拉过)。
// [P2 修复] 头部饿死: 原来恒按 syms 顺序取前 n 个 —— 头部几个币连续拉取失败时
// 永远占住每轮的坑, 后面的币轮不到刷新。两层修正:
//  1. 轮转: 从 cursor 起扫(取到的最后一个币之后继续), 每轮换一批候选;
//  2. 连续失败币(>=coinTrendFailSkip)降级排后, 只在名额有剩时补位重试,
//     不让一个拉不到的币每轮吃掉名额, 但也永不放弃重试。
func (b *coinTrendBook) stale(syms []string, n int, minAgeMs int64) []string {
	now := time.Now().UnixMilli()
	b.mu.Lock()
	defer b.mu.Unlock()
	L := len(syms)
	if L == 0 || n <= 0 {
		return nil
	}
	start := b.cursor % L
	first := make([]string, 0, n)  // 正常候选
	second := make([]string, 0, n) // 连续失败降级候选
	for k := 0; k < L; k++ {
		s := syms[(start+k)%L]
		e := b.m[s]
		if e != nil && e.set && now-e.fetchedAt <= minAgeMs {
			continue // 新鲜
		}
		if b.fail[s] >= coinTrendFailSkip {
			second = append(second, s)
		} else {
			first = append(first, s)
		}
	}
	out := append(first, second...)
	if len(out) > n {
		out = out[:n]
	}
	if len(out) > 0 {
		// 游标推进到最后选中币之后, 下轮从那里继续轮转
		last := out[len(out)-1]
		for k := 0; k < L; k++ {
			if syms[(start+k)%L] == last {
				b.cursor = (start + k + 1) % L
				break
			}
		}
	}
	return out
}

const coinTrendMinAgeMs = 20 * 60 * 60 * 1000 // 每币至少隔20h才重拉 (趋势慢变量)
const coinTrendBatch = 2                      // 主循环每分钟处理2币 → 419币≈3.5h一轮, 远快于24h口径漂移
const coinTrendFailSkip = 3                   // 连续失败>=3轮 → stale 轮转降级(有别人可选就先跳过)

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
			e.coinTrend.markFail(sym) // [P2] 连续失败计数: stale 轮转让位, 不让坏币占坑饿死后面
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
