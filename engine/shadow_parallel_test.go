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
	// observe 分支要取【并行影子之后】的那一个 —— 文件前面别处也可能有 IsObserveOnly 判断。
	iObs := strings.Index(src[iPar:], "if trade.IsObserveOnly() {")
	iLive := strings.Index(src, "[下单成功]")
	if iObs < 0 || iLive < 0 {
		t.Fatalf("找不到锚点: observe(+%d) 下单成功=%d", iObs, iLive)
	}
	if iObs < 0 {
		t.Errorf("并行影子分支之后没有 observe 分支")
	}
	if iPar > iLive {
		t.Errorf("并行影子分支在实盘下单之后 —— 那就变成复制实盘, 选单差异测不出来了")
	}

	seg := src[iPar:]
	if end := strings.Index(seg, "\n\t\tif trade.IsObserveOnly() {"); end > 0 {
		seg = seg[:end]
	}
	for _, must := range []string{
		"OpenShadowPosition(",
		"c.sig.SLPct",
		"c.sig.TPPct",
		"c.price",
		"trade.TrailArmForScore(",
	} {
		if !strings.Contains(seg, must) {
			t.Errorf("并行影子分支缺少 %q", must)
		}
	}
	if strings.Contains(seg, "continue") {
		t.Errorf("并行影子分支里不能有 continue —— 那会跳过实盘下单")
	}
	if strings.Contains(seg, "outcome.") {
		t.Errorf("并行影子分支不能引用 outcome —— 它在实盘下单之后才有值(影子是独立账户, 用信号几何)")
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
