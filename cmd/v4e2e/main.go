// v4e2e: 用真实 fixture(每 bar 的基础7维 + 期望值)验证 Go 侧装配:
// ①两包权重应用 ②v4 特征 ③集成平均 —— 与 Python 逐 bar 比对
// 用法: go run ./cmd/v4e2e <fixture.json...>
package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"

	"quant-engine/internal/strategies/lr_short"
	"quant-engine/internal/strategies/lr_short/v4feat"
)

type bar5 struct {
	Ts                 int64
	Open, High, Low    float64
	Close, Volume      float64
}

type expect struct {
	Feats7 []float64 `json:"feats7"`
	F4     []float64 `json:"f4"`
	PA     float64   `json:"pA"`
	PV4    float64   `json:"pV4"`
	PBlend float64   `json:"pBlend"`
	MomOK  bool      `json:"momOK"`
}

type caseT struct {
	Ts     int64     `json:"ts"`
	C5m    [][]float64 `json:"c5m"`
	C4H    [][]float64 `json:"c4H"`
	Expect expect    `json:"expect"`
}

func main() {
	if len(os.Args) < 4 {
		fmt.Println("usage: v4e2e <packA> <packV4> <fixture.json...>")
		os.Exit(1)
	}
	pa, err := lr_short.LoadLRPack(os.Args[1])
	if err != nil {
		panic(err)
	}
	pv, err := lr_short.LoadV4Pack(os.Args[2])
	if err != nil {
		panic(err)
	}
	for _, f := range os.Args[3:] {
		b, err := os.ReadFile(f)
		if err != nil {
			panic(err)
		}
		var cases []caseT
		if err := json.Unmarshal(b, &cases); err != nil {
			panic(err)
		}
		// 从文件名提取币种
		base := f
		for i := len(f) - 1; i >= 0; i-- {
			if f[i] == '/' || f[i] == '\\' {
				base = f[i+1:]
				break
			}
		}
		sym := ""
		for i := 0; i+5 < len(base); i++ {
			if base[i:i+5] == "_5m.j" || base[i:i+5] == ".json" {
				sym = base[:i]
				break
			}
		}
		// 文件名是 e2e_<SYM>.json
		if len(base) > 4 && base[:4] == "e2e_" {
			sym = base[4 : len(base)-5]
		}
		fmt.Printf("\n=== %s (%d bars) ===\n", sym, len(cases))
		var maxA, maxV, maxB float64
		for _, c := range cases {
			var feats [7]float64
			copy(feats[:], c.Expect.Feats7)
			pA, err := pa.PredictLongLR(sym, feats)
			if err != nil {
				fmt.Println("  PredictLongLR err:", err)
				continue
			}
			f4 := [7]float64{}
			copy(f4[:], c.Expect.F4)
			pV, ok := pv.Predict(sym, feats, f4)
			if !ok {
				fmt.Println("  v4 Predict 缺该币")
				continue
			}
			blend := 0.5 * (pA + pV)
			dA, dV, dB := math.Abs(pA-c.Expect.PA), math.Abs(pV-c.Expect.PV4), math.Abs(blend-c.Expect.PBlend)
			maxA = math.Max(maxA, dA); maxV = math.Max(maxV, dV); maxB = math.Max(maxB, dB)
			fmt.Printf("  ts=%d  pA=%.12f(Δ%.1e)  pV4=%.12f(Δ%.1e)  blend=%.12f(Δ%.1e)\n",
				c.Ts, pA, dA, pV, dV, blend, dB)
		}
		fmt.Printf("  → 最大偏差: pA=%.2e pV4=%.2e blend=%.2e  判定=%s\n",
			maxA, maxV, maxB, verdict(maxA, maxV, maxB))
		// 顺带验 v4 特征在真实 c5m 上的可算性(与 Python f4 比)
		if len(cases) > 0 {
			c := cases[0]
			bars := make([]v4feat.Bar, len(c.C5m))
			for i, r := range c.C5m {
				// fixture 的第6列是 OKX 成交额(volCcyQuote) → 必须走 QuoteVol, 塞进 Volume 会算成 v*p
				bars[i] = v4feat.Bar{High: r[2], Low: r[3], Close: r[4], QuoteVol: r[5]}
			}
			if got4, ok4 := v4feat.ExtractV4(bars); ok4 {
				mx := 0.0
				for k := 0; k < 7; k++ {
					mx = math.Max(mx, math.Abs(got4[k]-c.Expect.F4[k]))
				}
				fmt.Printf("  v4 特征(400根窗口) vs Python: max|Δ|=%.2e (注: 窗口短于全序列, 预期有差异)\n", mx)
			} else {
				fmt.Println("  v4 特征: 400 根窗口不足(需 304+), 跳过")
			}
		}
	}
}

func verdict(xs ...float64) string {
	for _, x := range xs {
		if x > 1e-9 {
			return "❌"
		}
	}
	return "✅"
}