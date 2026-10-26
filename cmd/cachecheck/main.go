// cachecheck: 诊断 5m 磁盘缓存的两件事
//  1) QuoteVol(成交额) 填充率 —— 0 会回退成 张数*价, 与训练口径不一致
//  2) 每个币末根 K 线的时间年龄 —— 判断"陈旧"是数据源问题还是刷新没覆盖
package main

import (
	"encoding/gob"
	"fmt"
	"os"
	"sort"
	"time"

	"quant-engine/okx"
)

func main() {
	f, err := os.Open(os.Args[1])
	if err != nil {
		panic(err)
	}
	defer f.Close()
	var dump struct {
		SavedAt int64
		Bar     string
		Data    map[string][]okx.Candle
	}
	if err := gob.NewDecoder(f).Decode(&dump); err != nil {
		panic(err)
	}
	nowMs := time.Now().UnixMilli()
	nCoin, nBar, nQv := 0, 0, 0
	freshN, staleN, bad300N := 0, 0, 0
	type row struct {
		sym      string
		ageMin   float64
		fillLast int
		total    int
	}
	var staleRows []row
	for s, cs := range dump.Data {
		nCoin++
		n := len(cs)
		nBar += n
		fill, bad := 0, 0
		for i, c := range cs {
			if c.QuoteVol > 0 {
				nQv++
			}
			if i >= n-300 {
				if c.QuoteVol > 0 {
					fill++
				} else {
					bad++
				}
			}
		}
		if bad > 0 {
			bad300N++
		}
		if n == 0 {
			continue
		}
		ageMin := float64(nowMs-cs[n-1].Ts) / 60000.0
		if ageMin > 15 {
			staleN++
			staleRows = append(staleRows, row{s, ageMin, fill, n})
		} else {
			freshN++
		}
	}
	sort.Slice(staleRows, func(i, j int) bool { return staleRows[i].ageMin > staleRows[j].ageMin })
	fmt.Printf("缓存 bar=%s 保存于 %s\n", dump.Bar, time.UnixMilli(dump.SavedAt).Format("01-02 15:04:05"))
	fmt.Printf("币=%d 总bar=%d QuoteVol>0=%.2f%%\n", nCoin, nBar, 100*float64(nQv)/float64(nBar))
	fmt.Printf("末根新鲜(<15min)=%d 陈旧=%d | 末300根有QuoteVol缺的币=%d\n", freshN, staleN, bad300N)
	for i, r := range staleRows {
		if i >= 8 {
			break
		}
		fmt.Printf("  [陈旧] %-22s 末根 %7.1f 分钟前  末300根填充=%d/%d\n", r.sym, r.ageMin, r.fillLast, min(300, r.total))
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}