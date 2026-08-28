package trade

import (
	"testing"
	"time"

	"quant-engine/signal"
)

// TestOpenOutcome_早退也带回意图值
//
// 早退路径（满仓/冷却/黑名单）也必须返回可用的 OpenOutcome，
// 否则调用方拿零值会把日志打成「0张 0x」。
func TestOpenOutcome_早退也带回意图值(t *testing.T) {
	sig := &signal.Signal{Symbol: "X-USDT-SWAP", Direction: "sell", SLPct: 4, TPPct: 3}

	cases := []struct {
		name  string
		setup func(e *Executor)
	}{
		{"满仓", func(e *Executor) {
			e.maxPos = 1
			e.positions["OCCUPY-USDT-SWAP"] = &Position{Symbol: "OCCUPY-USDT-SWAP", Filled: true}
		}},
		{"已有持仓", func(e *Executor) {
			e.positions[sig.Symbol] = &Position{Symbol: sig.Symbol, Filled: true}
		}},
		{"冷却中", func(e *Executor) {
			e.cooldowns[sig.Symbol] = time.Now().Add(10 * time.Minute)
		}},
		{"黑名单", func(e *Executor) {
			e.blacklist[sig.Symbol] = time.Now().Add(1 * time.Hour)
		}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := &Executor{
				positions: map[string]*Position{},
				cooldowns: map[string]time.Time{},
				blacklist: map[string]time.Time{},
				maxPos:    4,
			}
			c.setup(e)

			out, err := e.OpenPosition(sig, 14, 7.5, 4, 3, 100)
			if err == nil {
				t.Fatalf("%s 应报错", c.name)
			}
			if out.Size != 7.5 || out.Leverage != 14 || out.SLPct != 4 {
				t.Fatalf("早退时应回填意图值 {7.5 14 4}，实际 %+v", out)
			}
		})
	}
}
