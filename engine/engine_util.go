package engine

import (
	"quant-engine/okx"
	"time"
)


func emaLast(c []okx.Candle, p int) float64 {
	n := len(c)
	if n < p {
		return 0
	}
	closes := make([]float64, n)
	for i, x := range c {
		closes[i] = x.Close
	}
	seed := 0.0
	for i := 0; i < p; i++ {
		seed += closes[i]
	}
	seed /= float64(p)
	k := 2.0 / float64(p+1)
	e := seed
	for i := p; i < n; i++ {
		e = closes[i]*k + e*(1-k)
	}
	return e
}
func rsiLast(c []okx.Candle, p int) float64 {
	n := len(c)
	if n < p+1 {
		return 50
	}
	closes := make([]float64, n)
	for i, x := range c {
		closes[i] = x.Close
	}
	ag, al := 0.0, 0.0
	for i := 1; i <= p; i++ {
		d := closes[i] - closes[i-1]
		if d > 0 {
			ag += d
		} else {
			al -= d
		}
	}
	ag /= float64(p)
	al /= float64(p)
	for i := p + 1; i < n; i++ {
		d := closes[i] - closes[i-1]
		ag = (ag*float64(p-1) + maxf(d, 0)) / float64(p)
		al = (al*float64(p-1) + maxf(-d, 0)) / float64(p)
	}
	if al < 1e-12 {
		return 100
	}
	return 100 - 100/(1+ag/al)
}
func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// lastBarAgeMs 最后一根 K 线距今毫秒数。空序列返回极大值。
func lastBarAgeMs(cs []okx.Candle) int64 {
	if len(cs) == 0 {
		return 1 << 62
	}
	return time.Now().UnixMilli() - cs[len(cs)-1].Ts
}

// barCloseAgeMs 最后一根【已收盘】bar 的收盘时刻距今毫秒数。空序列返回极大值。
//
// [2026-09-25 P0] 4H 闸门专用。4H 缓存只存已收盘 bar（OKX confirm==0 已被过滤，
// 09-25 gob 实证 419/419 币无未收 bar），last.Ts 是【开盘】时刻 —— 它距现在
// 永远在 4~8 小时之间循环。旧口径 lastBarAgeMs(开盘) 配 max4HLagMs=6h 的
// 组合等于「每个 4H 周期聋最后 2 小时」：16:00 bar 收盘后 16:00~18:00 放行、
// 18:00~20:00 全币拦截（4h旧=5811），如此往复。LR 空单和 LGB 多单一起被拦。
// 新口径: 收盘时刻 = Ts+4h，距现在正常范围 [0,4h)，>6h = 连续错过 ≥1.5 个
// 周期没刷新，才是真脏。
func barCloseAgeMs(cs []okx.Candle, barMs int64) int64 {
	if len(cs) == 0 {
		return 1 << 62
	}
	return time.Now().UnixMilli() - (cs[len(cs)-1].Ts + barMs)
}

// max5mLagMs / max4HLagMs：缓存超过该滞后视为脏数据，禁止出信号。
// 5m 允许 ~2 根（最后一根可能是未收盘，Ts=开盘时刻）；4H 允许 1.5 根。
const (
	max5mLagMs = 12 * 60 * 1000
	max4HLagMs = 6 * 3600 * 1000
)

