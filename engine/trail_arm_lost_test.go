package engine

import "testing"

// [2026-11-11 实盘事故钉] ON-USDT-SWAP 2026-11-11 22:21:05 打出
//
//	[TRAIL·影子] ON 追踪止损启动 pnl=-0.50% lvl=71.441370
//	[TRAIL·影子] ON 触发平仓 price=72.650000 pnl=-0.50%
//
// 即"浮亏状态下 TRAIL 触发"。这一条钉死两个方向:
//  1. 档位正确(强单 2.5%)时, 浮盈 1.29% 不足以武装 → 不武装、不触发 (修复后的行为)
//  2. 档位丢失(退化成 1.25%)时, 同一行情确实会武装并在同 tick 触发 (事故复现)
//
// 修复点: shadowPosJSON 补 TrailArmPct 持久化, 否则每次重启强单都退化成全局档。
func TestTrailDecide_强单档丢失造成亏损TRAIL_实盘ON(t *testing.T) {
	const entry, best, price = 72.29, 71.37, 72.65 // 空单: best = 开仓以来最低价

	t.Run("档位正确_2.5%_不该武装", func(t *testing.T) {
		_, armed, lvl, hit := trailDecide("sell", entry, best, false, price, 2.5, 0.1)
		if armed || hit {
			t.Fatalf("浮盈仅 1.29%% < 2.5%% 档: 不应武装/触发, 得 armed=%v hit=%v lvl=%.6f", armed, hit, lvl)
		}
	})

	t.Run("档位丢失_退化1.25%_复现亏损触发", func(t *testing.T) {
		_, armed, lvl, hit := trailDecide("sell", entry, best, false, price, 1.25, 0.1)
		if !armed {
			t.Fatalf("复现前提不成立: 1.29%% >= 1.25%% 应武装, 得 armed=false")
		}
		if !hit {
			t.Fatalf("同 tick 应触发: price=%.2f >= lvl=%.6f, 得 hit=false", price, lvl)
		}
		// 触发价高于入场价 = 空单亏损; 这正是事故里 −0.50% 的来源
		if price <= entry {
			t.Fatalf("事故应当是亏损单: price=%.2f 应 > entry=%.2f", price, entry)
		}
		if lvl <= 0 || lvl > price {
			t.Fatalf("lvl 应落在 best 与 price 之间: lvl=%.6f price=%.6f", lvl, price)
		}
	})
}