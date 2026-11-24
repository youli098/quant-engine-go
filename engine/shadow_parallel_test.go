package engine

import (
	"os"
	"strings"
	"testing"
)

// TestShadowParallelSwitch 开关语义: 默认关, 只有显式真值才开。
// 默认必须关 —— 这个分支一旦默认开, 每个实盘仓都会多出一个影子仓,
// 影子账本的统计口径立刻被污染(它本来是"若用观察模式会怎样"的独立记录)。
func TestShadowParallelSwitch(t *testing.T) {
	cases := []struct {
		env  string
		want bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"no", false},
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{" yes ", true},
	}
	for _, c := range cases {
		t.Setenv("SHADOW_PARALLEL", c.env)
		if got := shadowParallel(); got != c.want {
			t.Fatalf("SHADOW_PARALLEL=%q → %v, want %v", c.env, got, c.want)
		}
	}
}

// TestShadowParallelIsIndependentScan 契约测试: 并行影子必须是【独立扫描】而不是【复制实盘】。
//
// 用户 2026-11-24 指出: "影子跟着实盘去开单, 那不跟实盘一模一样吗" —— 正确。
// 复制实盘时两者只差"止损由谁触发", 而选单差异(实盘满仓漏掉的信号影子会做)才是
// 影子止损率 4.6% vs 实盘 8.9% 的主要来源。所以分支必须满足:
//
//  1. 位于 observe 分支【之前】且位于实盘下单【之前】—— 影子要能开实盘因满仓而漏掉的单;
//  2. 带 !trade.IsObserveOnly() 守卫(观察模式下由原 observe 分支负责, 不能重复开);
//  3. 用信号几何 c.sig.SLPct / c.sig.TPPct(独立账户口径), 不用 outcome(那是实盘成交后才有);
//  4. 不得含 continue(会跳过实盘下单)。
func TestShadowParallelIsIndependentScan(t *testing.T) {
	b, err := os.ReadFile("engine_scan.go")
	if err != nil {
		t.Fatalf("读 engine_scan.go: %v", err)
	}
	src := string(b)

	// [2026-11-24] 守卫后面还跟了冷却判定(!ShadowInCooldown), 用前缀匹配。
	iPar := strings.Index(src, "if shadowParallel() && !trade.IsObserveOnly()")
	if iPar < 0 {
		t.Fatalf("找不到独立扫描的并行影子分支(必须带 !trade.IsObserveOnly() 守卫)")
	}
	iOpen := strings.Index(src, "outcome, err, ok := openWithTimeout(")
	iLive := strings.Index(src, "[下单成功]")
	if iOpen < 0 || iLive < 0 {
		t.Fatalf("找不到锚点: openWithTimeout=%d 下单成功=%d", iOpen, iLive)
	}

	// [2026-11-24 语义反转] 影子必须在实盘下单【成功之后】才开仓。
	//
	//	旧语义(<=11-24 白天): 必须在实盘下单之前 —— 理由是"放在之后=复制实盘"。
	//	实测反例 POET: 影子 18:16:18 开仓 48 张, 实盘 18:16:19 被 MAX_DEV 拦下
	//	(盘口偏离信号基准 0.861% > 0.50%) 并回滚 → 影子持有一笔实盘永远不会做的单, 污染对照。
	//	而"选单差异"那条样本不受影响: 实盘满仓时走 openParallelShadowOnFullBeds(影子独立扫自己 4 床)。
	if iPar < iOpen {
		t.Errorf("并行影子分支在 openWithTimeout 之前 —— 实盘被闸拦掉的单影子会照样持有(POET 伪样本)")
	}
	if iPar < iLive {
		t.Errorf("并行影子分支在 [下单成功] 之前 —— 必须等实盘下单成功才开影子")
	}

	// 取 3000 字窗口(约 45 行)。不用内层 if 的右括号做截断锚点 —— 那会提前截断;
	// 2026-11-24 上午踩过一次, 误报"钩子在 return 之后"。
	seg := src[iPar:]
	if len(seg) > 3000 {
		seg = seg[:3000]
	}
	for _, must := range []string{
		"OpenShadowPosition(",
		"shadowSizeFor(",
		"c.sig.SLPct",
		"c.sig.TPPct",
		"c.price",
		"trade.TrailArmForScore(",
	} {
		if !strings.Contains(seg, must) {
			t.Errorf("并行影子分支缺少 %q", must)
		}
	}
	// 尺寸必须走 shadowSizeFor(影子权益基数), 不得直接复用实盘 size。
	if strings.Contains(seg, "OpenShadowPosition(c.symbol, c.sig.Direction, size,") {
		t.Errorf("影子直接复用实盘 size —— 保证金会与实盘持平(实测 FLNC/POET $46 vs 应为 $378)")
	}
	if strings.Contains(seg, "continue") {
		t.Errorf("并行影子分支里出现 continue —— 会跳过实盘下单后续逻辑")
	}
}

// TestShadowSizeUsesShadowEquity [2026-11-24] 影子尺寸必须以【影子自己的权益】为基数。
//
//	事故: 主循环那条路直接复用实盘 size, 实测 FLNC/POET 影子保证金各 $46 = 实盘持平,
//	而影子权益 $2168 按 min(0.698, 0.144/(SL×1.5), 0.70) 应为 $378。同一账户里
//	BOT/ROK($1570, 满仓钩子开的) 与 FLNC/POET($184, 主循环开的) 差 8.1 倍, 无法对比。
func TestShadowSizeUsesShadowEquity(t *testing.T) {
	b, err := os.ReadFile("shadow_parallel_full.go")
	if err != nil {
		t.Fatalf("读 shadow_parallel_full.go: %v", err)
	}
	src := string(b)
	i := strings.Index(src, "func (e *Engine) shadowSizeFor(")
	if i < 0 {
		t.Fatalf("找不到 shadowSizeFor —— 尺寸必须有唯一出处")
	}
	j := strings.Index(src[i:], string([]byte{10, 125, 10})) // 函数体结束锚点
	if j < 0 {
		t.Fatalf("shadowSizeFor 函数体未闭合")
	}
	body := src[i : i+j]
	for _, must := range []string{"ShadowAccount()", "posx", "riskPct", "capX", "alignOrderSize"} {
		if !strings.Contains(body, must) {
			t.Errorf("shadowSizeFor 缺少 %q", must)
		}
	}
	if strings.Contains(body, "GetPositions()") || strings.Contains(body, "paperBal") {
		t.Errorf("shadowSizeFor 用了实盘权益源 —— 必须用 ShadowAccount()")
	}
	// 两条开仓路径都必须走 shadowSizeFor, 不得再有内联公式副本。
	if n := strings.Count(src, "frac = math.Min(posx"); n != 1 {
		t.Errorf("内联尺寸公式出现 %d 次(应为 1, 唯一出处=shadowSizeFor)", n)
	}
}

// TestShadowParallelFullBedsHook 契约: 实盘满仓分支必须先给影子开仓再 return。
//
// 实测 2026-11-24 14:33 上产后实盘 4/4 满仓, 全程零 [并行影子] —— 因为主循环里的影子分支
// 在 `remainingSlots<=0 { ...; return }` 之后。而"影子做实盘满仓漏掉的单"正是本次对照的核心
// (回测里 OKTA/AI#2 就是实盘没床漏掉、随后止损的)。这里钉死调用点顺序。
func TestShadowParallelFullBedsHook(t *testing.T) {
	b, err := os.ReadFile("engine_scan.go")
	if err != nil {
		t.Fatalf("读 engine_scan.go: %v", err)
	}
	src := string(b)

	iFull := strings.Index(src, "if remainingSlots <= 0 {")
	if iFull < 0 {
		t.Fatalf("找不到满仓分支 remainingSlots <= 0")
	}
	// 取满仓分支的窗口: 从 if 起点往后 800 字(足够覆盖到裸 return)。
	win := src[iFull:]
	if len(win) > 800 {
		win = win[:800]
	}
	iHook := strings.Index(win, "openParallelShadowOnFullBeds(candidates)")
	if iHook < 0 {
		t.Fatalf("满仓分支里没有 openParallelShadowOnFullBeds —— 满仓时影子不会开仓")
	}
	// 钩子之后必须紧跟 return(说明它在 return 之前执行), 且中间不能再有裸 return。
	after := win[iHook:]
	iRet := strings.Index(after, "return")
	if iRet < 0 || iRet > 120 {
		t.Errorf("openParallelShadowOnFullBeds 之后没有紧跟 return(距离 %d) —— 调用点顺序可疑", iRet)
	}
}
