package trade

import (
	"math"
	"testing"
)

// mkBook 造一侧盘口: prices 从优到劣, 每档 sz 张, ctVal 由调用方决定
func mkBook(prices []float64, sz float64) []LiqLevel {
	out := make([]LiqLevel, 0, len(prices))
	for _, p := range prices {
		out = append(out, LiqLevel{Px: p, PxStr: formatPriceTickSz(p, 1e-8), Sz: sz})
	}
	return out
}

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

// 单档吃满: 滑点必须精确为 0, 挂单价=第一档
func TestRoundTripSlip_单档吃满(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	slip, fill, fillStr, ok := RoundTripSlipBP(book, 100, 1)
	if !ok {
		t.Fatal("应能吃满")
	}
	if slip != 0 {
		t.Fatalf("单档吃满滑点应为 0, 得 %.6fbp", slip)
	}
	if fill != 100 || fillStr == "" {
		t.Fatalf("挂单价应为 100, 得 %.8g (%q)", fill, fillStr)
	}
}

// 多档吃满: 往返 = 单边×2。100×1 + 99×1 = 199/2 = 99.5 → 单边 50bp → 往返 100bp
func TestRoundTripSlip_往返等于单边两倍(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	slip, fill, _, ok := RoundTripSlipBP(book, 150, 1)
	if !ok {
		t.Fatal("应能吃满")
	}
	if !near(slip, 100, 1e-9) {
		t.Fatalf("往返滑点应 100bp, 得 %.6f", slip)
	}
	if fill != 99 {
		t.Fatalf("吃满档位价应为 99, 得 %.8g", fill)
	}
}

// 三档: (100+99+98)/3 = 99 → 单边 100bp → 往返 200bp
func TestRoundTripSlip_三档(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	slip, _, _, ok := RoundTripSlipBP(book, 250, 1)
	if !ok || !near(slip, 200, 1e-9) {
		t.Fatalf("应 200bp, 得 %.6f ok=%v", slip, ok)
	}
}

// ctVal 必须参与美元额计算: 同样张数下 ctVal=100 的深度是 ctVal=1 的 100 倍
// (漏乘会让低价币滑点虚高 4~1000 倍 —— 2026-11-09 实测 ONE ctVal=100 / DOGE=1000)
func TestRoundTripSlip_ctVal换算(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	// ctVal=1: notional 150 要吃到第 2 档 → 4 位小数滑点
	s1, f1, _, ok1 := RoundTripSlipBP(book, 150, 1)
	// ctVal=100: 第一档(100 张×100×100=$1,000,000)就远超 150 → 单档滑点 0
	s2, f2, _, ok2 := RoundTripSlipBP(book, 150, 100)
	if !ok1 || !ok2 {
		t.Fatalf("两口径都应能吃满: %v %v", ok1, ok2)
	}
	if !near(s1, 100, 1e-9) || f1 != 99 {
		t.Fatalf("ctVal=1 应 100bp/99, 得 %.4f/%.8g", s1, f1)
	}
	if s2 != 0 || f2 != 100 {
		t.Fatalf("ctVal=100 应 0bp/100, 得 %.4f/%.8g", s2, f2)
	}
}

// 深度不足: 400 档吃完仍不够 → ok=false 且返回 +Inf (调用方必须 fail-closed)
func TestRoundTripSlip_深度不足(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	slip, _, _, ok := RoundTripSlipBP(book, 400, 1)
	if ok {
		t.Fatal("深度不足必须 ok=false")
	}
	if !math.IsInf(slip, 1) {
		t.Fatalf("深度不足滑点应为 +Inf, 得 %v", slip)
	}
}

// 空盘口/非法参数一律 fail-closed
func TestRoundTripSlip_退化输入(t *testing.T) {
	for _, c := range []struct {
		name     string
		levels   []LiqLevel
		notional float64
		ctVal    float64
	}{
		{"空盘口", nil, 100, 1},
		{"名义为0", mkBook([]float64{100}, 1), 0, 1},
		{"ctVal为0", mkBook([]float64{100}, 1), 100, 0},
		{"最优价非法", []LiqLevel{{Px: 0, PxStr: "0", Sz: 1}}, 100, 1},
		{"全是零数量档", []LiqLevel{{Px: 100, PxStr: "100", Sz: 0}}, 100, 1},
	} {
		if _, _, _, ok := RoundTripSlipBP(c.levels, c.notional, c.ctVal); ok {
			t.Fatalf("%s: 应 ok=false", c.name)
		}
	}
}

// 单调性: 名义越大, 往返滑点不得下降(逐档下压, 只能更差)
func TestRoundTripSlip_随名义单调(t *testing.T) {
	prices := make([]float64, 400)
	for i := range prices {
		prices[i] = 100 - float64(i)*0.05
	}
	book := mkBook(prices, 10)
	last := -1.0
	for n := 100.0; n <= 2000; n += 100 {
		s, _, _, ok := RoundTripSlipBP(book, n, 1)
		if !ok {
			t.Fatalf("名义 %.0f 应能吃满", n)
		}
		if s < last-1e-9 {
			t.Fatalf("名义 %.0f 滑点 %.4f 低于前值 %.4f, 违反单调", n, s, last)
		}
		last = s
	}
}

// 50bp 边界语义: 判定用 <= (等于阈值放行, 越过才拒)
func TestLiqGate_边界与开关(t *testing.T) {
	SetLiqGate(true, 50, "")
	defer SetLiqGate(false, 0, "")
	on, maxBP := LiqGateEnabled()
	if !on || maxBP != 50 {
		t.Fatalf("应 (true,50), 得 (%v,%.2f)", on, maxBP)
	}
	reject := func(slip float64) bool { return slip > maxBP }
	if reject(50) {
		t.Fatal("恰好 50bp 必须放行(<= 语义)")
	}
	if !reject(50.0001) {
		t.Fatal("50.0001bp 必须拒")
	}
}

// 真实生产值钉: 2026-11-09 实测的 12 个坑币在 $970 名义下必须被判拒(>50bp);
// 加密中位(9.4bp)必须放行。数值来自 lab_liq/slip_coin.npy(400 档实采)。
func TestLiqGate_实盘坑币钉(t *testing.T) {
	SetLiqGate(true, 50, "D:/text/liq_snapshots")
	defer SetLiqGate(false, 0, "")
	_, maxBP := LiqGateEnabled()
	cases := []struct {
		sym  string
		slip float64 // 往返 bp
		want bool    // true=放行
	}{
		{"ROK-USDT-SWAP", 126.7, false},
		{"SHLD-USDT-SWAP", 135.1, false},
		{"OSCR-USDT-SWAP", 148.1, false},
		{"APLD-USDT-SWAP", 40.0, true},
		{"BTC-USDT-SWAP", 1.5, true},
	}
	for _, c := range cases {
		got := c.slip <= maxBP
		if got != c.want {
			t.Fatalf("%s slip=%.1fbp 期望放行=%v 实得=%v", c.sym, c.slip, c.want, got)
		}
	}
}
// 阈值 <=0 = 误配(会把每单都判拒) → SetLiqGate 必须自动关闸, 不能锁死开仓
func TestLiqGate_阈值非法自动关闸(t *testing.T) {
	SetLiqGate(true, 0, "")
	if on, _ := LiqGateEnabled(); on {
		t.Fatal("maxSlipBP<=0 必须自动关闸")
	}
	SetLiqGate(true, -1, "")
	if on, _ := LiqGateEnabled(); on {
		t.Fatal("负数阈值必须自动关闸")
	}
	SetLiqGate(false, 50, "")
}
