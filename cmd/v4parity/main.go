// v4parity: 输出某币全序列的 7 维 v4 特征(CSV), 供与 Python 逐值对拍
// 用法: go run ./cmd/v4parity <5m_json> <out_csv> [step]
package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"quant-engine/internal/strategies/lr_short/v4feat"
)

type raw struct {
	Rows [][]interface{} `json:"rows"`
}

func main() {
	if len(os.Args) < 3 {
		fmt.Println("usage: v4parity <5m_json> <out_csv> [step]")
		os.Exit(1)
	}
	b, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	var r raw
	if err := json.Unmarshal(b, &r); err != nil {
		panic(err)
	}
	bars := make([]v4feat.Bar, 0, len(r.Rows))
	ts := make([]int64, 0, len(r.Rows))
	for _, row := range r.Rows {
		if len(row) < 6 {
			continue
		}
		// 跳过未收盘(最后一列 false/0)
		last := fmt.Sprint(row[len(row)-1])
		if last == "false" || last == "False" || last == "0" {
			continue
		}
		f := func(i int) float64 { v, _ := strconv.ParseFloat(fmt.Sprint(row[i]), 64); return v }
		qv := 0.0
		if len(row) > 7 {
			qv = f(7)
		}
		bars = append(bars, v4feat.Bar{High: f(2), Low: f(3), Close: f(4), Volume: f(5), QuoteVol: qv})
		ts = append(ts, int64(f(0)))
	}
	feats, ok := v4feat.ExtractV4Series(bars)
	step := 1
	if len(os.Args) > 3 {
		step, _ = strconv.Atoi(os.Args[3])
	}
	f, err := os.Create(os.Args[2])
	if err != nil {
		panic(err)
	}
	defer f.Close()
	w := csv.NewWriter(f)
	defer w.Flush()
	w.Write([]string{"ts", "ok", "hi_ratio", "lo_ratio", "vchg", "vol_dir", "wick_net", "adx14", "bbw"})
	for i := 0; i < len(bars); i += step {
		if i%step != 0 {
			continue
		}
		row := []string{strconv.FormatInt(ts[i], 10), strconv.FormatBool(ok[i])}
		for k := 0; k < 7; k++ {
			row = append(row, strconv.FormatFloat(feats[k][i], 'g', 17, 64))
		}
		w.Write(row)
	}
	fmt.Printf("bars=%d 输出=%s step=%d\n", len(bars), os.Args[2], step)
}
