package signal

// [2026-09-05] z1 截面/市场背景模块 (对齐训练端 feat_zero 的 CS/CTX 族)
// CS: 1h/24h收益、24h成交量的 universe 百分位排名 (只看已收盘1H bar)
// CTX: BTC 1h/24h 收益 + 市场宽度(收盘>自身1h ema20 的币占比%)
// 数据源: 引擎每轮 1H 缓存刷新时调用 UpdateUniverse1H 喂入各币 1H K线;
// 排名表按"最后一个已收盘小时"惰性重算(每小时一次), 信号查询 O(1)。
// 注意: 训练端排名池=448币全池, Go端=引擎扫描池(Top200), 百分位语义一致但数值有池差异。

import (
	"math"
	"os"
	"sort"
	"strconv"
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

// btcAnchorSymbol BTC 基准币键 (原先写死在 ensureTables; 提为常量便于换基准/测试)
const btcAnchorSymbol = "BTC-USDT-SWAP"

// UpdateUniverse1H 引擎在 1H 缓存刷新后喂入 (累加语义, 惰性重算)。
// [契约] cs1H 终态 = 扫描池 ∪ CS名单 (cs_universe.go:13)。
// 两个调用方分别喂局部 map, 不得 delete 未在本轮 map 中的旧币。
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

// PurgeUniverse1H 显式剔除不在 keep 集合中的币 (退市清理专用, 不要喂数据时调)。
func PurgeUniverse1H(keep map[string]bool) {
	csMu.Lock()
	defer csMu.Unlock()
	n := 0
	for sym := range cs1H {
		if !keep[sym] {
			delete(cs1H, sym)
			n++
		}
	}
	if n > 0 {
		csDirty = true
	}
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
		hasR1, hasR24   bool
		above           float64 // 收盘>ema20 → 1, 否则 0; NaN跳过
		hasAbove        bool
	}
	vals := make(map[string]*symVals, len(cs1H))
	var btcR1, btcR24 float64
	if cs, ok := cs1H[btcAnchorSymbol]; ok && len(cs) >= 25 {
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
		if len(cs) == 0 {
			continue
		}
		cl := candleCloses(cs)
		vv := make([]float64, len(cs))
		for i, cd := range cs {
			vv[i] = cd.Volume
		}
		tt := candleTs(cs)
		j := lastIndexLE(tt, shouldHour)
		sv := &symVals{}
		// [2026-09-25 #16] 不再整币剔除 (j<24 原先 continue)。
		// 训练端 _rank_pct: NaN 值填池中位再参与排名 (ml_train_v6.py:779-785),
		// 分母=全 universe 币数。样本不足的币用 has 标记, 排名前中位填充。
		if j >= 1 && cl[j-1] > 0 {
			sv.r1 = (cl[j]/cl[j-1] - 1) * 100
			sv.hasR1 = true
		}
		if j >= 24 && cl[j-24] > 0 {
			sv.r24 = (cl[j]/cl[j-24] - 1) * 100
			sv.hasR24 = true
		}
		// v24: Python nan_to_num(V) → 缺失算 0, 永远有限
		lo := j - 23
		if lo < 0 {
			lo = 0
		}
		s := 0.0
		for k := lo; k <= j && k < len(vv); k++ {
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
	// [2026-09-25 #15] sort.SliceStable + 次关键字 symbol, 消除并列/迭代序抖动。
	// [2026-09-25 #16] 缺失值填池中位 (对齐 Python _rank_pct 的 nanmedian 填充)。
	rankPct := func(get func(*symVals) float64, has func(*symVals) bool) map[string]float64 {
		keys := make([]string, 0, len(vals))
		for s := range vals {
			keys = append(keys, s)
		}
		// 池中位 (仅用有值样本; 全缺失时填 0)
		var avail []float64
		for _, s := range keys {
			if has(vals[s]) {
				avail = append(avail, get(vals[s]))
			}
		}
		med := 0.0
		if len(avail) > 0 {
			sort.Float64s(avail)
			if len(avail)%2 == 1 {
				med = avail[len(avail)/2]
			} else {
				med = (avail[len(avail)/2-1] + avail[len(avail)/2]) / 2
			}
		}
		filled := make(map[string]float64, len(keys))
		for _, s := range keys {
			if has(vals[s]) {
				filled[s] = get(vals[s])
			} else {
				filled[s] = med
			}
		}
		sort.SliceStable(keys, func(i, j int) bool {
			vi, vj := filled[keys[i]], filled[keys[j]]
			if vi != vj {
				return vi < vj
			}
			return keys[i] < keys[j]
		})
		m := make(map[string]float64, len(keys))
		den := math.Max(float64(len(keys)-1), 1)
		for rank, s := range keys {
			m[s] = float64(rank) / den * 100
		}
		return m
	}
	tb.ret1 = rankPct(func(v *symVals) float64 { return v.r1 }, func(v *symVals) bool { return v.hasR1 })
	tb.ret24 = rankPct(func(v *symVals) float64 { return v.r24 }, func(v *symVals) bool { return v.hasR24 })
	tb.vol24 = rankPct(func(v *symVals) float64 { return v.v24 }, func(v *symVals) bool { return true })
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

// CSStatus 截面表就绪状态（对齐训练端 feat_zero / cross_dims 缺失语义）
type CSStatus struct {
	Ready      bool // 排名表已从足够大的 universe 算出
	UniverseN  int  // 参与排名的币数
	InUniverse bool // 查询币是否在排名表内
}

// csReadyMinUniverse: 训练端 init_cross 用 CACHE_1H 全池(~410)。
// 实盘 CS-Universe 名单同源；扫描池-only 旧口径曾把分母打歪。
// 表内币数过少时视为未就绪，禁止用退化截面特征开新仓。
//
// [2026-09-25 2-2] 50 → 390。50 是"能算出数"的口径，不是"算得准"的口径：
//   百分位是相对量 —— 50 币池里排第 25 名 = 50 分位，410 币池里排第 25 名 = 6 分位。
//   训练池 ~410，实盘只有 50 时喂给模型的是一个分布完全不同的输入，
//   模型照常输出一个"看起来正常"的概率，但语义已经错位。硬闸必须卡在同量级上。
//   可用 CS_READY_MIN_UNIVERSE 临时调低排障用（不建议长期 <300）。
var csReadyMinUniverse = func() int {
	if v := os.Getenv("CS_READY_MIN_UNIVERSE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 390
}()

// PurgeStaleUniverse1H 剔除「最后一根 1H bar 早于 cutoffMs」的币（退市/停更清理），
// 返回被剔除的币数。
//
// 为什么按"数据新不新鲜"清，而不是按"在不在名单里"清：cs1H 的契约是
// 扫描池 ∪ CS名单 的并集（engine.go 与 cs_universe.go 两个调用方各喂一部分），
// 用任一方的名单做 keep 都会把另一方的币误删。
// 停更的币危害明确：它一直拿几小时前的 r1/r24 参与排名，和实时值混在同一个
// 分母里 —— 排名池既是错的，规模也是虚的。
func PurgeStaleUniverse1H(cutoffMs int64) int {
	csMu.Lock()
	defer csMu.Unlock()
	n := 0
	for sym, cs := range cs1H {
		if len(cs) == 0 {
			delete(cs1H, sym)
			n++
			continue
		}
		if cs[len(cs)-1].Ts < cutoffMs {
			delete(cs1H, sym)
			n++
		}
	}
	if n > 0 {
		csDirty = true
	}
	return n
}

// GetCSCTX 返回 sym 的 CS 三维 (百分位) + CTX 三维。
// 缺席币 CS=(0,0,0)，与训练端 ml_train_v6.py feat_zero/cross_dims 一致
// （row_of.get(sym) is None → np.zeros；不是中性 50）。
func GetCSCTX(sym string, nowMs int64) (cs [3]float64, ctx [3]float64) {
	cs, ctx, _ = GetCSCTXEx(sym, nowMs)
	return
}

// GetCSCTXEx 同 GetCSCTX，并返回截面表就绪状态，供入场路径硬闸使用。
func GetCSCTXEx(sym string, nowMs int64) (cs [3]float64, ctx [3]float64, st CSStatus) {
	hour := lastClosedHour(nowMs)
	csMu.Lock()
	defer csMu.Unlock()
	tb := ensureTables(hour)
	if tb == nil {
		return cs, ctx, CSStatus{}
	}
	st.UniverseN = len(tb.ret1)
	st.Ready = st.UniverseN >= csReadyMinUniverse
	if r, ok := tb.ret1[sym]; ok {
		cs[0] = r
		st.InUniverse = true
	} else {
		cs[0] = 0
	}
	if r, ok := tb.ret24[sym]; ok {
		cs[1] = r
	} else {
		cs[1] = 0
	}
	if r, ok := tb.vol24[sym]; ok {
		cs[2] = r
	} else {
		cs[2] = 0
	}
	ctx[0], ctx[1], ctx[2] = tb.btcR1, tb.btcR24, tb.breadth
	return cs, ctx, st
}

// CSReadyMinUniverse 当前就绪闸阈值（供日志打印，避免排障时刻把 390 写死成字面量）。
func CSReadyMinUniverse() int { return csReadyMinUniverse }

// CSUniverseSnapshot 仅查询就绪状态，不改 CS 填值语义。
func CSUniverseSnapshot(nowMs int64) CSStatus {
	_, _, st := GetCSCTXEx("", nowMs)
	return st
}

