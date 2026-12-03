package trade

import "testing"

// [2026-12-03 P0] 执行层床位上限口径: 必须与 engine.posForSymbol 一致。
// 背景: max_positions_crypto=99 上产后, 执行层仍用 maxPos(4) 硬拒 → 加密超额床位静默失效。
func TestPosLimitForSymbol(t *testing.T) {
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
		{"超额_加密放行到99", false, 4, 99, 99},
		{"超额_美股仍4", true, 4, 99, 4},
		{"超额_商品代币同美股", true, 4, 99, 4},
	}
	for _, c := range cases {
		if got := posLimitForSymbol(c.isStock, c.base, c.maxCrypto); got != c.want {
			t.Errorf("%s: posLimitForSymbol(%v,%d,%d)=%d want %d", c.name, c.isStock, c.base, c.maxCrypto, got, c.want)
		}
	}
}
