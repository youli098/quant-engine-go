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
	Symbol  string
	Entry   string
	Side    string
	PnL     float64
	PnLPct  float64
}

func main() {
	dir := `C:\Users\A\Desktop\text\quant-engine-go-v2-refactor`

	trades := []Trade{
		// 亏损
		{"BB-USDT-SWAP", "2026-09-28 23:06:52", "sell", -3.046, -6.10},
		{"ONE-USDT-SWAP", "2026-09-28 23:14:12", "sell", -1.379, -3.41},
		{"NMR-USDT-SWAP", "2026-09-29 02:39:17", "sell", -3.108, -8.51},
		{"NMR-USDT-SWAP", "2026-09-29 06:18:37", "sell", -2.870, -8.13},
		{"STRC-USDT-SWAP", "2026-09-28 22:39:50", "sell", -0.209, -0.30},
		{"GRT-USDT-SWAP", "2026-09-29 03:15:09", "sell", -0.166, -0.31},
		{"ISRG-USDT-SWAP", "2026-09-28 22:39:26", "sell", -0.038, -0.23},
		// 盈利
		{"GRAM-USDT-SWAP", "2026-09-28 22:38:40", "sell", 0.492, 0.56},
		{"ONE-USDT-SWAP", "2026-09-28 22:38:45", "sell", 1.433, 2.00},
		{"KIOXIA-USDT-SWAP", "2026-09-28 22:38:51", "sell", 0.871, 2.93},
		{"GRT-USDT-SWAP", "2026-09-28 22:43:24", "sell", 0.372, 0.95},
		{"HBAR-USDT-SWAP", "2026-09-29 02:17:39", "sell", 1.751, 5.03},
		{"GRAM-USDT-SWAP", "2026-09-29 03:10:24", "sell", 1.825, 3.12},
		{"ONE-USDT-SWAP", "2026-09-29 06:41:12", "sell", 0, 0}, // 当前持仓
	}

	// 加载 1H 和 5m 缓存
	var c1h map[string][]Candle
	for _, bar := range []string{"1h", "5m"} {
		path := filepath.Join(dir, "cache_"+bar+".gob")
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		var cd cacheDump
		if err := gob.NewDecoder(f).Decode(&cd); err != nil {
			f.Close()
			continue
		}
		f.Close()
		if bar == "1h" {
			c1h = cd.Data
		}
	}

	fmt.Println("=== 每笔交易开仓时的市场特征 ===")
	fmt.Printf("%-20s %-6s %-8s | %7s %7s %7s | %7s %7s | %5s %5s | %6s | %s\n",
		"币", "盈亏", "时间",
		"1h涨幅", "4h涨幅", "12h涨幅",
		"1hATR%", "4hATR%",
		"距高%", "距低%",
		"6h动量", "判定")
	fmt.Println("--------------------------------------------------------------------------------------------------------------------")

	for _, t := range trades {
		h1 := c1h[t.Symbol]
		if len(h1) < 13 {
			continue
		}
		entryTs := toMs(t.Entry)

		// 找 1H K 线中开仓时刻的位置
		idx := -1
		for i, c := range h1 {
			if c.Ts <= entryTs {
				idx = i
			} else {
				break
			}
		}
		if idx < 12 {
			continue
		}

		cur := h1[idx].Close
		c1 := h1[idx-1].Close
		c4 := h1[idx-4].Close
		c12 := h1[idx-12].Close

		h1Chg := (cur/c1 - 1) * 100
		h4Chg := (cur/c4 - 1) * 100
		h12Chg := (cur/c12 - 1) * 100

		// ATR (用 1h 近 14 根)
		var sumRange float64
		for i := idx - 13; i <= idx && i >= 0; i++ {
			r := (h1[i].High - h1[i].Low) / h1[i].Low * 100
			sumRange += r
		}
		atr1h := sumRange / 14

		// 4h ATR (用 1h 近 4 根合并)
		var sumRange4h float64
		for i := idx - 3; i <= idx && i >= 0; i++ {
			r := (h1[i].High - h1[i].Low) / h1[i].Low * 100
			sumRange4h += r
		}
		atr4h := sumRange4h / 4

		// 距离 12h 高低点
		var h12High, h12Low float64
		h12High = 0
		h12Low = math.MaxFloat64
		for i := idx - 12; i <= idx && i >= 0; i++ {
			if h1[i].High > h12High {
				h12High = h1[i].High
			}
			if h1[i].Low < h12Low {
				h12Low = h1[i].Low
			}
		}
		distHigh := (cur/h12High - 1) * 100
		distLow := (cur/h12Low - 1) * 100

		// 6h 动量: 最近6根 1H K 线的阳线数 - 阴线数
		mom6h := 0
		for i := idx; i > idx-6 && i >= 0; i-- {
			if h1[i].Close > h1[i].Open {
				mom6h++
			} else if h1[i].Close < h1[i].Open {
				mom6h--
			}
		}

		// 判定
		verdict := ""
		if h4Chg > 10 {
			verdict = "★4h暴涨"
		} else if h4Chg > 5 {
			verdict = "★4h大涨"
		} else if h12Chg > 15 {
			verdict = "★12h大涨"
		} else if mom6h >= 4 {
			verdict = "★连续上涨"
		} else if distHigh > -2 {
			verdict = "★贴近高点"
		} else if h4Chg < -3 {
			verdict = "顺势(下跌)"
		} else if math.Abs(h4Chg) < 1.5 {
			verdict = "盘整"
		} else {
			verdict = "正常"
		}

		hour := time.UnixMilli(entryTs).Hour()
		pnlStr := fmt.Sprintf("%.2fU", t.PnL)
		if t.PnL < -1 {
			pnlStr = fmt.Sprintf("%.2fU★", t.PnL)
		}

		symName := t.Symbol
		if len(symName) > 18 {
			symName = symName[:18]
		}
		fmt.Printf("%-20s %-6s %02d:00    | %+6.2f%% %+6.2f%% %+6.2f%% | %6.2f%% %6.2f%% | %+5.1f%% %+5.1f%% | %+5d | %s\n",
			symName, pnlStr, hour,
			h1Chg, h4Chg, h12Chg,
			atr1h, atr4h,
			distHigh, distLow,
			mom6h, verdict)
	}
}

func toMs(s string) int64 {
	t, _ := time.Parse("2006-01-02 15:04:05", s)
	return t.UnixMilli()
}
