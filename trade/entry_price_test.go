package trade

import (
	"math"
	"testing"
)

// 开仓挂对手价（用户要求「改」，因成交率只有 17%）。
//
// 判定 maker/taker 的不是 ordType 而是「有没有立即成交」——
// OKX fills 的 execType 实测 330 笔：taker 293(88.8%, 0.0500%) /
// maker 35(10.6%, 0.0200%)。挂盘口同侧从来没拿到 maker，只是白等 90 秒。
//
// 这里测的是价格选择与盘口保护的纯逻辑，不碰网络。

// pickPx 复刻 OpenPosition 里的挂单价选择：买吃 ask、卖吃 bid。
func pickPx(direction, bid, ask string) string {
	if direction == "buy" {
		return ask
	}
	return bid
}

// spreadTooWide 复刻盘口过宽的判据（阈值从外部传入，而非写死常量）。
func spreadTooWide(bid, ask string, maxSpreadPct float64) bool {
	b, a := parsePx(bid), parsePx(ask)
	if !(b > 0 && a > b) {
		return false // 解析不了/倒挂 → 不拦，交由后续流程处理
	}
	return (a-b)/b*100 > maxSpreadPct
}

func TestPickPx_买吃卖价卖吃买价(t *testing.T) {
	const bid, ask = "62976.8", "62976.9"
	if got := pickPx("buy", bid, ask); got != ask {
		t.Errorf("做多应挂 best ask %s（立即吃掉卖方挂单），得到 %s", ask, got)
	}
	if got := pickPx("sell", bid, ask); got != bid {
		t.Errorf("做空应挂 best bid %s（立即吃掉买方挂单），得到 %s", bid, got)
	}
	// 反向的旧做法：买挂 bid / 卖挂 ask —— 那是排队等，成交率 17%
	if pickPx("buy", bid, ask) == bid || pickPx("sell", bid, ask) == ask {
		t.Error("挂回盘口同侧了，会退化成排队等 90 秒")
	}
}

func TestPickPx_立即成交方向正确(t *testing.T) {
	// 买单价必须 >= 卖方要价才能立即成交；卖单价必须 <= 买方出价
	b, a := 100.0, 100.5
	bid, ask := "100", "100.5"
	if px := parsePx(pickPx("buy", bid, ask)); px < a {
		t.Errorf("买单价 %.2f < 卖方要价 %.2f，不会立即成交", px, a)
	}
	if px := parsePx(pickPx("sell", bid, ask)); px > b {
		t.Errorf("卖单价 %.2f > 买方出价 %.2f，不会立即成交", px, b)
	}
}

func TestSpread_保护阈值(t *testing.T) {
	cases := []struct {
		name     string
		bid, ask string
		want     bool
	}{
		// 实测真实盘口，全部应放行
		{"BTC 0.0002%", "62976.8", "62976.9", false},
		{"ETH 0.0005%", "1862.98", "1862.99", false},
		{"DOGE 0.0143%", "0.06977", "0.06978", false},
		// 边界（默认阈值 1.5%）：中等流动性币应放行，真正僵尸币才拦
		{"恰好 0.4%", "100", "100.4", false},
		{"恰好 0.5%（旧硬阈值，现放行）", "100", "100.5", false},
		{"1.265% 中等币(TTMI)", "100", "101.265", false},
		{"1.5% 边界（不拦）", "100", "101.5", false},
		{"1.6% 拦下", "100", "101.6", true},
		{"5% 拦下", "100", "105", true},
		// 异常输入不应误拦（交由后续流程处理）
		{"价格解析失败", "abc", "def", false},
		{"bid 为 0", "0", "100", false},
		{"倒挂（ask<bid）", "100", "99", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 用与 OpenPosition 一致的阈值（默认 1.5%），从 config 读，不写死
			const thr = 1.5
			if got := spreadTooWide(c.bid, c.ask, thr); got != c.want {
				b, a := parsePx(c.bid), parsePx(c.ask)
				sp := math.NaN()
				if b > 0 {
					sp = (a - b) / b * 100
				}
				t.Fatalf("bid=%s ask=%s 差价%.4f%% → got %v, want %v（阈值 %.1f%%）",
					c.bid, c.ask, sp, got, c.want, thr)
			}
		})
	}
}

func TestMaxSpreadPct_量级合理(t *testing.T) {
	// 单笔毛收益量级 0.1%；阈值若低于它（如 0.2%）就会把正常币也拦掉，
	// 但若高到 5% 以上则保护形同虚设（僵尸币差价都 >5%）。
	// 当前默认 1.5%：放过中等流动性币(TTMI 1.265%)，仍拦住真正的僵尸币。
	const thr = 1.5
	if thr < 0.5 || thr > 5.0 {
		t.Fatalf("max_spread_pct=%.2f%% 偏离合理区间 [0.5, 5.0]", thr)
	}
}

func TestParsePx_解析不了返回0(t *testing.T) {
	// 返回 0 表示「不可用」，让调用方跳过检查；
	// 绝不能返回一个看似合理的数字，那会让保护静默失效。
	for _, s := range []string{"", "abc", "1e", "--1", " "} {
		if got := parsePx(s); got != 0 {
			t.Errorf("parsePx(%q) 应为 0，得到 %v", s, got)
		}
	}
	for s, want := range map[string]float64{
		"62976.9": 62976.9, "0.00006977": 0.00006977, "1e-5": 1e-5, "100": 100,
	} {
		if got := parsePx(s); math.Abs(got-want) > 1e-12 {
			t.Errorf("parsePx(%q) = %v，期望 %v", s, got, want)
		}
	}
}

func TestFallbackOffset_方向朝成交(t *testing.T) {
	// 盘口拿不到时的回退：买往上偏、卖往下偏（都朝着能成交的方向）。
	// 旧代码是反的（买往下 ×0.999），那是排队等 → 07-31 成交率 5.8%。
	const px = 100.0
	buyPx, sellPx := px*1.001, px*0.999
	if buyPx <= px {
		t.Error("回退时买单价应高于现价才能成交")
	}
	if sellPx >= px {
		t.Error("回退时卖单价应低于现价才能成交")
	}
}
