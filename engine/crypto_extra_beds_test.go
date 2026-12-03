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

// [2026-12-03 P0] Phase2 可用床位必须按 ceiling 算: 超额开启时 4 床已满仍应有空位。
// 旧实现用 base(4)-active → 满4床=0 → return, 加密额外床位永远不生效。
func TestBedsAvailable(t *testing.T) {
	cases := []struct{ ceiling, active, want int }{
		{99, 4, 95}, // 加密超额: 满4床仍有空位
		{99, 8, 91},
		{4, 4, 0}, // 关闭时与旧行为一致
		{4, 3, 1},
		{5, 4, 1},
	}
	for _, c := range cases {
		if got := bedsAvailable(c.ceiling, c.active); got != c.want {
			t.Errorf("bedsAvailable(ceiling=%d,active=%d)=%d want %d", c.ceiling, c.active, got, c.want)
		}
	}
}
