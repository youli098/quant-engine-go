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

type parityInput struct {
	C5m []candleJSON `json:"c5m"`
	C1h []candleJSON `json:"c1h"`
	C4h []candleJSON `json:"c4h"`
}

// Phase 9 regression: extract 41-dim features from Go (production) code
// on the SAME candles Python feat41 consumes, then compare.
func main() {
	data, err := os.ReadFile("scripts/.featparity_input.json")
	if err != nil {
		panic(err)
	}
	var in parityInput
	if err := json.Unmarshal(data, &in); err != nil {
		panic(err)
	}
	c5m := toCandles(in.C5m)
	c1h := toCandles(in.C1h)
	c4h := toCandles(in.C4h)
	f := signal.ExtractMLFeatures(c5m, 0.0, 0.0, c1h, c4h)
	if f == nil {
		os.WriteFile("scripts/.featparity_go.json", []byte("null"), 0644)
		return
	}
	out := make([]float64, len(f))
	for i := 0; i < len(f); i++ {
		out[i] = f[i]
	}
	b, _ := json.Marshal(out)
	os.WriteFile("scripts/.featparity_go.json", b, 0644)
}

func toCandles(rows []candleJSON) []okx.Candle {
	candles := make([]okx.Candle, len(rows))
	for i, c := range rows {
		candles[i] = okx.Candle{Ts: c.Ts, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume}
	}
	return candles
}
