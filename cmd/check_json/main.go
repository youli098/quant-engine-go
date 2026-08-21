package main

import (
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	data, err := os.ReadFile("scripts/.cache_5m_60d.json")
	if err != nil {
		panic(err)
	}
	var raw struct {
		Candles map[string]json.RawMessage `json:"candles"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		panic(err)
	}
	fmt.Printf("Total symbols: %d\n", len(raw.Candles))
	count := 0
	for sym, v := range raw.Candles {
		fmt.Printf("\n%s:\n", sym)
		var m map[string]json.RawMessage
		if err := json.Unmarshal(v, &m); err != nil {
			panic(err)
		}
		for k, vv := range m {
			fmt.Printf("  %s: len=%d, first=%s\n", k, len(vv), string(vv)[:min(80, len(vv))])
		}
		count++
		if count >= 2 {
			break
		}
	}
	_ = data
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
