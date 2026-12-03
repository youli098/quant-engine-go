package engine

import (
	"math"
	"testing"

	"quant-engine/trade"
)

// [2026-12-04 保证金口径 TRAIL] 钉死三件事:
//  1. 武装线按「价格峰值 × 杠杆」判定 —— 4x 价格 4% 武装, 3x 同样 4% 不武装
//  2. 回撤按「保证金的百分点」判定 —— 峰值保证金 20%, 回落 2pp(到 18%) 触发
//  3. 平仓线 lvl 仍是价格口径(便于和 K 线对齐)
//
// 返回值顺序: (newBest, newArmed, lvl, hit) —— 取 lvl 必须用第三个占位。

func TestTrailDecideMargin_ArmByLeverage(t *testing.T) {
	const entry = 100.0
	best4 := 96.0 // 价格峰值 4%

	if _, armed, _, _ := trailDecideMargin("sell", entry, best4, false, best4, 16, 2.0, 4.0); !armed {
		t.Errorf("4x 价格4%% = 保证金16%%, 应武装")
	}
	if _, armed, _, _ := trailDecideMargin("sell", entry, best4, false, best4, 16, 2.0, 3.0); armed {
		t.Errorf("3x 价格4%% = 保证金12%% < 16%%, 不该武装")
	}
	// 3x 需要价格 16/3 = 5.333% 才武装; 用 5.35% 避开浮点边界
	best535 := entry * (1 - 0.0535)
	if _, armed, _, _ := trailDecideMargin("sell", entry, best535, false, best535, 16, 2.0, 3.0); !armed {
		t.Errorf("3x 价格5.35%% = 保证金16.05%%, 应武装")
	}
	best8 := entry * (1 - 0.08)
	if _, armed, _, _ := trailDecideMargin("sell", entry, best8+0.02, false, best8+0.02, 16, 2.0, 2.0); armed {
		t.Errorf("2x 价格7.98%% = 保证金15.96%%, 不该武装")
	}
	if _, armed, _, _ := trailDecideMargin("sell", entry, best8, false, best8, 16, 2.0, 2.0); !armed {
		t.Errorf("2x 价格8%% = 保证金16%%, 应武装")
	}
}

func TestTrailDecideMargin_GapInMarginPp(t *testing.T) {
	const entry = 100.0
	best := 95.0 // 价格峰值 5% → 4x 保证金峰值 20%

	_, _, lvl, hit := trailDecideMargin("sell", entry, best, true, 95.5, 16, 2.0, 4.0)
	if !hit {
		t.Errorf("回落2.0pp应触发, lvl=%.6f", lvl)
	}
	if math.Abs(lvl-95.5) > 1e-6 {
		t.Errorf("lvl 应=95.5(价格口径), got %.6f", lvl)
	}
	if _, _, _, hit2 := trailDecideMargin("sell", entry, best, true, 95.4, 16, 2.0, 4.0); hit2 {
		t.Errorf("回落1.6pp不该触发")
	}
	if _, _, _, hit3 := trailDecideMargin("sell", entry, best, true, 95.6, 16, 2.0, 4.0); !hit3 {
		t.Errorf("回落2.4pp应触发")
	}
}

func TestTrailDecideMargin_NotArmedNoHit(t *testing.T) {
	const entry = 100.0
	if _, _, _, hit := trailDecideMargin("sell", entry, 99.0, false, 99.9, 16, 2.0, 4.0); hit {
		t.Errorf("未武装不该触发")
	}
}

func TestTrailDecideMargin_BuySide(t *testing.T) {
	const entry = 100.0
	best := 105.0
	if _, armed, _, _ := trailDecideMargin("buy", entry, best, false, best, 16, 2.0, 4.0); !armed {
		t.Errorf("做多 5%% × 4 = 20%% 应武装")
	}
	_, _, lvl, hit := trailDecideMargin("buy", entry, best, true, 104.5, 16, 2.0, 4.0)
	if !hit {
		t.Errorf("做多回落2pp应触发, lvl=%.6f", lvl)
	}
	if math.Abs(lvl-104.5) > 1e-6 {
		t.Errorf("lvl 应=104.5, got %.6f", lvl)
	}
}

// 非法参数: 状态不变(armed 保持入参), 平仓线 0, 不触发。
func TestTrailDecideMargin_Guards(t *testing.T) {
	cases := []struct {
		name                 string
		entry, arm, gap, lev float64
	}{
		{"entry=0", 0, 16, 2, 4},
		{"lever=0", 100, 16, 2, 0},
		{"arm=0", 100, 0, 2, 4},
		{"gap=0", 100, 16, 0, 4},
	}
	for _, c := range cases {
		_, _, lvl, hit := trailDecideMargin("sell", c.entry, c.entry*0.9, false, c.entry*0.95, c.arm, c.gap, c.lev)
		if lvl != 0 || hit {
			t.Errorf("%s: 应不动作, got lvl=%v hit=%v", c.name, lvl, hit)
		}
	}
}

func TestEffectiveLeverage(t *testing.T) {
	p := &trade.Position{EntryPrice: 100, Size: 10, CtVal: 1, Margin: 250}
	if lev := effectiveLeverage(p); math.Abs(lev-4.0) > 1e-9 {
		t.Errorf("反算应=4, got %.6f", lev)
	}
	p2 := &trade.Position{EntryPrice: 100, Size: 10, CtVal: 1, Leverage: 3}
	if lev := effectiveLeverage(p2); lev != 3 {
		t.Errorf("应退化到 Leverage=3, got %.6f", lev)
	}
	if lev := effectiveLeverage(&trade.Position{}); lev != 1 {
		t.Errorf("应兜底 1, got %.6f", lev)
	}
	if lev := effectiveLeverage(nil); lev != 1 {
		t.Errorf("nil 应兜底 1, got %.6f", lev)
	}
	// 名义/保证金 反算出荒谬杠杆(超出 [0.5,200]) → 退化到 Leverage 字段
	p3 := &trade.Position{EntryPrice: 100, Size: 10, CtVal: 1, Margin: 0.5, Leverage: 4}
	if lev := effectiveLeverage(p3); lev != 4 {
		t.Errorf("异常杠杆应退化到 4, got %.6f", lev)
	}
}

// 关键回归: 保证金口径下峰值必须乘杠杆后才和 arm 比较 ——
// 漏乘的话 16% 会被当成"价格 16%", 相当于永不武装(实盘 36 笔最大 MFE 11.8%)。
func TestTrailDecideMargin_ArmNotComparedAgainstPrice(t *testing.T) {
	const entry = 100.0
	best := 90.0
	if _, armed, _, _ := trailDecideMargin("sell", entry, best, false, best, 16, 2.0, 4.0); !armed {
		t.Errorf("价格10%%×4=40%% 应武装, 说明杠杆没乘上")
	}
	if _, armed1, _, _ := trailDecideMargin("sell", entry, best, false, best, 16, 2.0, 1.0); armed1 {
		t.Errorf("1x 价格10%% = 保证金10%% < 16%%, 不该武装")
	}
}

// 平仓线换算: 同一保证金 gap, 杠杆越大对应的价格回撤越小。
func TestTrailDecideMargin_LvlScalesWithLeverage(t *testing.T) {
	const entry = 100.0
	best := 95.0
	_, _, lvl4, _ := trailDecideMargin("sell", entry, best, true, 95.5, 16, 2.0, 4.0)
	if math.Abs(lvl4-95.5) > 1e-6 {
		t.Errorf("4x lvl 应=95.5, got %.6f", lvl4)
	}
	_, _, lvl2, _ := trailDecideMargin("sell", entry, best, true, 95.5, 16, 2.0, 2.0)
	if math.Abs(lvl2-96.0) > 1e-6 {
		t.Errorf("2x lvl 应=96.0, got %.6f", lvl2)
	}
}