//go:build ignore

package main

import (
	"encoding/gob"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"
)

type Candle struct {
	Ts    int64
	Open  float64
	High  float64
	Low   float64
	Close float64
	Vol   float64
}

type cacheDump struct {
	SavedAt int64
	Bar     string
	Data    map[string][]Candle
}

type Trade struct {
	Symbol   string
	EntryTs  int64
	Side     string // sell/buy
	PnL      float64
	PnLPct   float64
}

func main() {
	dir := `C:\Users\A\Desktop\text\quant-engine-go-v2-refactor`

	// 实盘交易 (重构项目 14 笔 + 原始项目 30 笔)
	trades := []Trade{
		// 重构项目
		{"GRAM-USDT-SWAP", toMs("2026-09-28 22:38:40"), "sell", 0.492, 0.56},
		{"ONE-USDT-SWAP", toMs("2026-09-28 22:38:45"), "sell", 1.433, 2.00},
		{"KIOXIA-USDT-SWAP", toMs("2026-09-28 22:38:51"), "sell", 0.871, 2.93},
		{"ISRG-USDT-SWAP", toMs("2026-09-28 22:39:26"), "sell", -0.038, -0.23},
		{"STRC-USDT-SWAP", toMs("2026-09-28 22:39:50"), "sell", -0.209, -0.30},
		{"GRT-USDT-SWAP", toMs("2026-09-28 22:43:24"), "sell", 0.372, 0.95},
		{"BB-USDT-SWAP", toMs("2026-09-28 23:06:52"), "sell", -3.046, -6.10},
		{"ONE-USDT-SWAP", toMs("2026-09-28 23:14:12"), "sell", -1.379, -3.41},
		{"HBAR-USDT-SWAP", toMs("2026-09-29 02:17:39"), "sell", 1.751, 5.03},
		{"NMR-USDT-SWAP", toMs("2026-09-29 02:39:17"), "sell", -3.108, -8.51},
		{"STRC-USDT-SWAP", toMs("2026-09-29 02:40:27"), "sell", -0.161, -0.23},
		{"GRAM-USDT-SWAP", toMs("2026-09-29 03:10:24"), "sell", 1.825, 3.12},
		{"GRT-USDT-SWAP", toMs("2026-09-29 03:15:09"), "sell", -0.166, -0.31},
		{"NMR-USDT-SWAP", toMs("2026-09-29 06:18:37"), "sell", -2.870, -8.13},
	}

	// 加载 1H 缓存 (看趋势)
	path := filepath.Join(dir, "cache_1h.gob")
	f, err := os.Open(path)
	if err != nil {
		fmt.Println("open:", err)
		return
	}
	var cd cacheDump
	if err := gob.NewDecoder(f).Decode(&cd); err != nil {
		fmt.Println("decode:", err)
		f.Close()
		return
	}
	f.Close()

	fmt.Printf("1H cache: %d coins, saved=%v\n", len(cd.Data), time.Unix(cd.SavedAt, 0))

	// 分析每笔交易的开仓时市场状态
	fmt.Printf("\n%-20s %-5s %-12s %6s | %8s %8s %8s %8s | %6s %6s | %s\n",
		"币", "方向", "开仓时间", "盈亏%",
		"1h涨幅", "4h涨幅", "1h波动", "位置%",
		"1h动量", "6h动量", "判定")
	fmt.Println("----------------------------------------------------------------------------------------------------------")

	type result struct {
		trade      Trade
		h1Change   float64 // 开仓前1小时涨跌幅
		h4Change   float64 // 开仓前4小时涨跌幅
		h1Range    float64 // 开仓前1小时振幅
		posIn6h    float64 // 在6h高低点中的位置 (0=低点 1=高点)
		mom1h      float64 // 1h动量 (连续同向K线数)
		mom6h      float64 // 6h动量
		verdict    string
	}

	var results []result
	for _, t := range trades {
		candles := cd.Data[t.Symbol]
		if len(candles) == 0 {
			continue
		}

		// 找开仓时刻对应的 K 线
		idx := -1
		for i, c := range candles {
			if c.Ts <= t.EntryTs {
				idx = i
			} else {
				break
			}
		}
		if idx < 4 {
			continue
		}

		// 开仓前 1h 涨跌幅 (前一根K线 vs 开仓时刻)
		c0 := candles[idx].Close   // 开仓时刻的K线
		c1 := candles[idx-1].Close // 1h前
		c4 := candles[idx-4].Close // 4h前
		c6 := candles[idx-6].Close // 6h前

		h1Chg := (c0/c1 - 1) * 100
		h4Chg := (c0/c4 - 1) * 100
		_ = c6

		// 1h 振幅 (最近一根K线)
		k := candles[idx]
		h1Range := (k.High - k.Low) / k.Low * 100

		// 在6h高低点中的位置
		var h6High, h6Low float64
		h6High = 0
		h6Low = math.MaxFloat64
		for i := idx - 6; i <= idx && i >= 0; i++ {
			if candles[i].High > h6High {
				h6High = candles[i].High
			}
			if candles[i].Low < h6Low {
				h6Low = candles[i].Low
			}
		}
		posIn6h := 0.0
		if h6High > h6Low {
			posIn6h = (c0 - h6Low) / (h6High - h6Low) * 100
		}

		// 1h 动量: 最近3根K线同向计数
		mom1h := 0.0
		for i := idx; i > idx-3 && i > 0; i-- {
			if candles[i].Close > candles[i].Open {
				mom1h++
			} else if candles[i].Close < candles[i].Open {
				mom1h--
			}
		}

		// 6h 动量
		mom6h := 0.0
		for i := idx; i > idx-6 && i > 0; i-- {
			if candles[i].Close > candles[i].Open {
				mom6h++
			} else if candles[i].Close < candles[i].Open {
				mom6h--
			}
		}

		// 判定
		verdict := ""
		if t.Side == "sell" {
			if h1Chg > 3 {
				verdict = "逆势做空(暴涨)"
			} else if h1Chg > 1 {
				verdict = "逆势做空(上涨)"
			} else if mom1h >= 2 {
				verdict = "逆势做空(连涨)"
			} else if posIn6h > 80 {
				verdict = "高位做空"
			} else if h1Chg < -1 {
				verdict = "顺势做空"
			} else {
				verdict = "中性做空"
			}
		}

		r := result{t, h1Chg, h4Chg, h1Range, posIn6h, mom1h, mom6h, verdict}
		results = append(results, r)

		hour := time.UnixMilli(t.EntryTs).Hour()
		fmt.Printf("%-20s %-5s %02d:00 %6.2f%% | %+7.2f%% %+7.2f%% %7.2f%% %5.0f%% | %+5.0f %+5.0f | %s\n",
			t.Symbol, t.Side, hour, t.PnLPct,
			h1Chg, h4Chg, h1Range, posIn6h,
			mom1h, mom6h, verdict)
	}

	// 汇总: 按"判定"分组
	fmt.Println("\n=== 按市场状态分组 ===")
	groups := map[string][]float64{}
	for _, r := range results {
		groups[r.verdict] = append(groups[r.verdict], r.trade.PnL)
	}
	for g, pnls := range groups {
		total := 0.0
		wins := 0
		for _, p := range pnls {
			total += p
			if p > 0 {
				wins++
			}
		}
		fmt.Printf("  %-20s %2d笔 胜率%d%% 盈亏%+.2fU\n", g, len(pnls), wins*100/len(pnls), total)
	}

	// 汇总: 按小时分组
	fmt.Println("\n=== 按开仓小时分组 ===")
	hourGroups := map[int][]float64{}
	for _, r := range results {
		h := time.UnixMilli(r.trade.EntryTs).Hour()
		hourGroups[h] = append(hourGroups[h], r.trade.PnL)
	}
	for h := 0; h < 24; h++ {
		pnls, ok := hourGroups[h]
		if !ok {
			continue
		}
		total := 0.0
		wins := 0
		for _, p := range pnls {
			total += p
			if p > 0 {
				wins++
			}
		}
		fmt.Printf("  %02d:00  %2d笔 胜率%d%% 盈亏%+.2fU\n", h, len(pnls), wins*100/len(pnls), total)
	}

	// 汇总: 按 1h 涨幅分组
	fmt.Println("\n=== 按开仓前1h涨幅分组 ===")
	_buckets := []struct {
		label string
		lo, hi float64
	}{
		{"暴涨(>5%)", 5, 1000},
		{"上涨(2-5%)", 2, 5},
		{"微涨(0-2%)", 0, 2},
		{"微跌(-2-0%)", -2, 0},
		{"下跌(<-2%)", -1000, -2},
	}
	for _, b := range _buckets {
		var pnls []float64
		for _, r := range results {
			if r.h1Change >= b.lo && r.h1Change < b.hi {
				pnls = append(pnls, r.trade.PnL)
			}
		}
		if len(pnls) == 0 {
			continue
		}
		total := 0.0
		wins := 0
		for _, p := range pnls {
			total += p
			if p > 0 {
				wins++
			}
		}
		fmt.Printf("  %-15s %2d笔 胜率%d%% 盈亏%+.2fU\n", b.label, len(pnls), wins*100/len(pnls), total)
	}
}

func toMs(s string) int64 {
	t, _ := time.Parse("2006-01-02 15:04:05", s)
	return t.UnixMilli()
}
