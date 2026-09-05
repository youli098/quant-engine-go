package signal

// [2026-09-05] z1 截面/市场背景模块 (对齐训练端 feat_zero 的 CS/CTX 族)
// CS: 1h/24h收益、24h成交量的 universe 百分位排名 (只看已收盘1H bar)
// CTX: BTC 1h/24h 收益 + 市场宽度(收盘>自身1h ema20 的币占比%)
// 数据源: 引擎每轮 1H 缓存刷新时调用 UpdateUniverse1H 喂入各币 1H K线;
// 排名表按"最后一个已收盘小时"惰性重算(每小时一次), 信号查询 O(1)。
// 注意: 训练端排名池=448币全池, Go端=引擎扫描池(Top200), 百分位语义一致但数值有池差异。

import (
	"math"
	"sort"
	"sync"

	"quant-engine/okx"
)

type csTables struct {
	hour    int64             // 该表对应的最后已收盘1H bar 开盘时刻
	ret1    map[string]float64 // 1h收益百分位 0-100
	ret24   map[string]float64
	vol24   map[string]float64
	breadth float64
	btcR1   float64
	btcR24  float64
}

var (
	csMu    sync.RWMutex
	cs1H    = make(map[string][]okx.Candle)
	csTabs  *csTables
	csDirty = true
)

// UpdateUniverse1H 引擎在 1H 缓存刷新后整体喂入 (一次性替换, 惰性重算)
func UpdateUniverse1H(candles map[string][]okx.Candle) {
	csMu.Lock()
	defer csMu.Unlock()
	for sym, cs := range candles {
		if len(cs) > 0 {
			cs1H[sym] = cs
		}
	}
	csDirty = true
}

func lastClosedHour(nowMs int64) int64 {
	return ((nowMs - 3600000) / 3600000) * 3600000
}

// ensureTables 返回对 shouldHour 已收盘的排名表 (调用方持读锁使用)
func ensureTables(shouldHour int64) *csTables {
	if csTabs != nil && csTabs.hour == shouldHour && !csDirty {
		return csTabs
	}
	// 在锁内重算 (调用方已持 csMu; 重算为 O(N*logN), N~200, 每小时一次)
	type symVals struct {
		r1, r24, v24    float64
		above           float64 // 收盘>ema20 → 1, 否则 0; NaN跳过
		hasAbove        bool
	}
	vals := make(map[string]*symVals, len(cs1H))
	var btcR1, btcR24 float64
	if cs, ok := cs1H["BTC-USDT-SWAP"]; ok && len(cs) >= 25 {
		cl := candleCloses(cs)
		tt := candleTs(cs)
		j := lastIndexLE(tt, shouldHour)
		if j >= 24 {
			btcR1 = (cl[j]/cl[j-1] - 1) * 100
			btcR24 = (cl[j]/cl[j-24] - 1) * 100
		}
	}
	aboveCnt, aboveTot := 0.0, 0.0
	for sym, cs := range cs1H {
		if len(cs) < 25 {
			continue
		}
		cl := candleCloses(cs)
		vv := make([]float64, len(cs))
		for i, cd := range cs {
			vv[i] = cd.Volume
		}
		tt := candleTs(cs)
		j := lastIndexLE(tt, shouldHour)
		if j < 24 {
			continue
		}
		sv := &symVals{}
		if cl[j-1] > 0 {
			sv.r1 = (cl[j]/cl[j-1] - 1) * 100
		}
		if cl[j-24] > 0 {
			sv.r24 = (cl[j]/cl[j-24] - 1) * 100
		}
		s := 0.0
		for k := j - 23; k <= j; k++ {
			s += vv[k]
		}
		sv.v24 = s
		if j >= 19 {
			// ema20 在 [0..j] 上计算, 取第 j 个
			e := emaSeries(cl[:j+1], 20)
			if len(e) > 0 {
				sv.above, sv.hasAbove = cl[j], cl[j] > e[len(e)-1]
				if sv.hasAbove {
					aboveCnt++
				}
				aboveTot++
			}
		}
		vals[sym] = sv
	}
	tb := &csTables{
		hour:  shouldHour,
		ret1:  make(map[string]float64, len(vals)),
		ret24: make(map[string]float64, len(vals)),
		vol24: make(map[string]float64, len(vals)),
	}
	rankPct := func(get func(*symVals) float64) map[string]float64 {
		keys := make([]string, 0, len(vals))
		for s := range vals {
			keys = append(keys, s)
		}
		sort.Slice(keys, func(i, j int) bool { return get(vals[keys[i]]) < get(vals[keys[j]]) })
		m := make(map[string]float64, len(keys))
		den := math.Max(float64(len(keys)-1), 1)
		for rank, s := range keys {
			m[s] = float64(rank) / den * 100
		}
		return m
	}
	tb.ret1 = rankPct(func(v *symVals) float64 { return v.r1 })
	tb.ret24 = rankPct(func(v *symVals) float64 { return v.r24 })
	tb.vol24 = rankPct(func(v *symVals) float64 { return v.v24 })
	if aboveTot > 0 {
		tb.breadth = aboveCnt / aboveTot * 100
	} else {
		tb.breadth = 50
	}
	tb.btcR1, tb.btcR24 = btcR1, btcR24
	csTabs = tb
	csDirty = false
	return tb
}

// GetCSRetUR 返回 sym 的 CS 三维 (百分位) + CTX 三维; 找不到该币时 CS 填 50 (中性)
func GetCSCTX(sym string, nowMs int64) (cs [3]float64, ctx [3]float64) {
	hour := lastClosedHour(nowMs)
	csMu.Lock()
	defer csMu.Unlock()
	ensureTables(hour)
	if r, ok := csTabs.ret1[sym]; ok {
		cs[0] = r
	} else {
		cs[0] = 50
	}
	if r, ok := csTabs.ret24[sym]; ok {
		cs[1] = r
	} else {
		cs[1] = 50
	}
	if r, ok := csTabs.vol24[sym]; ok {
		cs[2] = r
	} else {
		cs[2] = 50
	}
	ctx[0], ctx[1], ctx[2] = csTabs.btcR1, csTabs.btcR24, csTabs.breadth
	return
}

