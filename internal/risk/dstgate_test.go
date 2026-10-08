package risk

import (
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// [10-08 usOpenDstGate] 冬夏令自动切换晚间闸
func TestUsOpenDstGate(t *testing.T) {
	g := usOpenDstGate{summer: "21:20-06:00", winter: "22:20-06:00"}
	st := &PortfolioState{}
	sig := &contract.Signal{Symbol: "X", Side: contract.SideSell}
	// 北京时间锚点: 夏令=2026-10-15(美国DST内) 冬令=2026-11-15(DST外)
	bj := func(mo, d, h, mi int) int64 {
		return time.Date(2026, time.Month(mo), d, h, mi, 0, 0, AsiaShanghai).UnixMilli()
	}
	cases := []struct {
		name           string
		ms             int64
		want           bool
	}{
		{"夏令21:30 窗内禁", bj(10, 15, 21, 30), false},
		{"夏令21:15 窗外放", bj(10, 15, 21, 15), true},
		{"冬令21:30 窗外放(冬窗22:20才关)", bj(11, 15, 21, 30), true},
		{"冬令22:30 窗内禁", bj(11, 15, 22, 30), false},
		{"夏令凌晨3点 窗内禁", bj(10, 16, 3, 0), false},
		{"夏令06:00整 窗外放", bj(10, 16, 6, 0), true},
		{"冬令06:00整 窗外放", bj(11, 16, 6, 0), true},
		{"DST切换日(11-01)后=冬令", bj(11, 2, 21, 30), true},
	}
	for _, c := range cases {
		allow, _ := g.Allow(sig, st, contract.MarketCtx{NowMs: c.ms})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
	// usDST 边界
	if !usDST(bj(10, 15, 12, 0)) {
		t.Fatal("10-15 应在夏令")
	}
	if usDST(bj(11, 15, 12, 0)) {
		t.Fatal("11-15 应在冬令")
	}
}
