package sim

import (
	"testing"

	"quant-engine/internal/portfolio"
	"quant-engine/internal/risk"
)

func TestRunDualBothSidesAndSlots(t *testing.T) {
	// 3 coins, 120 bars: coin0 up trend (longs win), coin1 down (shorts win), coin2 flat
	// [P2-4夹具对齐] 120>=73: chase门要求73根5m数据, 50根夹具会走数据不足fail-closed禁空
	nT, nC := 120, 3
	GV := make([][]float64, nT)
	GH := make([][]float64, nT)
	GL := make([][]float64, nT)
	GA := make([][]float64, nT)
	LV := make([][]bool, nT)
	BD := make([][]bool, nT)
	LP := make([][]float64, nT)
	SP := make([][]float64, nT)
	TL := make([]int64, nT)
	for i := 0; i < nT; i++ {
		TL[i] = int64(i) * 300000
		GV[i] = make([]float64, nC)
		GH[i] = make([]float64, nC)
		GL[i] = make([]float64, nC)
		GA[i] = make([]float64, nC)
		LV[i] = make([]bool, nC)
		BD[i] = make([]bool, nC)
		LP[i] = make([]float64, nC)
		SP[i] = make([]float64, nC)
		for j := 0; j < nC; j++ {
			GA[i][j] = 0.5
			LV[i][j] = true
			p := 100.0
			if j == 0 {
				p = 100 + float64(i) // up
				LP[i][j] = 0.9
				SP[i][j] = 0.5 // no short
			} else if j == 1 {
				p = 100 - 0.5*float64(i) // down
				SP[i][j] = 0.1 // short
				LP[i][j] = 0.5
			}
			GV[i][j] = p
			GH[i][j] = p * 1.001
			GL[i][j] = p * 0.999
		}
	}
	e := &Engine{
		Pipe: risk.NewPipeline(risk.Default()),
		PortCfg: portfolio.Default(),
		Fill: Fill{CostPct: 0.2132, Lev: 10, Stake: 0.1},
		DayCap: 30, GapBars: 6, LossN: 2, LossBars: 288,
		ThrL: 0.74, ThrS: 0.30,
		BarsL: 8, BarsS: 8,
		SLL: 8, SLS: 8, TPL: 24, TPS: 24,
	}
	rep := e.RunDual(Grid{TL: TL, LongPV: LP, ShortPV: SP, GV: GV, GH: GH, GL: GL, GATR: GA, Live: LV, Bad: BD, BtcCI: -1})
	if rep.Long.N == 0 {
		t.Fatal("expected long fills")
	}
	if rep.Short.N == 0 {
		t.Fatal("expected short fills")
	}
	if rep.Long.Pnl <= 0 {
		t.Fatalf("long should profit on uptrend, pnl=%v", rep.Long.Pnl)
	}
	if rep.Short.Pnl <= 0 {
		t.Fatalf("short should profit on downtrend, pnl=%v", rep.Short.Pnl)
	}
	if rep.Equity <= 1 {
		t.Fatalf("combined should grow, eq=%v", rep.Equity)
	}
}
