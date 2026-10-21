package risk

// gate_p2fix_test.go — [P2 闸层修复回归 2026-10-21]
//   ① ValidateWindowSpecs 补 us_open_stock_block_summer/winter/weekend 三键校验
//   ② ValidateGateNums 补全数值键负值 + stock_panic 带拒一致性(违者单点模式兜底)
//   ③ btcUpPauseShortGate 0=off(pct<=0 放行, Enabled 含 pct>0)
//   ④ usOpenDstGate.Enabled 纳入 weekend 键
//   ⑤ stockTokenBlockGate 逐窗回退(选中窗空 → 回落 g.hours)
//   ⑥ 会话日归属统一 sessionDay(周六06:30 双闸回归)
//   ⑦ loss_cooldown 用 ctx.NowMs(bar 时刻) 保守延长冷却 —— 行为钉子

import (
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// ==================== ① ValidateWindowSpecs 美股币三窗补漏 ====================

func TestValidateWindowSpecsStockThreeWindows(t *testing.T) {
	cfg := Config{
		UsOpenStockBlock:        "00:00-24:00",
		UsOpenStockBlockSummer:  "23：00-06:00", // 全角冒号坏串
		UsOpenStockBlockWinter:  "23:00–06:00", // en-dash 坏串
		UsOpenStockBlockWeekend: "00:00-25:00", // 越界坏串
	}
	bad := ValidateWindowSpecs(cfg)
	for _, key := range []string{
		"gates.us_open_stock_block_summer",
		"gates.us_open_stock_block_winter",
		"gates.us_open_stock_block_weekend",
	} {
		if _, ok := bad[key]; !ok {
			t.Fatalf("美股币三窗坏串漏检 %s: %v", key, bad)
		}
	}
	if len(bad) != 3 {
		t.Fatalf("应恰好报出 3 个坏串(旧键是好串), got %v", bad)
	}
	// 三窗全好串零告警
	if got := ValidateWindowSpecs(Config{
		UsOpenStockBlockSummer: "20:00-07:00", UsOpenStockBlockWinter: "21:00-07:00",
		UsOpenStockBlockWeekend: "00:00-24:00",
	}); len(got) != 0 {
		t.Fatalf("好串必须零告警: %v", got)
	}
}

// ==================== ② ValidateGateNums 补全 + stock_panic 带拒一致性 ====================

func TestValidateGateNumsAllNumericKeys(t *testing.T) {
	// 全零 = 0=off 惯例, 合法不报
	if got := ValidateGateNums(Config{}); len(got) != 0 {
		t.Fatalf("0=off 必须零告警: %v", got)
	}
	// 负值逐键报出(float + int 全覆盖)
	cfg := Config{
		BtcUpPausePct: -1, VolGateK: -2, ChaseShortPct: -3, NightMom24Pct: -4,
		StockPanicBreadthPct: -5, StockPanicBreadthLowPct: -6,
		ShortTopProxPct: -7, ShortPumpMom24Pct: -8, DailyLossHaltPct: -9,
		MaxLongPos: -1, LossN: -2, LossBars: -3, ShortDynCap: -4, ShortDynWindow: -5,
	}
	bad := ValidateGateNums(cfg)
	for _, key := range []string{
		"gates.btc_up_pause_pct", "gates.vol_gate_k", "gates.chase_short_pct",
		"gates.night_mom24_pct", "gates.stock_panic_breadth_pct", "gates.stock_panic_breadth_low_pct",
		"gates.short_top_prox_pct", "gates.short_pump_mom24_pct", "gates.daily_loss_halt_pct",
		"gates.max_long_pos", "gates.loss_n", "gates.loss_bars",
		"gates.short_dyn_cap", "gates.short_dyn_window",
	} {
		if _, ok := bad[key]; !ok {
			t.Fatalf("负值数值键漏检 %s: %v", key, bad)
		}
	}
	if len(bad) != 14 {
		t.Fatalf("应恰好报出 14 个负值键, got %d: %v", len(bad), bad)
	}
}

func TestValidateGateNumsStockPanicBandConsistency(t *testing.T) {
	// 合法带拒 0.6/0.7 → 零告警
	if got := ValidateGateNums(Config{StockPanicBreadthPct: 0.7, StockPanicBreadthLowPct: 0.6}); len(got) != 0 {
		t.Fatalf("合法带拒(0.6<0.7)必须零告警: %v", got)
	}
	// lowPct >= pct = 自相矛盾 → 红字键
	for _, c := range []struct{ low, pct float64 }{
		{0.8, 0.7}, // 下沿越过上沿
		{0.7, 0.7}, // 恰等(带为空)
		{0.5, 0},   // 上沿 0=off 但下沿配了
	} {
		bad := ValidateGateNums(Config{StockPanicBreadthPct: c.pct, StockPanicBreadthLowPct: c.low})
		if _, ok := bad["gates.stock_panic_breadth_low_pct(带拒一致性)"]; !ok {
			t.Fatalf("low=%v pct=%v 带拒不一致未报: %v", c.low, c.pct, bad)
		}
	}
	// lowPct=0 = 旧单点模式, 合法
	if got := ValidateGateNums(Config{StockPanicBreadthPct: 0.7}); len(got) != 0 {
		t.Fatalf("单点模式(low=0)必须零告警: %v", got)
	}
}

// ==================== ② stock_panic 坏带拒 → 单点模式兜底 ====================

func TestStockPanicBandInconsistentFallsBackToSinglePoint(t *testing.T) {
	st := &PortfolioState{}
	sig := &contract.Signal{Symbol: "AAPL-USDT-SWAP", Side: contract.SideSell}
	ctx := func(b float64) contract.MarketCtx {
		return contract.MarketCtx{StockBreadth24h: b, StockBreadthOK: true}
	}
	// 合法带拒 0.6/0.7: 只禁 (0.6,0.7]
	legal := stockPanicGate{pct: 0.7, lowPct: 0.6}
	if ok, _ := legal.Allow(sig, st, ctx(0.65)); ok {
		t.Fatal("毒带 0.65 必须禁")
	}
	if ok, _ := legal.Allow(sig, st, ctx(0.9)); !ok {
		t.Fatal("80%+ 带(两臂皆正)必须放")
	}
	if ok, _ := legal.Allow(sig, st, ctx(0.5)); !ok {
		t.Fatal("带下沿之下必须放")
	}
	// 坏带拒 low=0.8 >= pct=0.7 → 按单点模式(>0.7 禁): 0.75 必须禁(坏带拒会静默放行它)
	broken := stockPanicGate{pct: 0.7, lowPct: 0.8}
	if ok, why := broken.Allow(sig, st, ctx(0.75)); ok {
		t.Fatalf("坏带拒必须回落单点模式拦 0.75>0.7, got allow (why=%q)", why)
	}
	if ok, _ := broken.Allow(sig, st, ctx(0.5)); !ok {
		t.Fatal("单点模式 0.5<=0.7 必须放")
	}
	// 单点模式正常臂(low=0)
	single := stockPanicGate{pct: 0.7}
	if ok, _ := single.Allow(sig, st, ctx(0.71)); ok {
		t.Fatal("单点模式 0.71>0.7 必须禁")
	}
	if ok, _ := single.Allow(sig, st, ctx(0.7)); !ok {
		t.Fatal("单点模式恰等 0.7 必须放(严格>)")
	}
}

// ==================== ③ btc_up_pause_short 0=off ====================

func TestBtcUpPauseShortGateZeroPctOff(t *testing.T) {
	st := &PortfolioState{BtcDayOpen: 100, BtcPrice: 110} // BTC +10%
	// pct=0 → 闸关(放行); 旧实现 on=true+pct=0 会把空单全拦(chg>=0 恒真)
	g0 := btcUpPauseShortGate{on: true, pct: 0}
	if g0.Enabled() {
		t.Fatal("pct=0 必须闸关(0=off 惯例)")
	}
	if ok, why := g0.Allow(sigSell(), st, contract.MarketCtx{}); !ok {
		t.Fatalf("pct=0 即使直接调 Allow 也必须放行, got %q", why)
	}
	// 现役值 2.0 行为不变
	g := btcUpPauseShortGate{on: true, pct: 2.0}
	if !g.Enabled() {
		t.Fatal("on=true pct=2.0 必须启用(现役行为)")
	}
	if ok, _ := g.Allow(sigSell(), st, contract.MarketCtx{}); ok {
		t.Fatal("BTC +10% >= 2% 必须禁空")
	}
	st2 := &PortfolioState{BtcDayOpen: 100, BtcPrice: 101}
	if ok, _ := g.Allow(sigSell(), st2, contract.MarketCtx{}); !ok {
		t.Fatal("BTC +1% < 2% 必须放行")
	}
	if ok, _ := g.Allow(sigBuy(), st, contract.MarketCtx{}); !ok {
		t.Fatal("多单不受 btc_up_pause 影响")
	}
}

// ==================== ④ usOpenDstGate weekend 键纳入 Enabled ====================

func TestUsOpenDstGateWeekendOnlyEnabled(t *testing.T) {
	g := usOpenDstGate{weekend: "23:00-06:00"} // 只配周末窗
	if !g.Enabled() {
		t.Fatal("weekend 键必须能单独开闸(旧实现静默跳过=周末窗死亡 fail-open)")
	}
	st := &PortfolioState{}
	// 周六 23:30 周末窗内 → 禁
	sat := time.Date(2026, 10, 17, 23, 30, 0, 0, AsiaShanghai).UnixMilli()
	if ok, _ := g.Allow(sigSell(), st, contract.MarketCtx{NowMs: sat, Backtest: true}); ok {
		t.Fatal("周六23:30 落周末窗必须禁")
	}
	// 周一 23:30 工作日(winter 未配) → 放
	mon := time.Date(2026, 10, 19, 23, 30, 0, 0, AsiaShanghai).UnixMilli()
	if ok, _ := g.Allow(sigSell(), st, contract.MarketCtx{NowMs: mon, Backtest: true}); !ok {
		t.Fatal("工作日 winter 未配必须放(该窗 off)")
	}
	// 三窗全空仍然禁用
	if (usOpenDstGate{}).Enabled() {
		t.Fatal("三窗全空必须禁用")
	}
}

// ==================== ⑤ stockTokenBlockGate 逐窗回退 ====================

func TestStockTokenBlockGateFallbackPerWindow(t *testing.T) {
	// 只配 summer + 旧键 hours: 冬令工作日/周末日回落 hours(旧实现直接放行=回退没落地)
	g := stockTokenBlockGate{hours: "21:20-23:00", summer: "20:00-07:00"}
	st := &PortfolioState{}
	sig := &contract.Signal{Symbol: "NVDA-USDT-SWAP", Side: contract.SideSell}
	at := func(y int, mo time.Month, d, h, mi int) contract.MarketCtx {
		return contract.MarketCtx{NowMs: time.Date(y, mo, d, h, mi, 0, 0, AsiaShanghai).UnixMilli(), Backtest: true}
	}
	// 冬令工作日(2026-11-16 周一)22:00: 选中窗 winter="" → 回落 hours 21:20-23:00 → 禁
	if ok, why := g.Allow(sig, st, at(2026, 11, 16, 22, 0)); ok {
		t.Fatalf("冬令日必须回落旧键 hours 并禁(22:00 在 21:20-23:00), got allow (why=%q)", why)
	}
	// 夏令工作日(2026-10-15 周四)21:30: 新键优先 summer 20:00-07:00 → 禁
	if ok, _ := g.Allow(sig, st, at(2026, 10, 15, 21, 30)); ok {
		t.Fatal("夏令日必须用 summer 窗禁")
	}
	// 周末(2026-10-17 周六)12:00: weekend="" → 回落 hours, 12:00 不在 21:20-23:00 → 放
	if ok, _ := g.Allow(sig, st, at(2026, 10, 17, 12, 0)); !ok {
		t.Fatal("周末日回落 hours 后 12:00 在窗外必须放")
	}
	// hours 也未配: 选中窗空 → 该窗 off(放行), 不 fail-closed
	g2 := stockTokenBlockGate{summer: "20:00-07:00"}
	if ok, _ := g2.Allow(sig, st, at(2026, 11, 16, 22, 0)); !ok {
		t.Fatal("冬令日 winter/hours 双空必须放(该窗 off)")
	}
}

// ==================== ⑥ 会话日统一 sessionDay + 周六06:30 双闸回归 ====================

func TestSessionDayUnify_Sat0630DoubleGate(t *testing.T) {
	// 周六 06:30 = 两阈值语义唯一分歧区(<7 归周五 / <6 归周六)。统一 sessionDay 后现役配置行为不变。
	sat := time.Date(2026, 10, 17, 6, 30, 0, 0, AsiaShanghai)
	// 统一语义钉子: 06:30 归昨晚(周五=工作日规则)
	if sd := sessionDay(sat); sd.Weekday() != time.Friday {
		t.Fatalf("sessionDay(周六06:30) 归属 = %v, want 周五(工作日规则)", sd.Weekday())
	}
	if sd := sessionDay(time.Date(2026, 10, 17, 7, 0, 0, 0, AsiaShanghai)); sd.Weekday() != time.Saturday {
		t.Fatal("07:00 起归当天(周六)")
	}
	ms := sat.UnixMilli()
	// 双闸回归 —— 两语义(<7/<6)在现役配置下结果一致, 这里钉死不变:
	// 美股币闸: <7=周五工作日窗 20:00-07:00 拦 / <6=周六周末窗 00:00-24:00 拦 → 两边都拦
	stock := stockTokenBlockGate{summer: "20:00-07:00", winter: "21:00-07:00", weekend: "00:00-24:00"}
	sig := &contract.Signal{Symbol: "NVDA-USDT-SWAP", Side: contract.SideSell}
	if ok, why := stock.Allow(sig, &PortfolioState{}, contract.MarketCtx{NowMs: ms, Backtest: true}); ok {
		t.Fatalf("周六06:30 美股币闸必须拦(两种语义都拦), got allow (why=%q)", why)
	}
	// usOpenDst 晚间闸: <7=周五工作日窗 21:20-06:00 不含06:30 / <6=周六周末窗 23:00-06:00 不含06:30
	//   → 两种语义都不拦(窗口06:00已收), 统一后行为不变
	dst := usOpenDstGate{summer: "21:20-06:00", winter: "22:20-06:00", weekend: "23:00-06:00"}
	if ok, why := dst.Allow(sigSell(), &PortfolioState{}, contract.MarketCtx{NowMs: ms, Backtest: true}); !ok {
		t.Fatalf("周六06:30 usOpenDst 现役窗口已收工必须放(两语义一致), got %q", why)
	}
	// 邻界: 周六 05:30 美股币闸/晚间闸都拦(窗口内), 行为同样两语义一致
	ms2 := time.Date(2026, 10, 17, 5, 30, 0, 0, AsiaShanghai).UnixMilli()
	if ok, _ := stock.Allow(sig, &PortfolioState{}, contract.MarketCtx{NowMs: ms2, Backtest: true}); ok {
		t.Fatal("周六05:30 美股币闸必须拦")
	}
	if ok, _ := dst.Allow(sigSell(), &PortfolioState{}, contract.MarketCtx{NowMs: ms2, Backtest: true}); ok {
		t.Fatal("周六05:30 usOpenDst 必须拦(周末窗23:00-06:00)")
	}
}

// ==================== ⑦ loss_cooldown bar 时刻保守延长(行为钉子) ====================

func TestLossCooldownBarTimeConservative(t *testing.T) {
	g := lossCooldownGate{on: true}
	now := bj(2026, 10, 8, 12, 0)
	// 墙钟已越过冷却点(+10min), 但 ctx.NowMs(bar, 慢5-10min) 还没到 → 必须继续拦(保守延长)
	withWall(t, now+10*60_000)
	st := &PortfolioState{CdUntil: map[string]int64{"X": now + 5*60_000}}
	if ok, _ := g.Allow(sigSell(), st, contract.MarketCtx{NowMs: now}); ok {
		t.Fatal("CdUntil > ctx.NowMs 必须继续冷却(有意用 bar 时刻, 保守延长, 不改墙钟)")
	}
	// 冷却点 <= bar 时刻 → 放(严格 >)
	st2 := &PortfolioState{CdUntil: map[string]int64{"X": now}}
	if ok, _ := g.Allow(sigSell(), st2, contract.MarketCtx{NowMs: now}); !ok {
		t.Fatal("CdUntil == ctx.NowMs 必须放(严格大于才拦)")
	}
}
