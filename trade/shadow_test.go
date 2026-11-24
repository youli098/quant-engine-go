package trade

import (
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"quant-engine/okx"
)

// [2026-10-26 纯影子·占床] 行为级回归: 影子仓必须占床、按触发价结算、复用生产冷却/连亏状态机。
func newShadowExec(maxPos int) *Executor {
	e := NewExecutor(&okx.Client{}, maxPos, 0.0005, 2, 4, 180, 360, 1.5)
	SetObserveOnly(true)
	return e
}

// 1) 影子仓真的占床: 4 张床占满后第 5 个必须被拒(这是"和实盘一模一样"的核心)
func TestShadowOccupiesBeds(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	syms := []string{"A-USDT-SWAP", "B-USDT-SWAP", "C-USDT-SWAP", "D-USDT-SWAP"}
	for _, s := range syms {
		if err := e.OpenShadowPosition(s, "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
			t.Fatalf("开影子仓 %s 失败: %v", s, err)
		}
	}
	if n := len(e.GetShadowPositions()); n != 4 {
		t.Fatalf("影子仓应占满 4 床(shadowPos), 实际 %d", n)
	}
	if err := e.OpenShadowPosition("E-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err == nil {
		t.Fatal("满仓后第 5 个影子仓必须被拒(否则影子单量会多于实盘)")
	}
	// 一币一仓
	if err := e.OpenShadowPosition(syms[0], "sell", 10, 100, 12, 24, 10, 360, false, 0); err == nil {
		t.Fatal("同币重复开影子仓必须被拒")
	}
}

// 2) 止损按触发价 + 0.3pp 穿仓结算, 且平仓后释放床位
func TestShadowStopLossSettlement(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("X-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	p := e.shadowPos["X-USDT-SWAP"]
	if p == nil || !p.Shadow {
		t.Fatal("影子仓未写入 positions 表")
	}
	wantSL := 100 * 1.12
	if diff := p.StopLoss - wantSL; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("空单止损价应为 112, 实际 %v", p.StopLoss)
	}
	mv := p.StopLoss/p.EntryPrice - 1
	e.shadowClose(p, "影子OCO止损", p.EntryPrice*(1+mv+0.003))
	if n := len(e.GetPositions()); n != 0 {
		t.Fatalf("平仓后床位数应为 0, 实际 %d", n)
	}
	n, sum, pf, wr := e.ShadowStats()
	// 期望: -(12% + 0.3pp 穿仓) - 0.1% 费 = -12.40%
	if n != 1 || sum > -12.2 || sum < -12.6 {
		t.Fatalf("止损结算异常: n=%d sum=%.3f%% (期望≈-12.40%%)", n, sum)
	}
	if pf != 0 || wr != 0 {
		t.Fatalf("亏损单应使 PF=0 胜率=0, 实际 pf=%.2f wr=%.2f", pf, wr)
	}
}

// 3) 止盈按 TP 价结算; 盈利单要计入 PF/胜率
func TestShadowTakeProfitSettlement(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("Y-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	p := e.shadowPos["Y-USDT-SWAP"]
	if tp := p.TakeProfit; tp > 100*0.77 || tp < 100*0.75 {
		t.Fatalf("空单止盈价应≈76, 实际 %v", tp)
	}
	e.shadowClose(p, "影子OCO止盈", p.TakeProfit)
	n, sum, pf, wr := e.ShadowStats()
	if n != 1 || sum < 23.8 || sum > 24.0 {
		t.Fatalf("止盈结算异常: n=%d sum=%.3f%% (期望≈23.9%%)", n, sum)
	}
	if wr != 1 || pf < 50 {
		t.Fatalf("盈利单应胜率100%%/PF=99, 实际 wr=%.2f pf=%.2f", wr, pf)
	}
}

// 4) [2026-11-24 语义反转] 影子平仓必须写【影子自己的】冷却, 绝不动实盘风控状态。
//
//	旧语义(<=11-23): shadowClose 直接调 setCooldownByPnl —— 那是实盘共用的状态机,
//	一次影子平仓会同时改 e.cooldowns / e.lossStreak / e.coinDayLoss / e.recentPnl,
//	等于"影子在一个币上连亏两笔 → 把那个币给实盘封 24 小时"。并行影子必须完全隔离。
//	冷却时长仍用同一套 reentryCooldownMin(与实盘同规则), 只是状态表分开。
func TestShadowCloseIsolatesCooldownState(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	for i := 0; i < 2; i++ {
		if err := e.OpenShadowPosition("Z-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
			t.Fatal(err)
		}
		p := e.shadowPos["Z-USDT-SWAP"]
		e.shadowClose(p, "影子OCO止损", 112.5)
	}
	e.mu.RLock()
	sdUntil, hasShadowCD := e.shadowCooldowns["Z-USDT-SWAP"]
	_, hasLiveCD := e.cooldowns["Z-USDT-SWAP"]
	streak := e.lossStreak["Z-USDT-SWAP"]
	e.mu.RUnlock()

	if !hasShadowCD {
		t.Fatalf("影子平仓后必须写自己的冷却表(shadowCooldowns) —— 否则同币会立刻重开")
	}
	if d := time.Until(sdUntil); d <= 0 {
		t.Fatalf("影子冷却应在未来, 实际 %v", d)
	}
	if hasLiveCD {
		t.Fatalf("影子平仓写了实盘冷却表 —— 会把实盘的币封掉")
	}
	if streak != 0 {
		t.Fatalf("影子平仓污染了实盘连亏计数(实际 %d)", streak)
	}
}

func TestCheckShadowPositionsDrivesInLiveMode(t *testing.T) {
	b, err := os.ReadFile("shadow.go")
	if err != nil {
		t.Fatalf("读 shadow.go: %v", err)
	}
	body := string(b)
	i := strings.Index(body, "func (e *Executor) CheckShadowPositions() {")
	if i < 0 {
		t.Fatal("找不到 CheckShadowPositions")
	}
	seg := body[i:]
	if len(seg) > 1500 {
		seg = seg[:1500]
	}
	if strings.Contains(seg, "observeOnly.Load()") {
		t.Errorf("CheckShadowPositions 函数体里又出现 observeOnly.Load() —— 实盘模式下影子仓会永远不平")
	}
}

// 6) 影子账户: 虚拟启动资金(默认100U) — 不读真实权益, 盈亏滚进影子权益, 平仓释放保证金
func TestShadowVirtualAccount(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	SetShadowStartEquity(100)
	e.shadowInited = false // 强制按虚拟资金新开(避免读到磁盘上的历史影子账)

	eq, used := e.ShadowAccount()
	if eq != 100 || used != 0 {
		t.Fatalf("影子账户应以虚拟 100U 起账, 实际 eq=%.2f used=%.2f", eq, used)
	}
	// 手工塞一个影子仓: 名义 100U(10张 × 价10 × ctVal1), 已占保证金 25U
	e.mu.Lock()
	e.shadowMarginUsed = 25
	e.shadowPos["V-USDT-SWAP"] = &Position{
		Symbol: "V-USDT-SWAP", Side: "sell", EntryPrice: 10, Size: 10, CtVal: 1,
		StopLoss: 11.2, TakeProfit: 7.6, Filled: true, FilledAt: time.Now(),
		HoldMaxMin: 360, Shadow: true, ShadowMargin: 25, AlgoID: "SHADOW",
	}
	e.mu.Unlock()

	e.shadowClose(e.shadowPos["V-USDT-SWAP"], "影子OCO止盈", 9.5) // 空单 +4.9% 净
	eq2, used2 := e.ShadowAccount()
	if eq2 < 104.8 || eq2 > 105.0 {
		t.Fatalf("影子权益应滚到≈104.9, 实际 %.3f", eq2)
	}
	if used2 != 0 {
		t.Fatalf("平仓后应释放全部保证金, 实际 used=%.2f", used2)
	}
}

// 7) 回撤刹车取值源: 观察模式必须用影子峰值(不能拿真账户峰值压影子, 否则永远在刹车)
func TestShadowPeakIsolatedFromReal(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	SetShadowStartEquity(100)
	e.shadowInited = false
	if p := e.ShadowPeakOr(300); p != 100 {
		t.Fatalf("观察模式应返回影子峰值100, 实际 %v", p)
	}
	// 一笔 +4.9% 盈利 → 影子权益/峰值 104.9
	e.mu.Lock()
	e.shadowPos["P-USDT-SWAP"] = &Position{
		Symbol: "P-USDT-SWAP", Side: "sell", EntryPrice: 10, Size: 10, CtVal: 1,
		StopLoss: 11.2, TakeProfit: 7.6, Filled: true, FilledAt: time.Now(),
		HoldMaxMin: 360, Shadow: true, ShadowMargin: 20, AlgoID: "SHADOW",
	}
	e.mu.Unlock()
	e.shadowClose(e.shadowPos["P-USDT-SWAP"], "影子OCO止盈", 9.5)
	if p := e.ShadowPeakOr(300); p < 104.8 || p > 105.0 {
		t.Fatalf("影子峰值应≈104.9, 实际 %v", p)
	}
	// 非观察模式: 用真实峰值
	SetObserveOnly(false)
	if p := e.ShadowPeakOr(300); p != 300 {
		t.Fatalf("非观察模式应返回真实峰值300, 实际 %v", p)
	}
}

// 8) 跳空口径: 价格已越过"止损触发价+穿仓"时按实际价结算(不按理想触发价, 防低估亏损)
func TestShadowGapSettlement(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("G-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	p := e.shadowPos["G-USDT-SWAP"]
	// 价格 120 已远越过 SL112+穿仓112.3 → 应按 120 结算 ≈ -20.1%
	if !e.ShadowTryExit(p, 120) {
		t.Fatal("越过止损应结算")
	}
	n, sum, _, _ := e.ShadowStats()
	if n != 1 || sum > -19.8 || sum < -20.4 {
		t.Fatalf("跳空结算应≈-20.1%%, 实际 n=%d sum=%.3f%%", n, sum)
	}
}

// 9) 正常触发仍按"触发价+0.3pp穿仓"(价格略超止损但没跳空)
func TestShadowNormalTriggerUsesSlip(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("H-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	e.ShadowTryExit(e.shadowPos["H-USDT-SWAP"], 112.1) // 触发但未越过 112.3
	_, sum, _, _ := e.ShadowStats()
	if sum > -12.2 || sum < -12.6 {
		t.Fatalf("正常触发应≈-12.40%%, 实际 %.3f%%", sum)
	}
}

// 10) 数据缺口打标: 上次拿价 >5min 时, 平仓原因带 (数据缺口Xs)
func TestShadowStaleTag(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("S-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	var got string
	e.onCloseLog = func(msg string) { got = msg }
	e.mu.Lock()
	e.shadowPos["S-USDT-SWAP"].ShadowLastPx = time.Now().Add(-11 * time.Minute)
	e.mu.Unlock()
	e.ShadowTryExit(e.shadowPos["S-USDT-SWAP"], 113)
	if got == "" || !strings.Contains(got, "数据缺口") {
		t.Fatalf("应带数据缺口标记, 实际 %q", got)
	}
}

// 11) 影子持仓跨重启: 落盘 → 新实例读回同一批影子仓(床不"放飞")
func TestShadowPositionsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	os.Setenv("SHADOW_STATE_DIR", dir)
	e1 := newShadowExec(4)
	SetObserveOnly(true)
	if err := e1.OpenShadowPosition("R-USDT-SWAP", "sell", 10, 100, 12, 24, 6, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	eq1, _ := e1.ShadowAccount()
	e2 := newShadowExec(4) // 模拟重启(同一状态目录)
	e2.RestoreShadowPositions()
	pos := e2.GetShadowPositions() // [2026-11-24 分表] 影子仓在 shadowPos
	p := pos["R-USDT-SWAP"]
	if p == nil || !p.Shadow {
		t.Fatalf("重启后影子仓应被装回, 实际 %v", pos)
	}
	if math.Abs(p.StopLoss-112) > 1e-6 || math.Abs(p.TakeProfit-76) > 1e-6 || p.Leverage != 6 {
		t.Fatalf("恢复字段不符: SL=%v TP=%v lev=%d", p.StopLoss, p.TakeProfit, p.Leverage)
	}
	eq2, _ := e2.ShadowAccount()
	if eq2 != eq1 {
		t.Fatalf("影子权益应续跑: %.2f vs %.2f", eq1, eq2)
	}
	SetObserveOnly(false)
}

// 12) 10 秒可见性用的快照: 权益/浮动/保证金/持仓/累计
func TestShadowSnapshot(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	SetShadowStartEquity(100)
	e.shadowInited = false
	if err := e.OpenShadowPosition("N-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.shadowPos["N-USDT-SWAP"].CtVal = 1 // 单测无合约规格缓存, 手工补面值(否则名义=0)
	e.mu.Unlock()
	r := e.ShadowSnapshot(map[string]float64{"N-USDT-SWAP": 95})
	// 名义 = 10张 × 100 × ctVal1 = 1000U → 空单跌 5% = +50U
	if r.N != 1 || r.Equity < 99.9 || r.Unrealized < 49.5 || r.Unrealized > 50.5 {
		t.Fatalf("快照异常: N=%d eq=%.2f upl=%.3f", r.N, r.Equity, r.Unrealized)
	}
	if !strings.Contains(r.Brief(), "N-USDT-SWAP+5.0%") {
		t.Fatalf("持仓简报不符: %q", r.Brief())
	}
}

// [2026-11-03 补漏回归] 观察态走的是 OpenShadowPosition 这条平行路径, 资格必须随入参落地。
// 漏传 → 影子仓 LossExtend 恒 false → 超时续期在观察态永不生效(实测 BOT 21:36 到点即平)。
func TestShadowOpenCarriesLossExtend(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	if err := e.OpenShadowPosition("Q-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, true, 0); err != nil {
		t.Fatal(err)
	}
	if p := e.shadowPos["Q-USDT-SWAP"]; p == nil || !p.LossExtend {
		t.Fatal("lr_short 影子仓必须带 LossExtend=true, 否则超时续期不生效")
	}
	if err := e.OpenShadowPosition("P-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 360, false, 0); err != nil {
		t.Fatal(err)
	}
	if p := e.shadowPos["P-USDT-SWAP"]; p == nil || p.LossExtend {
		t.Fatal("funding_short/extreme_dip_long 等无资格腿不得带续期标记")
	}
}

// [2026-11-07] 影子账户收益率口径回归: AcctPct(权益/启动资金-1) 才是真实战绩。
//
//	SumPct(逐笔收益率之和) 会因单仓只占权益一部分而成倍高估 —— 实盘曾出现日志打 +61.6%
//	而看板(前端 eqPct) 打 +49.9% 两块屏幕打架, 就是拿 SumPct 当战绩用了。
//	本测试用"名义只占权益 10%"的仓把两个口径的差距钉死, 任何回退都会红。
func TestShadowAcctPctVsSumPct(t *testing.T) {
	os.Setenv("SHADOW_STATE_DIR", t.TempDir())
	e := newShadowExec(4)
	defer SetObserveOnly(false)
	defer SetShadowStartEquity(100)
	SetShadowStartEquity(1000)
	e.shadowInited = false
	if eq, _ := e.ShadowAccount(); eq != 1000 {
		t.Fatalf("影子应以 1000 起账, 实际 %.2f", eq)
	}
	// 名义 100U = 权益的 10%: 空单 10→9.5, 价格收益 +5%, 账户只该涨 ≈+0.49%
	e.mu.Lock()
	e.shadowPos["AP-USDT-SWAP"] = &Position{
		Symbol: "AP-USDT-SWAP", Side: "sell", EntryPrice: 10, Size: 10, CtVal: 1,
		StopLoss: 11.2, TakeProfit: 7.6, Filled: true, FilledAt: time.Now(),
		HoldMaxMin: 360, Shadow: true, ShadowMargin: 25, AlgoID: "SHADOW",
	}
	e.mu.Unlock()
	e.shadowClose(e.shadowPos["AP-USDT-SWAP"], "影子OCO止盈", 9.5)

	r := e.ShadowSnapshot(nil)
	if r.StartEquity != 1000 {
		t.Fatalf("ShadowReport.StartEquity 应为 1000, 实际 %.2f", r.StartEquity)
	}
	if math.Abs(r.AcctPct-0.49) > 0.02 {
		t.Fatalf("账户收益率应≈+0.49%%(名义仅占权益10%%), 实际 %+.2f%%", r.AcctPct)
	}
	if math.Abs(r.SumPct-4.9) > 0.02 {
		t.Fatalf("逐笔合计应≈+4.90%%, 实际 %+.2f%%", r.SumPct)
	}
	if r.AcctPct >= r.SumPct {
		t.Fatalf("两个口径不可互换: 账户 %+.2f%% 必须小于逐笔合计 %+.2f%%", r.AcctPct, r.SumPct)
	}
	if math.Abs((r.Equity/r.StartEquity-1)*100-r.AcctPct) > 1e-9 {
		t.Fatalf("AcctPct 必须恒等于 Equity/StartEquity-1")
	}
}
