package trade

// sl_liq_assert_test.go — [P0-2] SL 强平距断言纯函数回归测试。
// 覆盖: buffer 取大规则 / ONE 事故数值形态 / 越界只收紧不放宽 / sell 方向符号 / 数据异常不动。

import (
	"math"
	"testing"
)

// TestSlSafetyCap_ONE事故形态 估算6.11% 实际5.52%: 旧逻辑SL=0.95×6.11=5.81%(强平线外),
// 新上限必须落在实际强平线内侧。
func TestSlSafetyCap_ONE事故形态(t *testing.T) {
	liqDistEst := 6.11 // 估算强平距(%)
	mmr := 0.0103      // 14x 下的维持保证金率(小数)
	liqDistActual := 5.52

	cons, maxSL := slSafetyCap(liqDistEst, mmr)
	// buffer = max(2×mmr=2.06pp, 15%×6.11=0.9165pp) = 2.06pp
	if want := liqDistEst - 2.06; math.Abs(cons-want) > 1e-9 {
		t.Fatalf("保守强平距 = %.4f, want %.4f", cons, want)
	}
	if maxSL >= liqDistActual {
		t.Fatalf("SL上限 %.2f%% 必须低于实际强平距 %.2f%%, 否则重演强平事故", maxSL, liqDistActual)
	}
	// 断言: 最终 SL 到实际强平价留 ≥15%×实际强平距 的余量
	if liqDistActual-maxSL < 0.15*liqDistActual {
		t.Fatalf("SL上限 %.2f%% 距实际强平距余量 %.2f%% < 15%%×%.2f%%", maxSL, liqDistActual-maxSL, liqDistActual)
	}
}

// TestSlSafetyCap_buffer取大规则 高杠杆绝对项(2×mmr)主导, 低杠杆比例项(15%×liqDist)主导。
func TestSlSafetyCap_buffer取大规则(t *testing.T) {
	// 高杠杆: 25x/mmr2% → liqDist=2%, buffer=max(4, 0.3)=4(绝对项)
	cons, _ := slSafetyCap(2.0, 0.02)
	if want := 2.0 - 4.0; math.Abs(cons-want) > 1e-9 {
		t.Fatalf("高杠杆 buffer 应取 2×mmr: cons=%.4f want=%.4f", cons, want)
	}
	// 低杠杆: 5x/mmr0.5% → liqDist=19.5%, buffer=max(1.0, 2.925)=2.925(比例项)
	cons2, _ := slSafetyCap(19.5, 0.005)
	if want := 19.5 - 19.5*0.15; math.Abs(cons2-want) > 1e-9 {
		t.Fatalf("低杠杆 buffer 应取 15%%×liqDist: cons=%.4f want=%.4f", cons2, want)
	}
}

// TestSlSafetyCap_maxSL下限02 止损必须挂得出去, 不能算成 0/负值。
func TestSlSafetyCap_maxSL下限02(t *testing.T) {
	_, maxSL := slSafetyCap(2.0, 0.02) // cons=-2 → 精确上限为负
	if maxSL < 0.2 {
		t.Fatalf("SL上限 %.2f%% 跌破可挂下限 0.2%%", maxSL)
	}
}

// TestTightenSLToActualLiqPx_做多越界收紧 SL 在强平价内侧太近 → 收紧到 0.85×强平距。
func TestTightenSLToActualLiqPx_做多越界收紧(t *testing.T) {
	// entry=100, 强平价=94 → 强平距6%; SL=94.5 距强平价仅0.5% < 15%×6%=0.9% → 越界
	newSL, bad := tightenSLToActualLiqPx("buy", 100, 94, 94.5)
	if !bad {
		t.Fatal("SL距强平价0.5% < 0.9%, 应判越界")
	}
	if want := 100 * (1 - 0.85*6/100); math.Abs(newSL-want) > 1e-9 {
		t.Fatalf("收紧后 SL=%.6f, want %.6f (0.85×强平距)", newSL, want)
	}
	if newSL <= 94.5 {
		t.Fatalf("做多收紧必须抬高SL(更靠近入场价): %.4f <= 94.5", newSL)
	}
	if newSL <= 94 {
		t.Fatalf("收紧后 SL=%.4f 仍在强平价94内侧之下", newSL)
	}
}

// TestTightenSLToActualLiqPx_做空越界收紧 sell 方向符号: 强平价/SL 都在入场价上方。
func TestTightenSLToActualLiqPx_做空越界收紧(t *testing.T) {
	// entry=100, 强平价=106 → 强平距6%; SL=105.8 距强平价0.2% < 0.9% → 越界
	newSL, bad := tightenSLToActualLiqPx("sell", 100, 106, 105.8)
	if !bad {
		t.Fatal("SL距强平价0.2% < 0.9%, 应判越界")
	}
	if want := 100 * (1 + 0.85*6/100); math.Abs(newSL-want) > 1e-9 {
		t.Fatalf("收紧后 SL=%.6f, want %.6f", newSL, want)
	}
	if newSL >= 105.8 {
		t.Fatalf("做空收紧必须压低SL(更靠近入场价): %.4f >= 105.8", newSL)
	}
	if newSL >= 106 {
		t.Fatalf("收紧后 SL=%.4f 仍高于强平价106", newSL)
	}
}

// TestTightenSLToActualLiqPx_合规不动 SL 距强平价 ≥15%×强平距 时绝不放宽/收紧。
// 合规 SL 必须在强平价内侧: 多单 SL < 强平价、空单 SL > 强平价, 且留够 15%×强平距。
func TestTightenSLToActualLiqPx_合规不动(t *testing.T) {
	// buy: entry=100, 强平价=94(强平距6%); SL=95.5 距强平价1.5% ≥ 0.9% → 合规
	if newSL, bad := tightenSLToActualLiqPx("buy", 100, 94, 95.5); bad || newSL != 95.5 {
		t.Fatalf("合规SL不应被动: newSL=%.4f bad=%v", newSL, bad)
	}
	// sell: entry=100, 强平价=106; SL=104.5 距强平价1.5% ≥ 0.9% → 合规
	if newSL, bad := tightenSLToActualLiqPx("sell", 100, 106, 104.5); bad || newSL != 104.5 {
		t.Fatalf("合规SL不应被动: newSL=%.4f bad=%v", newSL, bad)
	}
}

// TestTightenSLToActualLiqPx_数据异常不动 强平价出现在有利侧/非法输入 → 原样返回。
func TestTightenSLToActualLiqPx_数据异常不动(t *testing.T) {
	if newSL, bad := tightenSLToActualLiqPx("buy", 100, 105, 95); bad || newSL != 95 {
		t.Fatalf("做多强平价在上方属数据异常, 不应动SL: %.4f %v", newSL, bad)
	}
	if newSL, bad := tightenSLToActualLiqPx("sell", 100, 95, 105); bad || newSL != 105 {
		t.Fatalf("做空强平价在下方属数据异常, 不应动SL: %.4f %v", newSL, bad)
	}
	if newSL, bad := tightenSLToActualLiqPx("buy", 0, 94, 95); bad || newSL != 95 {
		t.Fatalf("ref=0 非法输入不应动SL: %.4f %v", newSL, bad)
	}
	if newSL, bad := tightenSLToActualLiqPx("buy", 100, 0, 95); bad || newSL != 95 {
		t.Fatalf("liqPx=0 无 ground truth 不应动SL: %.4f %v", newSL, bad)
	}
}

// TestTightenSLToActualLiqPx_收紧单调不放宽 越界情形下新SL必然比旧SL更靠近入场价。
func TestTightenSLToActualLiqPx_收紧单调不放宽(t *testing.T) {
	for _, c := range []struct {
		dir      string
		ref, liq float64
		sl       float64
	}{
		{"buy", 100, 90, 90.5}, // 越界但未破强平价
		{"buy", 100, 90, 89.0}, // 已越过强平价(事故形态)
		{"sell", 100, 112, 111.5},
		{"sell", 100, 112, 113.0},
	} {
		newSL, bad := tightenSLToActualLiqPx(c.dir, c.ref, c.liq, c.sl)
		if !bad {
			t.Fatalf("%s ref=%v liq=%v sl=%v 应判越界", c.dir, c.ref, c.liq, c.sl)
		}
		if c.dir == "buy" && newSL <= c.sl {
			t.Fatalf("buy 收紧应抬高SL: %.4f <= %.4f", newSL, c.sl)
		}
		if c.dir == "sell" && newSL >= c.sl {
			t.Fatalf("sell 收紧应压低SL: %.4f >= %.4f", newSL, c.sl)
		}
		// 收紧后仍必须距强平价 ≥15%×强平距
		if _, bad2 := tightenSLToActualLiqPx(c.dir, c.ref, c.liq, newSL); bad2 {
			t.Fatalf("%s 收紧后仍越界: sl=%.4f", c.dir, newSL)
		}
	}
}
