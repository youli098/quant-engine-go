package signal

import (
	"fmt"
	"testing"

	"quant-engine/okx"
)

func testCSSymbol(i int) string {
	return fmt.Sprintf("T%03d-USDT-SWAP", i)
}

// resetCSTablesForTest 构造 n 个币、每币 ≥25 根 1H 的 universe 并强制重算排名表。
func resetCSTablesForTest(t *testing.T, n int) {
	t.Helper()
	csMu.Lock()
	cs1H = make(map[string][]okx.Candle, n+1)
	// BTC 必须在表内，保证 CTX 路径可运行
	all := n + 1
	for i := 0; i < all; i++ {
		sym := testCSSymbol(i)
		if i == 0 {
			sym = "BTC-USDT-SWAP"
		}
		bars := make([]okx.Candle, 40)
		base := float64(1 + i)
		for k := 0; k < 40; k++ {
			// 已收盘小时: ts 对齐整点，最后一根开在 shouldHour 之前
			ts := int64(1780000000000-3600000*40) + int64(k)*3600000
			px := base * (1 + 0.001*float64(k%7))
			bars[k] = okx.Candle{Ts: ts, Open: px, High: px * 1.01, Low: px * 0.99, Close: px, Volume: float64(100 + k + i)}
		}
		cs1H[sym] = bars
	}
	csDirty = true
	csTabs = nil
	// 预热: 用最后一根已收盘小时
	hour := lastClosedHour(1780000000000)
	ensureTables(hour)
	csMu.Unlock()
}
