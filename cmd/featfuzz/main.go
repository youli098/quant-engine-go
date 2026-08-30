package main

import (
	"encoding/json"
	"math/rand"
	"os"

	"quant-engine/signal"
)

type fuzzInput struct {
	Opens     []float64 `json:"opens"`
	Highs     []float64 `json:"highs"`
	Lows      []float64 `json:"lows"`
	Closes    []float64 `json:"closes"`
	Volumes   []float64 `json:"volumes"`
	Timestamps []int64  `json:"timestamps"`
	BtcCloses []float64 `json:"btc_closes"`
}

func main() {
	r := rand.New(rand.NewSource(42))
	n := 300
	in := fuzzInput{
		Opens:      make([]float64, n),
		Highs:      make([]float64, n),
		Lows:       make([]float64, n),
		Closes:     make([]float64, n),
		Volumes:    make([]float64, n),
		Timestamps: make([]int64, n),
	}
	px := 100.0
	for i := 0; i < n; i++ {
		px *= 1 + r.NormFloat64()*0.01
		c := px
		o := c * (1 + r.NormFloat64()*0.002)
		hi := o
		if c > o {
			hi = c
		}
		hi *= 1 + r.Float64()*0.003
		lo := o
		if c < o {
			lo = c
		}
		lo *= 1 - r.Float64()*0.003
		in.Closes[i] = c
		in.Opens[i] = o
		in.Highs[i] = hi
		in.Lows[i] = lo
		in.Volumes[i] = 1000 + r.Float64()*500
		in.Timestamps[i] = 1782735300000 + int64(i)*300000
	}
	m := 400
	btc := make([]float64, m)
	bp := 1000.0
	for i := 0; i < m; i++ {
		bp *= 1 + r.NormFloat64()*0.005
		btc[i] = bp
	}
	in.BtcCloses = btc

	inp, _ := json.Marshal(in)
	os.WriteFile("scripts/.featfuzz_input.json", inp, 0644)

	f := signal.ExtractMLFeatures20(in.Opens, in.Highs, in.Lows, in.Closes, in.Volumes, in.BtcCloses, in.Timestamps)
	arr := make([]float64, 20)
	for i := 0; i < 20; i++ {
		arr[i] = f[i]
	}
	out, _ := json.Marshal(arr)
	os.WriteFile("scripts/.featfuzz_go.json", out, 0644)
}
