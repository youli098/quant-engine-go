package signal

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"quant-engine/okx"
)


// miStaleLog 节流日志 (每 10 分钟一条, 避免刷屏)
var (
	miStaleMu   sync.Mutex
	miStaleLast time.Time
)

func miStaleLog(format string, args ...interface{}) {
	miStaleMu.Lock()
	defer miStaleMu.Unlock()
	if time.Since(miStaleLast) < 10*time.Minute {
		return
	}
	miStaleLast = time.Now()
	logInfo("market_index", format, args...)
}

// MarketIndex 等权市场指数 (2026-09-06 门控做空的数据基座).
//
// 维护 universe 内所有币的 1H 对数收益, 按 UTC+8 日聚合,
// 提供"前2日等权累计涨跌%"给做空门控 (SHORT_REGIME_PCT).
//
// 回测口径 (prune_exp 元数据切片, 2026-09-06):
//   - 每币每日收益 = 当日(UTC+8)各1H收盘对数收益之和
//   - 市场日收益 = 跨币简单平均 (等权)
//   - 门控值 = 前日(D-1)与前前日(D-2)市场日收益之和
//   - 门控值 < -1.5% 时放行空单: PF 2.15 (n=50); 被挡空单 PF 0.66 (n=120)
//   - BTC 代理门控失效 (PF 0.05), 必须用全市场等权
type MarketIndex struct {
	mu sync.Mutex
	// sym -> 1Hbar起始ts(ms) -> 该小时对数收益. 重复喂同一小时覆盖(幂等).
	hourRet map[string]map[int64]float64
}

func NewMarketIndex() *MarketIndex {
	return &MarketIndex{hourRet: make(map[string]map[int64]float64)}
}

// dayKeyUTC8 ms时间戳 -> UTC+8 日序号 (与回测 fromtimestamp(ts+8h) 口径一致).
func dayKeyUTC8(tsMs int64) int64 {
	return (tsMs/1000 + 8*3600) / 86400
}

// Feed 用某币最近一段 1H K线增量更新指数.
// 幂等: 同一小时重复喂只覆盖; 每次全量遍历传入K线, 成本 ~len(c1H).
func (mi *MarketIndex) Feed(symbol string, c1H []okx.Candle) {
	if len(c1H) < 2 {
		return
	}
	mi.mu.Lock()
	defer mi.mu.Unlock()
	m := mi.hourRet[symbol]
	if m == nil {
		m = make(map[int64]float64)
		mi.hourRet[symbol] = m
	}
	for i := 1; i < len(c1H); i++ {
		ci, cp := c1H[i].Close, c1H[i-1].Close
		ts := c1H[i].Ts
		if ci > 0 && cp > 0 && ts > 0 {
			m[ts] = math.Log(ci / cp)
		}
	}
	// [2026-09-25 #40] 日界附近 Feed 不及时少计: 引擎仅在 1H 缓存刷新/评估时调 Feed,
	// 若日界前最后几小时未及时喂入, D-1 日收益和会偏低(少计样本)。
	// 低成本缓解: 节流告警提示覆盖滞后; 根治需引擎侧在日界前强制刷 1H 缓存(超出 signal/ 范围)。
	lastTs := c1H[len(c1H)-1].Ts
	if now := time.Now().UnixMilli(); now-lastTs > 2*3600000 {
		miStaleLog("marketIdx Feed 滞后: %s 最新1H bar=%d 距今%.1fh → 日界附近可能少计",
			symbol, lastTs/1000, float64(now-lastTs)/3600000)
	}
	// 防膨胀: 超过4天的桶直接丢弃 (门控只需前2日)
	cutoff := (c1H[len(c1H)-1].Ts/1000 + 8*3600) - 4*86400
	cutoffKey := cutoff / 86400
	for ts := range m {
		if dayKeyUTC8(ts) < cutoffKey {
			delete(m, ts)
		}
	}
}

// GateValue 返回前2日(UTC+8)等权累计涨跌%.
// 任一日覆盖币种 < MinIndexCoins 视为数据不足, 返回 NaN (调用方应默认拒绝开空).
func (mi *MarketIndex) GateValue(nowMs int64) float64 {
	return mi.GateValueDetail(nowMs).Value
}

// GateDetail 门控判定结果 (供日志/前端展示).
type GateDetail struct {
	Value float64 // 前2日等权累计% (NaN=数据不足)
	Day1  float64 // D-1 日等权%
	Day2  float64 // D-2 日等权%
	Coins int     // 覆盖币种数(较小的一天)
}

func (g GateDetail) String() string {
	if math.IsNaN(g.Value) {
		return fmt.Sprintf("NaN(覆盖%d币<%d)", g.Coins, MinIndexCoins)
	}
	return fmt.Sprintf("%+.2f%%(D-1 %+.2f D-2 %+.2f, %d币)", g.Value, g.Day1, g.Day2, g.Coins)
}

// MinIndexCoins 指数覆盖币种下限. 回测口径为100(410币缓存早期天数不足);
// 实盘前端池子可能只有~98币, 若沿用100会导致门控永远NaN(空单被静默全挡).
// 故默认降到60并允许 env 覆盖; 覆盖低于此值=数据不足, 仍拒开空(安全侧).
var MinIndexCoins = envInt("MIN_INDEX_COINS", 60)

// GateValueDetail 计算门控值 (见 GateValue).
func (mi *MarketIndex) GateValueDetail(nowMs int64) GateDetail {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	today := dayKeyUTC8(nowMs)
	want := map[int64]bool{today - 1: true, today - 2: true}
	daySums := map[int64]map[string]float64{} // day -> sym -> 当日对数收益和
	for sym, m := range mi.hourRet {
		for ts, r := range m {
			d := dayKeyUTC8(ts)
			if !want[d] {
				continue
			}
			s := daySums[d]
			if s == nil {
				s = make(map[string]float64)
				daySums[d] = s
			}
			s[sym] += r
		}
	}
	var det GateDetail
	det.Value = 0
	det.Coins = 1 << 30
	for _, d := range []int64{today - 1, today - 2} {
		s := daySums[d]
		n := len(s)
		if n < det.Coins {
			det.Coins = n
		}
		if n < MinIndexCoins {
			det.Value = math.NaN()
			return det
		}
		var sum float64
		for _, v := range s {
			sum += v
		}
		mean := sum / float64(n) * 100
		if d == today-1 {
			det.Day1 = mean
		} else {
			det.Day2 = mean
		}
		det.Value += mean
	}
	return det
}

// DebugStats 供前端/日志: 当前覆盖币种数与最近小时数.
func (mi *MarketIndex) DebugStats() string {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	n := len(mi.hourRet)
	var allTs []int64
	for _, m := range mi.hourRet {
		for ts := range m {
			allTs = append(allTs, ts)
		}
	}
	if len(allTs) == 0 {
		return fmt.Sprintf("0币 0小时")
	}
	sort.Slice(allTs, func(i, j int) bool { return allTs[i] < allTs[j] })
	return fmt.Sprintf("%d币 最近bar %d", n, allTs[len(allTs)-1]/1000)
}
