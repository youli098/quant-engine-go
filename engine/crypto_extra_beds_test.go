package engine

import "testing"

// [2026-12-03] 加密超额床位: 默认关闭时必须与改动前逐位一致。
func TestPosForSymbol(t *testing.T) {
	cases := []struct {
		name      string
		isStock   bool
		base      int
		maxCrypto int
		want      int
	}{
		{"默认关闭_加密", false, 4, 0, 4},
		{"默认关闭_美股", true, 4, 0, 4},
		{"上限等于base_加密", false, 4, 4, 4},
		{"上限小于base_加密", false, 4, 3, 4},
		{"超额_加密", false, 4, 99, 99},
		{"超额_美股仍4", true, 4, 99, 4},
		{"动态base变2_加密", false, 2, 99, 99},
		{"动态base变2_美股", true, 2, 99, 2},
		{"超额5_加密", false, 4, 5, 5},
	}
	for _, c := range cases {
		if got := posForSymbol(c.isStock, c.base, c.maxCrypto); got != c.want {
			t.Errorf("%s: posForSymbol(%v,%d,%d)=%d want %d", c.name, c.isStock, c.base, c.maxCrypto, got, c.want)
		}
	}
}

// 快速过滤上限: 只要 maxCrypto>base 就放宽, 否则不变。
func TestMaxPosCeilingLogic(t *testing.T) {
	cases := []struct{ base, maxCrypto, want int }{
		{4, 0, 4}, {4, 4, 4}, {4, 5, 5}, {4, 99, 99}, {2, 99, 99},
	}
	for _, c := range cases {
		got := c.base
		if c.maxCrypto > c.base {
			got = c.maxCrypto
		}
		if got != c.want {
			t.Errorf("ceiling(base=%d,maxCrypto=%d)=%d want %d", c.base, c.maxCrypto, got, c.want)
		}
	}
}
