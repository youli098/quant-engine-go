package risk

import (
	"strings"
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// msBJ 北京时间 → 毫秒时间戳 (y=年, mo=月, d=日, h=北京时, mi=分)
func msBJ(y, mo, d, h, mi int) int64 {
	return time.Date(y, time.Month(mo), d, h, mi, 0, 0, time.UTC).
		Add(-8 * time.Hour).UnixMilli()
}

func sig(sym string, side contract.Side) *contract.Signal {
	return &contract.Signal{Symbol: sym, Side: side}
}

// TestStockBlockGate_夏冬令周末自动 [2026-10-11 美股放开] 美股币时段闸:
// 夏令07:00-20:00可开 / 冬令07:00-21:00 / 周末全禁 [10-11判决, 10-19收工提前] — 只管美股币, 加密零影响。
func TestStockBlockGate_夏冬令周末自动(t *testing.T) {
	g := stockTokenBlockGate{
		summer: "20:00-07:00", winter: "21:00-07:00", weekend: "00:00-24:00", // [10-19 收工提前] 20-21:20入场扛穿美盘开盘绞肉机(21点入场10月-1.98U/笔, SHAZ 21:15进21:33开盘针扫死-42U)
	}
	cases := []struct {
		name string
		ms   int64
		sym  string
		want bool // true=放行
	}{
		{"夏工作日 21:00 禁(10-19收工提前20:00)", msBJ(2026, 7, 15, 21, 0), "UNH-USDT-SWAP", false},
		{"夏工作日 19:59 开(收工前进场)", msBJ(2026, 7, 15, 19, 59), "UNH-USDT-SWAP", true},
		{"夏工作日 20:00 禁(整点收工)", msBJ(2026, 7, 15, 20, 0), "UNH-USDT-SWAP", false},
		{"夏工作日 21:30 禁", msBJ(2026, 7, 15, 21, 30), "UNH-USDT-SWAP", false},
		{"夏工作日 12:00 开", msBJ(2026, 7, 15, 12, 0), "UNH-USDT-SWAP", true},
		{"夏工作日 07:00 开(整点开门)", msBJ(2026, 7, 15, 7, 0), "UNH-USDT-SWAP", true},
		{"夏工作日 06:59 禁", msBJ(2026, 7, 15, 6, 59), "UNH-USDT-SWAP", false},
		{"冬工作日 21:30 禁(冬令窗21:00收工)", msBJ(2026, 12, 10, 21, 30), "TSLA-USDT-SWAP", false},
		{"冬工作日 20:30 开(冬令21:00才收)", msBJ(2026, 12, 10, 20, 30), "TSLA-USDT-SWAP", true},
		{"冬工作日 22:30 禁", msBJ(2026, 12, 10, 22, 30), "TSLA-USDT-SWAP", false},
		{"周六 22:30 禁(周末全禁 [10-11 判决])", msBJ(2026, 7, 18, 22, 30), "UNH-USDT-SWAP", false},
		{"周六 12:00 禁(周末全禁)", msBJ(2026, 7, 18, 12, 0), "UNH-USDT-SWAP", false},
		{"周六 23:30 禁", msBJ(2026, 7, 18, 23, 30), "UNH-USDT-SWAP", false},
		{"周日午 禁(周末全禁)", msBJ(2026, 7, 19, 12, 0), "UNH-USDT-SWAP", false},
		{"周一凌晨01:00 禁(会话日=周日→周末窗)", msBJ(2026, 7, 20, 1, 0), "UNH-USDT-SWAP", false},
		{"周五夜23:30 禁(工作日规则)", msBJ(2026, 7, 17, 23, 30), "UNH-USDT-SWAP", false},
		{"加密币 22:00 放行(分家证据)", msBJ(2026, 7, 15, 22, 0), "BTC-USDT-SWAP", true},
	}
	for _, c := range cases {
		ctx := contract.MarketCtx{Backtest: true, NowMs: c.ms}
		got, why := g.Allow(sig(c.sym, contract.SideSell), nil, ctx)
		if got != c.want {
			t.Errorf("%s: got=%v want=%v why=%q", c.name, got, c.want, why)
		}
		if !got && !strings.Contains(why, "us_open_stock_block") {
			t.Errorf("%s: 拦截理由应含闸名, got=%q", c.name, why)
		}
	}
	// 旧键回退(全年单窗)
	g2 := stockTokenBlockGate{hours: "00:00-24:00"}
	if got, _ := g2.Allow(sig("UNH-USDT-SWAP", contract.SideSell), nil, contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 7, 15, 12, 0)}); got {
		t.Error("旧键全天禁应拦")
	}
	if got, _ := g2.Allow(sig("BTC-USDT-SWAP", contract.SideSell), nil, contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 7, 15, 12, 0)}); !got {
		t.Error("旧键不应拦加密币")
	}
}

// TestStockPanicGate_灾难闸 [2026-10-11] 板块普涨禁空: 只管美股币空单, 阈值严格大于才拦。
func TestStockPanicGate_灾难闸(t *testing.T) {
	g := stockPanicGate{pct: 0.70}
	mk := func(br float64, ok bool) contract.MarketCtx {
		return contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 7, 15, 12, 0),
			StockBreadth24h: br, StockBreadthOK: ok}
	}
	if got, _ := g.Allow(sig("UNH-USDT-SWAP", contract.SideSell), nil, mk(0.71, true)); got {
		t.Error("广度71%>70% 应拦空")
	}
	if got, _ := g.Allow(sig("UNH-USDT-SWAP", contract.SideSell), nil, mk(0.69, true)); !got {
		t.Error("广度69% 应放行")
	}
	if got, _ := g.Allow(sig("UNH-USDT-SWAP", contract.SideSell), nil, mk(0.70, true)); !got {
		t.Error("恰好70% 应放行(严格>)")
	}
	if got, _ := g.Allow(sig("UNH-USDT-SWAP", contract.SideBuy), nil, mk(0.99, true)); !got {
		t.Error("多单不受灾难闸影响")
	}
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), nil, mk(0.99, true)); !got {
		t.Error("加密币不受灾难闸影响(分家证据)")
	}
	if got, _ := g.Allow(sig("UNH-USDT-SWAP", contract.SideSell), nil, mk(0.99, false)); !got {
		t.Error("广度未知应 fail-open")
	}
	gOff := stockPanicGate{pct: 0}
	if got, _ := gOff.Allow(sig("UNH-USDT-SWAP", contract.SideSell), nil, mk(0.99, true)); !got {
		t.Error("pct=0 闸应关闭")
	}
}

// TestStockPanicGate_带拒毒带 [2026-10-19 重判改带拒] 只禁(low,pct]毒带, 两头放行。
// 行为级依据: gate-audit-1019 重判表(run_ab4同款几何两档阈值) 60-70%带两臂皆负=真毒带,
// 70-80%/80%+两臂皆正 → 旧单点>70%全禁=拦错带, 带拒臂总账+164/+178 胜全部。
func TestStockPanicGate_带拒毒带(t *testing.T) {
	g := stockPanicGate{pct: 0.70, lowPct: 0.60}
	mk := func(br float64, ok bool) contract.MarketCtx {
		return contract.MarketCtx{Backtest: true, NowMs: msBJ(2026, 7, 15, 12, 0),
			StockBreadth24h: br, StockBreadthOK: ok}
	}
	cases := []struct {
		name string
		br   float64
		want bool // true=放行
	}{
		{"55% 放行(带下)", 0.55, true},
		{"60% 放行(下沿不含, 与分桶(lo,hi]同口径)", 0.60, true},
		{"60.5% 禁(贴下沿入毒带)", 0.605, false},
		{"65% 禁(毒带正中)", 0.65, false},
		{"70% 禁(上沿含)", 0.70, false},
		{"70.5% 放行(带上外)", 0.705, true},
		{"90% 放行(极端普涨=回归好日子, 重判两臂皆正)", 0.90, true},
	}
	for _, c := range cases {
		got, why := g.Allow(sig("UNH-USDT-SWAP", contract.SideSell), nil, mk(c.br, true))
		if got != c.want {
			t.Errorf("%s: got=%v want=%v why=%q", c.name, got, c.want, why)
		}
		if !got && !strings.Contains(why, "毒带") {
			t.Errorf("%s: 带拒拦截理由应含'毒带', got=%q", c.name, why)
		}
	}
	if got, _ := g.Allow(sig("UNH-USDT-SWAP", contract.SideBuy), nil, mk(0.65, true)); !got {
		t.Error("带拒模式: 多单不受影响")
	}
	if got, _ := g.Allow(sig("BTC-USDT-SWAP", contract.SideSell), nil, mk(0.65, true)); !got {
		t.Error("带拒模式: 加密币不受影响")
	}
	if got, _ := g.Allow(sig("UNH-USDT-SWAP", contract.SideSell), nil, mk(0.65, false)); !got {
		t.Error("带拒模式: 广度未知应 fail-open")
	}
}
