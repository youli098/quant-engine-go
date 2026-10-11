// cmd/lrparity — LR 模型 parity 重放工具 (只读; 不改动任何现有代码).
//
// 从 5m/4H K 线数据重建 ctx, 调用 signal.ExtractLRFeatures + signal.LoadLRPack(...).PredictLongLR,
// 输出指定 (symbol, timestamp) 的 p 值; 全池中位动量按 engine/pool_mom.go 语义在 419 币池上重算.
//
// 用法: lrparity -config queries.json -out result.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"quant-engine/okx"
	"quant-engine/signal"
)

type query struct {
	Id     int    `json:"id"`
	Sym    string `json:"sym"`
	NowMs  int64  `json:"now_ms"`
	Offset int    `json:"offset"` // bar 偏移 (×5m), 由调用方逐个展开
}

type configQ struct {
	Pack    string  `json:"pack"`
	C5mDirs []string `json:"c5m_dirs"`
	C4hDirs []string `json:"c4h_dirs"`
	Queries []query `json:"queries"`
}

type outQ struct {
	Id     int        `json:"id"`
	Sym    string     `json:"sym"`
	NowMs  int64      `json:"now_ms"`
	Offset int        `json:"offset"`
	Ok     bool       `json:"ok"`
	Reason string     `json:"reason,omitempty"`
	P      float64    `json:"p"`
	Feats  [7]float64 `json:"feats"`
	PoolN  [3]int     `json:"pool_n"`
	Pool   [3]float64 `json:"pool"`
}

// rawFile 与 rawRow: OKX 9 字段行 (ts 数字 + 字符串价格) 或聚合 [ts, close] 二元行.
type rawFile struct {
	Rows []rawRow `json:"rows"`
}
type rawRow []json.RawMessage

func (r rawRow) ts() (int64, error) {
	s := strings.Trim(string(r[0]), `"`)
	return strconv.ParseInt(s, 10, 64)
}

func (r rawRow) fv(i int) (float64, error) {
	if i >= len(r) {
		return 0, fmt.Errorf("field %d missing", i)
	}
	s := strings.Trim(string(r[i]), `"`)
	return strconv.ParseFloat(s, 64)
}

// loadSeries 合并多个目录下的 <sym>_5m.json / <sym>_4h.json, 按 ts 去重升序.
func loadSeries(dirs []string, sym, suffix string) ([]okx.Candle, error) {
	byTs := map[int64]okx.Candle{}
	for _, d := range dirs {
		b, err := os.ReadFile(d + "/" + sym + suffix)
		if err != nil {
			continue
		}
		var f rawFile
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("%s/%s%s 解析失败: %w", d, sym, suffix, err)
		}
		for _, r := range f.Rows {
			ts, err := r.ts()
			if err != nil {
				continue
			}
			c := okx.Candle{Ts: ts}
			if len(r) >= 9 {
				c.Open, _ = r.fv(1)
				c.High, _ = r.fv(2)
				c.Low, _ = r.fv(3)
				c.Close, _ = r.fv(4)
				c.Volume, _ = r.fv(5)
			} else {
				c.Close, _ = r.fv(1)
			}
			byTs[ts] = c
		}
	}
	if len(byTs) == 0 {
		return nil, fmt.Errorf("%s%s 无数据", sym, suffix)
	}
	out := make([]okx.Candle, 0, len(byTs))
	for _, c := range byTs {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ts < out[j].Ts })
	return out, nil
}

// poolMedian engine/pool_mom.go 语义: 每币取最后一根 Ts <= nowMs-4h 的已收盘 4H bar,
// 需 j>=18; 每 lag 独立收集有效值 (base>0 && close>0), numpy.median 语义, 空集→0.
func poolMedian(all map[string][]okx.Candle, nowMs int64) (med [3]float64, cnt [3]int) {
	lags := [3]int{1, 6, 18}
	cut := nowMs - 4*3600000
	cols := [3][]float64{{}, {}, {}}
	for _, c4H := range all {
		if len(c4H) < 19 {
			continue
		}
		j := sort.Search(len(c4H), func(k int) bool { return c4H[k].Ts > cut }) - 1
		if j < 18 {
			continue
		}
		for pi, lag := range lags {
			base := c4H[j-lag].Close
			if base > 0 && c4H[j].Close > 0 {
				cols[pi] = append(cols[pi], (c4H[j].Close/base-1.0)*100.0)
			}
		}
	}
	for pi := range cols {
		cnt[pi] = len(cols[pi])
		med[pi] = median(cols[pi])
	}
	return med, cnt
}

// median numpy.median 语义 (与 engine/pool_mom.go median 一致)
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

func main() {
	cfgPath := flag.String("config", "", "queries.json")
	outPath := flag.String("out", "result.json", "输出 json")
	flag.Parse()

	b, err := os.ReadFile(*cfgPath)
	if err != nil {
		panic(err)
	}
	var cfg configQ
	if err := json.Unmarshal(b, &cfg); err != nil {
		panic(err)
	}
	pack, err := signal.LoadLRPack(cfg.Pack)
	if err != nil {
		panic(err)
	}

	// 全池 4H (pack 币序全集, engine warmupCache 同口径)
	all4h := map[string][]okx.Candle{}
	for _, sym := range pack.CoinList() {
		cs, err := loadSeries(cfg.C4hDirs, sym, "_4h.json")
		if err != nil {
			continue
		}
		all4h[sym] = cs
	}
	fmt.Fprintf(os.Stderr, "pool 4H series: %d coins\n", len(all4h))

	// 5m 按需加载 (按 symbol 缓存)
	c5mCache := map[string][]okx.Candle{}
	get5m := func(sym string) ([]okx.Candle, error) {
		if cs, ok := c5mCache[sym]; ok {
			return cs, nil
		}
		cs, err := loadSeries(cfg.C5mDirs, sym, "_5m.json")
		if err != nil {
			return nil, err
		}
		c5mCache[sym] = cs
		return cs, nil
	}

	out := make([]outQ, 0, len(cfg.Queries))
	// [2026-10-11] 批量重放加速: 池中位/4H线按 (nowMs|sym) 缓存, 百万级查询不再逐条重算
	poolCache := map[int64]struct {
		med [3]float64
		cnt [3]int
	}{}
	c4hCache := map[string][]okx.Candle{}
	for _, q := range cfg.Queries {
		res := outQ{Id: q.Id, Sym: q.Sym, NowMs: q.NowMs, Offset: q.Offset}
		nowMs := q.NowMs
		cs, err := get5m(q.Sym)
		if err != nil {
			res.Reason = err.Error()
			out = append(out, res)
			continue
		}
		// eval = 已收盘 5m bars, 最后一根 Ts == nowMs (v2_bridge.Evaluate 同口径)
		end := sort.Search(len(cs), func(k int) bool { return cs[k].Ts > nowMs })
		eval := cs[:end]
		if len(eval) == 0 || eval[len(eval)-1].Ts != nowMs {
			res.Reason = fmt.Sprintf("no closed 5m bar at nowMs (last=%d)", func() int64 {
				if len(eval) == 0 {
					return -1
				}
				return eval[len(eval)-1].Ts
			}())
			out = append(out, res)
			continue
		}
		c4H, ok4 := c4hCache[q.Sym]
		if !ok4 {
			c4H, err = loadSeries(cfg.C4hDirs, q.Sym, "_4h.json")
			if err != nil {
				res.Reason = err.Error()
				out = append(out, res)
				continue
			}
			c4hCache[q.Sym] = c4H
		}
		pc, okp := poolCache[nowMs]
		if !okp {
			pc.med, pc.cnt = poolMedian(all4h, nowMs)
			poolCache[nowMs] = pc
		}
		res.PoolN = pc.cnt
		res.Pool = pc.med
		feats, ok := signal.ExtractLRFeatures(eval, c4H, nowMs, pc.med)
		if !ok {
			res.Reason = "ExtractLRFeatures warmup 不足"
			out = append(out, res)
			continue
		}
		res.Feats = feats
		p, err := pack.PredictLongLR(q.Sym, feats)
		if err != nil {
			res.Reason = err.Error()
			out = append(out, res)
			continue
		}
		res.P = p
		res.Ok = true
		out = append(out, res)
	}

	ob, err := json.Marshal(out)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(*outPath, ob, 0644); err != nil {
		panic(err)
	}
	fmt.Fprintf(os.Stderr, "wrote %d results -> %s\n", len(out), *outPath)
}
