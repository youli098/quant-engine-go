package trade

import (
	"math"
	"testing"
)

// TestPreviewFinalSLMatchesChain 对拍: previewFinalSLFrom 必须与
// clampSLTarget + slSafetyCap(OpenPosition 实仓收窄链的两个纯核)逐位一致。
func TestPreviewFinalSLMatchesChain(t *testing.T) {
	cases := []struct {
		name           string
		mmr            float64
		lev            int
		slPct          float64
		wantEffLev     int
		wantSL         float64
		wantSLTolerance float64
	}{
		// 2026-10-11 实盘三单(日志原值): MAGIC 2.63 / TIA 6.89 / CHIP 5.52
		{"MAGIC 11x mmr2% sl8", 0.02, 11, 8.0, 11, 2.6273, 0.011},
		{"TIA 9x mmr1% sl8", 0.01, 9, 8.0, 9, 6.8944, 0.011},
		{"CHIP 8x mmr2% sl8", 0.02, 8, 8.0, 8, 5.5250, 0.011},
		// 杠杆封顶: ON型 mmr3.5% 10x -> levMax=int(100/(2/0.85+300*0.035))=7
		{"ON型 10x mmr3.5% 封顶7x", 0.035, 10, 8.0, 7, 3.2179, 0.011},
		// mmr=0(查不到): 无封顶, 钳制链照走
		{"mmr0 10x sl5 不动", 0.0, 10, 5.0, 10, 5.0, 1e-9},
		// liqDist<=0 兜底: mmr=100% 时 levMax=int(100/302)=0 不满足>=1 → 封顶跳过,
		// liqDist=(1/5-1)×100=-80 → 兜底 0.5 (与 clampSLToLiquidation 同值)
		{"liqDist0 兜底0.5", 1.0, 5, 8.0, 5, 0.5, 1e-9},
		// 非法输入原样返回
		{"slPct0 原样", 0.02, 10, 0.0, 10, 0.0, 1e-9},
	}
	for _, c := range cases {
		effLev, got := previewFinalSLFrom(c.mmr, c.lev, c.slPct)
		if effLev != c.wantEffLev {
			t.Errorf("%s: effLev=%d want %d", c.name, effLev, c.wantEffLev)
		}
		if math.Abs(got-c.wantSL) > c.wantSLTolerance {
			t.Errorf("%s: finalSL=%.4f want %.4f(±%.3f)", c.name, got, c.wantSL, c.wantSLTolerance)
		}
		// 与实仓链纯核对拍(逐位): 同 mmr/effLev 走 clampSLTarget → slSafetyCap
		if c.lev > 0 && c.slPct > 0 {
			liqDist := (1.0/float64(effLev) - c.mmr) * 100
			if liqDist > 0 {
				want := clampSLTarget(liqDist, c.slPct)
				_, maxSL := slSafetyCap(liqDist, c.mmr)
				if want > maxSL {
					want = maxSL
				}
				if got != want {
					t.Errorf("%s: 链不一致 preview=%.10f chain=%.10f", c.name, got, want)
				}
			}
		}
	}
}

// TestPreviewFinalSLNeverWidens 单调性: 收窄链只收紧, 预演不得比输入宽。
func TestPreviewFinalSLNeverWidens(t *testing.T) {
	for _, mmr := range []float64{0.0, 0.005, 0.01, 0.02, 0.035} {
		for _, lev := range []int{3, 5, 8, 10, 11, 15, 20} {
			for _, sl := range []float64{0.5, 2.0, 5.0, 8.0, 12.0} {
				_, got := previewFinalSLFrom(mmr, lev, sl)
				if got > sl+1e-12 {
					t.Errorf("放宽了! mmr=%.3f lev=%d sl=%.2f -> %.2f", mmr, lev, sl, got)
				}
			}
		}
	}
}
