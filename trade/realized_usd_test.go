package trade

import (
	"math"
	"testing"
)

// TestRealizedUSD_必须乘合约面值
//
// 回归旧 bug：InsertTrade 传的美元金额是 pnl*EntryPrice*Size，漏了 ctVal，
// 等于假设所有合约面值都是 1。实测 436 个 SWAP 里 219 个 ctVal≠1
// （1→217、10→113、100→47，极值 0.0001 和 1e7），DB 金额因此普遍错 10~100 倍。
// ctVal 数值取自 OKX /api/v5/public/instruments 实测。
func TestRealizedUSD_必须乘合约面值(t *testing.T) {
	for _, c := range []struct {
		name             string
		pnl, entry, size float64 // pnl 为小数，0.02 = +2%
		ctVal            float64
	}{
		{"KMNO_ctVal100", 0.02, 0.01921, 8, 100},
		{"LQTY_ctVal1", 0.02, 1.35, 10, 1}, // ctVal=1 时旧公式恰好算对，bug 因此长期未暴露
		{"BLEND_ctVal10", -0.03, 0.2, 5, 10},
		{"BTC_ctVal0.01", -0.04, 64300, 3, 0.01},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := realizedUSD(c.pnl, c.entry, c.size, c.ctVal)
			if !ok {
				t.Fatal("正常输入不该返回 ok=false")
			}
			want := c.pnl * c.entry * c.size * c.ctVal
			if math.Abs(got-want) > 1e-9 {
				t.Fatalf("金额 = %.10f, 期望 %.10f", got, want)
			}
			// ctVal≠1 时新公式必须与旧公式不同，否则说明 ctVal 没真正生效
			if old := c.pnl * c.entry * c.size; c.ctVal != 1 && math.Abs(got-old) < 1e-12 {
				t.Fatalf("ctVal=%g 时结果与旧公式相同(%.10f)，ctVal 未生效", c.ctVal, old)
			}
		})
	}
}

// TestRealizedUSD_数据缺失时拒绝编造
//
// ctVal 查不到必须返回 ok=false，让调用方记 0 + 打日志。
// 绝不能猜「合理默认值」——曾因默认 0.01 把 IRYS 保证金算小 1 万倍。
func TestRealizedUSD_数据缺失时拒绝编造(t *testing.T) {
	for _, c := range []struct {
		name                    string
		pnl, entry, size, ctVal float64
	}{
		{"ctVal为0", 0.02, 1.5, 10, 0},
		{"ctVal为负", 0.02, 1.5, 10, -1},
		{"入价为0", 0.02, 0, 10, 1},
		{"张数为0", 0.02, 1.5, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			usd, ok := realizedUSD(c.pnl, c.entry, c.size, c.ctVal)
			if ok || usd != 0 {
				t.Fatalf("数据不全应返回 (0,false)，实际 (%v,%v)", usd, ok)
			}
		})
	}
}

// TestRealizedUSD_VANA量级核对
//
// 07-31 实盘那笔 VANA：DB 记成 -$2.64，但该仓保证金只有约 $2 —— 一笔 -0.94%
// 不可能亏掉 132% 保证金。VANA ctVal=0.1，旧公式恰好放大 10 倍。
func TestRealizedUSD_VANA量级核对(t *testing.T) {
	const pnlPct, entry, size, ctVal = -0.009374, 0.933, 302.0, 0.1
	usd, ok := realizedUSD(pnlPct, entry, size, ctVal)
	if !ok {
		t.Fatal("应该算得出来")
	}
	// 名义值 = 302 × 0.933 × 0.1 ≈ $28.2，× -0.94% ≈ -$0.26
	if usd < -0.30 || usd > -0.20 {
		t.Fatalf("美元盈亏应落在 -$0.30~-$0.20，实际 %.4f", usd)
	}
	// 旧公式（漏 ctVal）必然恰好是 1/ctVal = 10 倍
	if old := pnlPct * entry * size; math.Abs(old/usd-1/ctVal) > 0.01 {
		t.Fatalf("旧/新 比值应为 %.0f，实际 %.4f", 1/ctVal, old/usd)
	}
}
