//go:build ignore

package main

import (
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type Candle struct {
	Ts   int64
	Open float64
	High float64
	Low  float64
	Close float64
	Vol  float64
}

type cacheDump struct {
	SavedAt int64
	Bar     string
	Data    map[string][]Candle
}

func main() {
	dir := `C:\Users\A\Desktop\text\quant-engine-go-v2-refactor`

	// 目标币和时间窗口
	targets := map[string][2]int64{
		"BB-USDT-SWAP":     {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
		"ONE-USDT-SWAP":    {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
		"NMR-USDT-SWAP":    {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
		"STRC-USDT-SWAP":   {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
		"GRT-USDT-SWAP":    {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
		"HBAR-USDT-SWAP":   {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
		"GRAM-USDT-SWAP":   {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
		"KIOXIA-USDT-SWAP": {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
		"ISRG-USDT-SWAP":   {toMs("2026-09-28 18:00:00"), toMs("2026-09-29 08:00:00")},
	}

	for _, bar := range []string{"5m", "1h", "4h"} {
		path := filepath.Join(dir, "cache_"+bar+".gob")
		f, err := os.Open(path)
		if err != nil {
			fmt.Printf("skip %s: %v\n", path, err)
			continue
		}
		var cd cacheDump
		dec := gob.NewDecoder(f)
		if err := dec.Decode(&cd); err != nil {
			fmt.Printf("decode %s: %v\n", path, err)
			f.Close()
			continue
		}
		f.Close()
		fmt.Printf("=== %s: saved=%v, coins=%d ===\n", bar, time.Unix(cd.SavedAt, 0), len(cd.Data))

		for sym, win := range targets {
			candles, ok := cd.Data[sym]
			if !ok {
				continue
			}
			// 找时间窗口内的K线
			var out []Candle
			for _, c := range candles {
				if c.Ts >= win[0] && c.Ts <= win[1] {
					out = append(out, c)
				}
			}
			if len(out) == 0 {
				continue
			}
			fmt.Printf("\n%s [%s] %d candles in window\n", sym, bar, len(out))
			// 打印每根
			step := 1
			if bar == "5m" {
				step = 6 // 每30分钟一根, 30根=15小时
			}
			for i := 0; i < len(out); i += step {
				c := out[i]
				t := time.UnixMilli(c.Ts).Format("01-02 15:04")
				fmt.Printf("  %s O=%.6g H=%.6g L=%.6g C=%.6g V=%.0f\n", t, c.Open, c.High, c.Low, c.Close, c.Vol)
			}
		}
	}
}

func toMs(s string) int64 {
	t, _ := time.Parse("2006-01-02 15:04:05", s)
	return t.UnixMilli()
}
