// Package portfolio — 资金槽 (architecture-flex S2.4)
package portfolio

import (
	"sort"

	"quant-engine/internal/contract"
)

type Config struct {
	MaxPos      int
	MinMargin   float64
	MinNotional float64
	MaxDynDiv   float64 // 现役公式 bal*0.95/1.5
	PerPosFloor float64 // 1.5
}

func Default() Config {
	return Config{MaxPos: 5, MinMargin: 0.10, MinNotional: 5.0, MaxDynDiv: 1.5, PerPosFloor: 1.5}
}

// DynMaxPos 与现役 getDynamicMaxPos 同公式
func DynMaxPos(equity float64, cfg Config) int {
	if equity <= 0 {
		return 1
	}
	dyn := int(equity * 0.95 / cfg.PerPosFloor)
	if dyn > cfg.MaxPos {
		dyn = cfg.MaxPos
	}
	if dyn < 1 {
		dyn = 1
	}
	return dyn
}

type State struct {
	Open map[string]contract.Side
	Equity float64
	PaperBal float64
}

func NewState(equity float64) *State {
	return &State{Open: map[string]contract.Side{}, Equity: equity, PaperBal: equity}
}

// Rank 置信度降序, 同分按 symbol (稳定)
func Rank(sigs []*contract.Signal) []*contract.Signal {
	out := append([]*contract.Signal(nil), sigs...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Symbol < out[j].Symbol
	})
	return out
}

// Alloc 按排序占槽; 冲突/满仓/保证金不足则丢弃
func Alloc(sigs []*contract.Signal, st *State, cfg Config) (taken []*contract.Signal, dropped []*contract.Signal) {
	dyn := DynMaxPos(st.Equity, cfg)
	for _, s := range Rank(sigs) {
		if st.Open[s.Symbol] != "" {
			dropped = append(dropped, s)
			continue
		}
		if len(st.Open) >= dyn {
			dropped = append(dropped, s)
			continue
		}
		if st.PaperBal < cfg.MinMargin {
			dropped = append(dropped, s)
			continue
		}
		taken = append(taken, s)
		st.Open[s.Symbol] = s.Side
	}
	return taken, dropped
}
