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

type symCandles struct {
	C5m []candleJSON `json:"c5m"`
	C1h []candleJSON `json:"c1h"`
	C4h []candleJSON `json:"c4h"`
}

type inputJSON struct {
	Model   string                `json:"model"`
	Symbols map[string]symCandles `json:"symbols"`
}

// Phase 9 regression (inference parity): run the SAME trained model through Go
// production code (LoadMLEngine + ExtractMLFeatures + Predict) on the SAME candles
// Python booster.predict_proba consumes. Outputs per-symbol [long,short,hold] so the
// weekly retrain pipeline can abort deployment if Go and Python disagree.
func main() {
	data, err := os.ReadFile("scripts/.inferparity_input.json")
	if err != nil {
		panic(err)
	}
	var in inputJSON
	if err := json.Unmarshal(data, &in); err != nil {
		panic(err)
	}

	engine, err := signal.LoadMLEngine(in.Model)
	if err != nil {
		panic(err)
	}

	out := make(map[string][3]float64)
	featsOut := make(map[string][46]float64)
	for sym, rows := range in.Symbols {
		c5m := toCandles(rows.C5m)
		c1h := toCandles(rows.C1h)
		c4h := toCandles(rows.C4h)
		f := signal.ExtractMLFeatures(c5m, 0.0, 0.0, c1h, c4h)
		if f == nil {
			out[sym] = [3]float64{0, 0, 0}
			continue
		}
		featsOut[sym] = *f
		feats := make([]float64, 41)
		for i := 0; i < 41; i++ {
			feats[i] = f[i]
		}
		p := engine.Predict(feats)
		out[sym] = p
	}
	if os.Getenv("FEATS_DUMP") != "" {
		b2, _ := json.MarshalIndent(featsOut, "", " ")
		os.WriteFile("scripts/.inferparity_go_feats.json", b2, 0644)
	}

	b, _ := json.MarshalIndent(out, "", "  ")
	os.WriteFile("scripts/.inferparity_go.json", b, 0644)
}

func toCandles(rows []candleJSON) []okx.Candle {
	candles := make([]okx.Candle, len(rows))
	for i, c := range rows {
		candles[i] = okx.Candle{Ts: c.Ts, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume}
	}
	return candles
}
