package risk

import (
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// [10-08 usOpenDstGate] 冬夏令自动切换晚间闸
func TestUsOpenDstGate(t *testing.T) {
	g := usOpenDstGate{summer: "21:20-06:00", winter: "22:20-06:00", weekend: "23:00-06:00"}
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
		{"冬令21:30 窗外放(冬窗22:20才关)", bj(11, 16, 21, 30), true}, // 11-16=周一
		{"冬令22:30 窗内禁", bj(11, 16, 22, 30), false}, // 周一冬令窗
		{"夏令凌晨3点 窗内禁", bj(10, 16, 3, 0), false},
		{"夏令06:00整 窗外放", bj(10, 16, 6, 0), true},
		{"冬令06:00整 窗外放", bj(11, 17, 6, 0), true}, // 周二早
		{"DST切换日(11-01)后=冬令", bj(11, 2, 21, 30), true},
	}
	for _, c := range cases {
		allow, _ := g.Allow(sig, st, contract.MarketCtx{NowMs: c.ms, Backtest: true})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
	// 周末窗(周六21:30=开, 23:30=禁; 周六凌晨2点=周五夜=禁)
	wcases := []struct {
		name string
		ms   int64
		want bool
	}{
		{"周六21:30 周末窗外放", bj(10, 17, 21, 30), true},
		{"周六22:30 放", bj(10, 17, 22, 30), true},
		{"周六23:30 周末窗内禁", bj(10, 17, 23, 30), false},
		{"周六凌晨2点(周五夜) 禁", bj(10, 18, 2, 0), false},
		{"周日23:30 禁", bj(10, 18, 23, 30), false},
	}
	for _, c := range wcases {
		allow, _ := g.Allow(sig, st, contract.MarketCtx{NowMs: c.ms, Backtest: true})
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

// [10-09回归] 真实配置(三窗统一23:00-06:00)行为钉子: 22点开/23点整禁/02点禁/06点整开
func TestUsOpenDstGateRealSpecs(t *testing.T) {
	g := usOpenDstGate{summer: "23:00-06:00", winter: "23:00-06:00", weekend: "23:00-06:00"}
	bj := func(y int, mo time.Month, d, h, m int) int64 {
		return time.Date(y, mo, d, h, m, 0, 0, AsiaShanghai).UnixMilli()
	}
	cases := []struct {
		name string
		ms   int64
		want bool
	}{
		{"工作日21:53开(周四)", bj(2026, 10, 8, 21, 53), true},
		{"工作日22:00开", bj(2026, 10, 8, 22, 0), true},
		{"工作日23:00整禁", bj(2026, 10, 8, 23, 0), false},
		{"工作日02:00禁", bj(2026, 10, 9, 2, 0), false},
		{"工作日06:00整开", bj(2026, 10, 9, 6, 0), true},
		{"周末22:00开(周六)", bj(2026, 10, 10, 22, 0), true},
		{"周末23:00禁(周六)", bj(2026, 10, 10, 23, 0), false},
		{"冬令期也一致(11-16周一22:00开)", bj(2026, 11, 16, 22, 0), true},
	}
	for _, c := range cases {
		allow, _ := g.Allow(&contract.Signal{Symbol: "MAGIC-USDT-SWAP", Side: contract.SideSell}, &PortfolioState{}, contract.MarketCtx{NowMs: c.ms, Backtest: true})
		if allow != c.want {
			t.Fatalf("%s: got %v want %v", c.name, allow, c.want)
		}
	}
}
