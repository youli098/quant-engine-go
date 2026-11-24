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

// TestShadowParallelCallSite 契约测试: 并行影子分支必须
//
//  1. 位于 [下单成功] 之后(outcome 才有效, 复制的是"实际生效"张数/杠杆/止损, 不是意图值)
//  2. 参数取自 outcome.Size / outcome.SLPct / outcome.Leverage(两边几何必须一致)
//  3. 用 c.price 而不是 c.sig.Price(与观察模式的影子口径保持同一真源)
//
// 这三点任何一条被改掉, 实盘与影子的对照就失去意义, 而症状是静默的(照常记账)。
func TestShadowParallelCallSite(t *testing.T) {
	b, err := os.ReadFile("engine_scan.go")
	if err != nil {
		t.Fatalf("读 engine_scan.go: %v", err)
	}
	src := string(b)

	iLog := strings.Index(src, "[下单成功]")
	iPar := strings.Index(src, "if shadowParallel() {")
	if iLog < 0 || iPar < 0 {
		t.Fatalf("找不到锚点: 下单成功=%d 并行影子=%d", iLog, iPar)
	}
	if iPar < iLog {
		t.Fatalf("并行影子分支出现在 [下单成功] 之前 —— outcome 此时还未赋值")
	}
	seg := src[iPar:]
	end := strings.Index(seg, "openedThisCycle++")
	if end < 0 {
		t.Fatalf("并行影子分支后找不到 openedThisCycle++")
	}
	seg = seg[:end]

	for _, must := range []string{
		"OpenShadowPosition(",
		"outcome.Size",
		"outcome.SLPct",
		"outcome.Leverage",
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
}
