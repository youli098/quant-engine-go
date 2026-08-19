package engine

import (
	"math"
	"testing"
)

// TestAlignOrderSizeUp_按lotSz向上对齐
//
// 回归 07-31 实盘事故：旧代码用 math.Ceil 做「保证金下限$1」的向上取整，
// Ceil 取到整数，而 lotSz 可以是 0.1 / 0.01（股票类合约全是 0.01）。
// lotSz 数值取自 OKX /api/v5/public/instruments 实测。
func TestAlignOrderSizeUp_按lotSz向上对齐(t *testing.T) {
	for _, c := range []struct {
		name      string
		size, lot float64
		want      float64
	}{
		// BEAT lotSz=0.1：$1保证金只需0.2173张，旧Ceil拉到1.0张（保证金放大4.6倍）
		{"BEAT_0.2173张", 0.2173, 0.1, 0.3},
		// MSFT lotSz=0.01：0.098张被旧Ceil拉到1.0张（放大10倍）
		{"MSFT_0.098张", 0.098, 0.01, 0.10},
		// AXTI lotSz=0.01
		{"AXTI_1.7252张", 1.7252, 0.01, 1.73},
		// lotSz=1 的币：向上取整到整数，和旧行为一致
		{"AEON_11.5473张_lot1", 11.5473, 1, 12},
		{"CAP_2.3722张_lot1", 2.3722, 1, 3},
		// 已经是整数倍时不该多加一个 lotSz（浮点容差）
		{"恰好整数倍_0.3", 0.3, 0.1, 0.3},
		{"恰好整数倍_2", 2, 1, 2},
		// 边界
		{"零", 0, 0.1, 0},
		{"负数", -1, 0.1, 0},
		{"lotSz非法退化为Ceil", 0.2173, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := alignOrderSizeUp(c.size, c.lot)
			if math.Abs(got-c.want) > 1e-9 {
				t.Fatalf("alignOrderSizeUp(%g, %g) = %g, 期望 %g", c.size, c.lot, got, c.want)
			}
			// 关键性质1：结果必须 >= 输入（向上对齐）
			if c.size > 0 && got < c.size-1e-9 {
				t.Fatalf("结果 %g 小于输入 %g，不是向上对齐", got, c.size)
			}
			// 关键性质2：结果必须是 lotSz 的整数倍
			if c.lot > 0 && got > 0 {
				if r := math.Mod(got/c.lot, 1); r > 1e-6 && r < 1-1e-6 {
					t.Fatalf("结果 %g 不是 lotSz=%g 的整数倍", got, c.lot)
				}
			}
		})
	}
}

// TestAlignOrderSizeUp_不再放大保证金
//
// 直接锁定事故场景的量级：旧 math.Ceil 会把保证金放大到几倍，新函数必须贴近目标。
func TestAlignOrderSizeUp_不再放大保证金(t *testing.T) {
	for _, c := range []struct {
		name              string
		price, ctVal, lot float64
		lever             int
		maxMarginRatio    float64 // 实占保证金 / 目标$1 的上限
	}{
		{"BEAT", 4.1419, 10, 0.1, 9, 1.5},
		{"MSFT", 510, 0.1, 0.01, 5, 1.5},
		{"AXTI", 63.76, 0.1, 0.01, 11, 1.5},
		{"AEON", 0.07794, 10, 1, 9, 1.5},
		{"CAP", 0.03794, 100, 1, 9, 1.5},
	} {
		t.Run(c.name, func(t *testing.T) {
			const target = 1.0
			need := target * float64(c.lever) / (c.price * c.ctVal)

			newSize := alignOrderSizeUp(need, c.lot)
			newMargin := newSize * c.price * c.ctVal / float64(c.lever)
			if ratio := newMargin / target; ratio > c.maxMarginRatio {
				t.Fatalf("新算法保证金 $%.4f 是目标的 %.1f 倍，超过允许的 %.1f 倍",
					newMargin, ratio, c.maxMarginRatio)
			}

			// 对照旧 math.Ceil：只有 need<1 时它才灾难性放大（把不足1张拉到1张）。
			// need>1 的币（如 AXTI need=1.73）Ceil 只多取不到一个整数，影响很小。
			oldSize := math.Ceil(need)
			oldMargin := oldSize * c.price * c.ctVal / float64(c.lever)
			if c.lot < 1 && need < 1 && oldMargin <= newMargin*1.5 {
				t.Fatalf("%s lotSz=%g need=%.4f<1，旧算法应显著更差，实际旧$%.4f 新$%.4f",
					c.name, c.lot, need, oldMargin, newMargin)
			}
			// 新算法在任何情况下都不该比旧算法差
			if newMargin > oldMargin+1e-9 {
				t.Fatalf("%s 新算法保证金 $%.4f 反而高于旧算法 $%.4f", c.name, newMargin, oldMargin)
			}
			t.Logf("need=%.4f张  旧 math.Ceil → %.4g张/$%.4f   新 → %.4g张/$%.4f",
				need, oldSize, oldMargin, newSize, newMargin)
		})
	}
}

// TestAlignOrderSize_向下对齐未被破坏
func TestAlignOrderSize_向下对齐未被破坏(t *testing.T) {
	for _, c := range []struct {
		size, lot, want float64
	}{
		{0.697, 0.1, 0.6},
		{1.7252, 0.01, 1.72},
		{11.5473, 1, 11},
		{0.05, 0.1, 0}, // 不足一个 lotSz → 0，调用方会因 <minSz 跳过
		{0.3, 0.1, 0.3},
	} {
		got := alignOrderSize(c.size, c.lot)
		if math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("alignOrderSize(%g, %g) = %g, 期望 %g", c.size, c.lot, got, c.want)
		}
	}
}
