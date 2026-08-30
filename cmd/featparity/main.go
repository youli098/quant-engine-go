package main

import (
	"encoding/json"
	"os"

	"quant-engine/okx"
	"quant-engine/signal"
)

type candleJSON struct {
	Ts     int64   `json:"ts"`
	Open   float64 `json:"open"`
	High   float64 `json:"high"`
	Low    float64 `json:"low"`
	Close  float64 `json:"close"`
	Volume float64 `json:"volume"`
}

// Phase 9 regression: extract 35-dim features from Go (production) code
// on the SAME candles Python feat_align consumes, then compare.
func main() {
	data, err := os.ReadFile("scripts/.featparity_input.json")
	if err != nil {
		panic(err)
	}
	var in []candleJSON
	if err := json.Unmarshal(data, &in); err != nil {
		panic(err)
	}
	candles := make([]okx.Candle, len(in))
	for i, c := range in {
		candles[i] = okx.Candle{Ts: c.Ts, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume}
	}
	f := signal.ExtractMLFeatures(candles, 0.0, 0.0)
	if f == nil {
		os.WriteFile("scripts/.featparity_go.json", []byte("null"), 0644)
		return
	}
	out := make([]float64, 35)
	for i := 0; i < 35; i++ {
		out[i] = f[i]
	}
	b, _ := json.Marshal(out)
	os.WriteFile("scripts/.featparity_go.json", b, 0644)
}
