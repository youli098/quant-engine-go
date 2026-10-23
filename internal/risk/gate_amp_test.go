package risk

// gate_amp_test.go — 振幅闸行为级测试(2026-10-23)
// 覆盖: 拒绝/放行边界、fail-open(数据不足/非法)、开关语义、只读不写。

import (
	"strings"
	"testing"

	"quant-engine/internal/contract"
)

func mkBars(h, l, c float64, n int) []contract.OHLC {
	out := make([]contract.OHLC, n)
	for i := range out {
		out[i] = contract.OHLC{Ts: int64(i) * 300000, Open: c, High: h, Low: l, Close: c, Volume: 1}
	}
	return out
}

func ampSellSig() *contract.Signal {
	return &contract.Signal{Symbol: "TEST-USDT-SWAP", Side: contract.SideSell, Strategy: "lr_short"}
}

func ampBuySig() *contract.Signal {
	return &contract.Signal{Symbol: "TEST-USDT-SWAP", Side: contract.SideBuy, Strategy: "lr_long"}
}

// 振幅 = (1.0-0.99)/1.0*100 = 1.0% , 阈值 0.9% -> 应放行
func TestAmpGate_振幅够放行(t *testing.T) {
	g := ampGate{on: true, minPct: 0.9}
	cs := mkBars(1.0, 0.99, 1.0, 50) // 振幅 1.00%
	ok, why := g.Allow(ampSellSig(), nil, contract.MarketCtx{C5m: cs})
	if !ok {
		t.Fatalf("振幅1.00%% >= 0.90%% 应放行, 实际拒绝: %s", why)
	}
	if ok, _ := g.Allow(ampBuySig(), nil, contract.MarketCtx{C5m: cs}); !ok {
		t.Fatal("多头也应放行(闸不分方向)")
	}
}

// 振幅 = (1.0-0.995)/1.0*100 = 0.5% , 阈值 0.9% -> 应拒绝
func TestAmpGate_振幅不足拒绝(t *testing.T) {
	g := ampGate{on: true, minPct: 0.9}
	cs := mkBars(1.0, 0.995, 1.0, 50)
	ok, why := g.Allow(ampSellSig(), nil, contract.MarketCtx{C5m: cs})
	if ok {
		t.Fatal("振幅0.50% < 0.90% 应拒绝, 实际放行")
	}
	if !strings.Contains(why, "amp_min") {
		t.Fatalf("拒绝原因应含 amp_min, 实际: %q", why)
	}
	if !strings.Contains(why, "振幅") {
		t.Fatalf("拒绝原因应含中文说明, 实际: %q", why)
	}
	// 空单同样被拦(多空都拦)
	if ok, _ := g.Allow(ampBuySig(), nil, contract.MarketCtx{C5m: cs}); ok {
		t.Fatal("多头也应被拦")
	}
}

// 边界: 振幅恰好等于阈值 -> 放行(语义: < 才拦, 与回测 amp>=thr 保留一致)
func TestAmpGate_边界等于阈值放行(t *testing.T) {
	g := ampGate{on: true, minPct: 0.5}
	cs := mkBars(1.0, 0.995, 1.0, 50) // 恰好 0.5%
	ok, why := g.Allow(ampSellSig(), nil, contract.MarketCtx{C5m: cs})
	if !ok {
		t.Fatalf("振幅==阈值应放行(严格小于才拦), 实际拒绝: %s", why)
	}
}

// fail-open: 空 K 线 / Close<=0 / High<Low 一律放行
func TestAmpGate_数据非法failOpen(t *testing.T) {
	g := ampGate{on: true, minPct: 0.9}
	cases := []struct {
		name string
		cs   []contract.OHLC
	}{
		{"空序列", nil},
		{"零长度", []contract.OHLC{}},
		{"Close为0", []contract.OHLC{{Ts: 1, High: 1, Low: 0.9, Close: 0}}},
		{"High<Low", []contract.OHLC{{Ts: 1, High: 0.9, Low: 1.0, Close: 1}}},
		{"Close为负", []contract.OHLC{{Ts: 1, High: 1, Low: 0.9, Close: -1}}},
	}
	for _, c := range cases {
		if ok, why := g.Allow(ampSellSig(), nil, contract.MarketCtx{C5m: c.cs}); !ok {
			t.Fatalf("%s: 应 fail-open 放行, 实际拒绝: %s", c.name, why)
		}
	}
}

// 开关语义: off 或阈值<=0 -> 一律放行(Enabled=false, 跳过)
func TestAmpGate_关闭时放行(t *testing.T) {
	cs := mkBars(1.0, 0.995, 1.0, 50) // 振幅 0.5%, 开闸会拦
	cases := []struct {
		name string
		g    ampGate
	}{
		{"on=false", ampGate{on: false, minPct: 0.9}},
		{"阈值=0", ampGate{on: true, minPct: 0}},
		{"阈值<0", ampGate{on: true, minPct: -1}},
	}
	for _, c := range cases {
		if c.g.Enabled() {
			t.Fatalf("%s: Enabled() 应为 false", c.name)
		}
		if ok, why := c.g.Allow(ampSellSig(), nil, contract.MarketCtx{C5m: cs}); !ok {
			t.Fatalf("%s: 应放行, 实际拒绝: %s", c.name, why)
		}
	}
}

// 只读 lastBarAmpPct 取值准确性(用于回测口径对拍)
func TestLastBarAmpPct_取值(t *testing.T) {
	cases := []struct {
		hi, lo, cl float64
		want       float64
		ok         bool
	}{
		{1.0, 0.99, 1.0, 1.0, true},
		{2.0, 1.5, 2.0, 25.0, true},
		{100, 99, 100, 1.0, true},
		{1.0, 0.9, 0.0, 0, false},   // Close=0
		{0.9, 1.0, 1.0, 0, false},   // High<Low
	}
	for _, c := range cases {
		got, ok := lastBarAmpPct(mkBars(c.hi, c.lo, c.cl, 3))
		if ok != c.ok {
			t.Fatalf("H=%.2f L=%.2f C=%.2f 期望 ok=%v 实际 %v", c.hi, c.lo, c.cl, c.ok, ok)
		}
		if ok && (got < c.want-1e-9 || got > c.want+1e-9) {
			t.Fatalf("H=%.2f L=%.2f C=%.2f 期望 %.6f 实际 %.6f", c.hi, c.lo, c.cl, c.want, got)
		}
	}
}

// Name 必须是 amp_min(deploy_check 与日志依赖)
func TestAmpGate_Name(t *testing.T) {
	if n := (ampGate{}).Name(); n != "amp_min" {
		t.Fatalf("Name 应为 amp_min, 实际 %q", n)
	}
}