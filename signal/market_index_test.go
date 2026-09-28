package signal

import (
	"math"
	"testing"

	"quant-engine/okx"
)

// 验证口径: 两币, D-2日各跌~2%, D-1日各跌~1% => 门控值 ≈ -3%
// 全部小时收益恒定: 每小时跌 x% => 日累计 ≈ 24*ln(1-x)
func mkSym(i int) string {
	return "COIN" + string(rune('A'+i/26)) + string(rune('A'+i%26)) + "-USDT-SWAP"
}

func mk1H(startTs, hours int64, hourlyRet float64) []okx.Candle {
	out := make([]okx.Candle, 0, hours+1)
	price := 100.0
	ts := startTs
	for i := int64(0); i <= hours; i++ {
		out = append(out, okx.Candle{Ts: ts, Open: price, Close: price})
		price = price * (1 + hourlyRet)
		ts += 3600 * 1000
	}
	return out
}

func TestMarketIndexGate(t *testing.T) {
	mi := NewMarketIndex()
	// now = 2026-09-06 00:00 UTC+8 => ts = 1788624000000 (00:00 UTC+8, 即UTC 16:00前一日)
	// 用相对构造: now 对齐整点
	now := int64(1788624000000)
	hourMs := int64(3600 * 1000)
	// 48小时覆盖 D-2 与 D-1 全天, 100个币 (满足 MinIndexCoins 下限)
	// D-1 + D-2: 每小时 -0.1%
	for i := 0; i < 100; i++ {
		mi.Feed(mkSym(i), mk1H(now-48*hourMs, 48, -0.001))
	}

	gd := mi.GateValueDetail(now)
	// 每小时 -0.1%, 桶按bar终点ts归属 => 跨日边界差1-2根, 期望≈-4.6%~-4.8%
	if math.IsNaN(gd.Value) {
		t.Fatalf("gate=NaN, 覆盖=%d", gd.Coins)
	}
	if gd.Value > -4.4 || gd.Value < -5.2 {
		t.Fatalf("gate=%.4f 超出合理区间[-5.2,-4.4] detail=%s", gd.Value, gd.String())
	}
	if gd.Value >= -1.5 {
		t.Fatalf("此构造应远小于-1.5%%, got %.4f", gd.Value)
	}
	// 今日数据不应计入: 只喂今日bar后 gate 不变
	gdBefore := gd.Value
	for i := 0; i < 100; i++ {
		mi.Feed(mkSym(i), mk1H(now, 5, -0.05)) // 今日暴跌bar
	}
	gdAfter := mi.GateValueDetail(now)
	if math.Abs(gdAfter.Value-gdBefore) > 1e-9 {
		t.Fatalf("今日bar不应影响门控: before=%.4f after=%.4f", gdBefore, gdAfter.Value)
	}
	t.Logf("gate=%.4f%% (%s)", gd.Value, gd.String())
}

func TestMarketIndexInsufficient(t *testing.T) {
	mi := NewMarketIndex()
	now := int64(1788624000000)
	hourMs := int64(3600 * 1000)
	// 只喂1个币 => 覆盖<100, 应 NaN
	mi.Feed("AAA-USDT-SWAP", mk1H(now-48*hourMs, 48, -0.001))
	gd := mi.GateValueDetail(now)
	if !math.IsNaN(gd.Value) {
		t.Fatalf("覆盖不足应NaN, got %.4f", gd.Value)
	}
}
