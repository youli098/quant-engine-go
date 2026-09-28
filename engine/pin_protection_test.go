package engine

import (
	"testing"

	"quant-engine/trade"
)

// 07-30 ACH 强平事故的回归测试。
//
// 事故：ACH 做空浮亏 -2.61% 时价格连续急涨，插针保护 09:05~09:12 触发 7 次，
// 每次把 PinProtectedCount 重置为 3；checkPositionPrice 见 Count>0 就 return，
// 止损被永久豁免 → 价格越过 4% 止损线一路涨到强平，实亏 -3.21。
//
// 修复两处：
//  1. checkPinProtection 加两道闸门（累计次数上限 + 距止损线安全边际）
//  2. checkPositionPrice 在价格已越过止损线时放行，不受插针保护阻挡
//
// 这里测的是纯判定逻辑，不碰网络/DB。

// shouldBlockStop 复刻 checkPositionPrice 里插针保护那段的判定：
// 返回 true 表示止损被拦下。
func shouldBlockStop(pinCount int, side string, price, stopLoss float64) bool {
	if pinCount <= 0 {
		return false
	}
	crossed := stopLoss > 0 &&
		((side == "buy" && price <= stopLoss) || (side == "sell" && price >= stopLoss))
	return !crossed
}

func TestPinProtection_越过止损线必须放行(t *testing.T) {
	const entry = 0.00502010
	const sl = 0.00522091 // 做空 +4%

	cases := []struct {
		name      string
		pinCount  int
		side      string
		price     float64
		wantBlock bool
	}{
		// 无保护时一律放行
		{"无插针保护", 0, "sell", sl + 0.00001, false},
		// 保护生效 + 未越线 → 拦下（这是插针保护的本意：躲影线）
		{"保护中/未越线", 3, "sell", 0.00510, true},
		{"保护中/刚好差一点", 3, "sell", sl - 0.0000001, true},
		// 保护生效 + 已越线 → 必须放行（事故点）
		{"保护中/恰好触线", 3, "sell", sl, false},
		{"保护中/已越线", 3, "sell", 0.00520300 + 0.00002, false},
		{"保护中/深度越线", 1, "sell", sl * 1.05, false},
		// 做多方向对称
		{"做多/保护中未越线", 3, "buy", sl * 1.02, true},
		{"做多/保护中已越线", 3, "buy", sl * 0.98, false},
		// StopLoss=0（未设止损）时不应误判为"已越线"
		{"止损为0/保护中", 3, "sell", 999, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			slv := sl
			if c.name == "止损为0/保护中" {
				slv = 0
			}
			if got := shouldBlockStop(c.pinCount, c.side, c.price, slv); got != c.wantBlock {
				t.Fatalf("shouldBlockStop(pin=%d %s price=%.8f sl=%.8f) = %v, want %v",
					c.pinCount, c.side, c.price, slv, got, c.wantBlock)
			}
		})
	}
}

// canGrantPin 复刻 checkPinProtection 的两道闸门。
func canGrantPin(pos *trade.Position, price float64) bool {
	if pos.PinProtectedTotal >= pinMaxGrants {
		return false
	}
	pnl := 0.0
	if pos.Side == "buy" {
		pnl = (price - pos.EntryPrice) / pos.EntryPrice * 100
	} else {
		pnl = (pos.EntryPrice - price) / pos.EntryPrice * 100
	}
	if pnl <= 0 {
		return false
	}
	if pos.StopLoss > 0 {
		dist := pos.StopLoss - price
		if dist < 0 {
			dist = -dist
		}
		if dist/price*100 < pinMinStopDistPct {
			return false
		}
	}
	return true
}

func TestPinProtection_累计次数上限(t *testing.T) {
	// 浮盈 + 远离止损 → 本该获批，但累计次数用尽后不再给
	p := &trade.Position{Side: "sell", EntryPrice: 100, StopLoss: 104}
	for i := 0; i < pinMaxGrants; i++ {
		if !canGrantPin(p, 99) {
			t.Fatalf("第 %d 次应获批（累计 %d < 上限 %d）", i+1, p.PinProtectedTotal, pinMaxGrants)
		}
		p.PinProtectedTotal++
	}
	if canGrantPin(p, 99) {
		t.Fatalf("累计已达 %d 次，不应再获批", p.PinProtectedTotal)
	}
}

func TestPinProtection_贴近止损线不授予(t *testing.T) {
	// 做空 入场 104（止损也在 104 上方不合逻辑，故止损设 105），pinMinStopDistPct=1.0
	// 必须让价格落在浮盈区（做空时 price < entry），否则 pnl<=0 那关先拦下，
	// 测不到距离闸门本身。
	const entry, sl = 104.0, 105.0
	cases := []struct {
		name  string
		price float64
		want  bool
	}{
		{"距止损5.0%（远）", 100.0, true},
		{"距止损2.0%", 102.95, true},
		{"距止损0.97%（近）", 103.99, false},
		{"距止损0.5%", 104.48, false}, // 已越入场价→同时也是浮亏，双重拦下
		{"浮亏（做空价涨过入场）", 104.5, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &trade.Position{Side: "sell", EntryPrice: entry, StopLoss: sl}
			if got := canGrantPin(p, c.price); got != c.want {
				dist := (sl - c.price) / c.price * 100
				pnl := (entry - c.price) / entry * 100
				t.Fatalf("price=%.2f 浮盈%.2f%% 距止损%.2f%% → got %v, want %v（阈值 %.1f%%）",
					c.price, pnl, dist, got, c.want, pinMinStopDistPct)
			}
		})
	}
}

func TestPinProtection_ACH事故场景(t *testing.T) {
	// 复现 07-30 ACH：做空 @0.00502010，止损 0.00522091(+4%)
	p := &trade.Position{Side: "sell", EntryPrice: 0.00502010, StopLoss: 0.00522091}

	// 09:04 浮亏 -2.61%（价格 0.005151）→ 浮亏不该授予保护
	if canGrantPin(p, 0.00515100) {
		t.Fatal("浮亏 -2.61% 时不应授予插针保护")
	}
	// 09:11 价格 0.005203，距止损仅 0.34% → 即使算浮盈也不该授予
	if canGrantPin(p, 0.00520300) {
		t.Fatal("距止损 0.34% 时不应授予插针保护")
	}
	// 假设保护已生效（老代码留下的状态），价格越线后必须放行止损
	if shouldBlockStop(3, "sell", 0.00522091, p.StopLoss) {
		t.Fatal("价格已触及止损线，必须放行止损")
	}
	if shouldBlockStop(3, "sell", 0.00530000, p.StopLoss) {
		t.Fatal("价格已深度越过止损线，必须放行止损")
	}
}
