package engine

import (
	"math"
	"os"
	"strings"
	"testing"
)

// ===== [2026-11-28] 动态盈利回撤 + TRAIL 档位迁移 测试 =====
//
// 三件事必须钉死:
//  1. 动态回撤公式 rel = clamp(0.40 − 0.03×峰值, 0.10, 0.70) —— 含地板/天花板
//  2. 四键未配置时 **逐位等于旧行为**(固定 relGap), 不许有任何漂移
//  3. 档位取值改为「本仓档 vs 全局档取较大者」—— 旧配置下逐位不变, 全局档上调后旧仓跟上

// setRelDyn 注入动态四键, 返回还原函数。
// 先消费 sync.Once(空实现)阻止后续惰性 init 覆盖测试值 —— 否则第一次调用会把 env 的空值写回。
func setRelDyn(r0, k, lo, hi float64) func() {
	trailRelDynOnce.Do(func() {})
	oldR0, oldK, oldLo, oldHi := relDynR0, relDynK, relDynLo, relDynHi
	relDynR0, relDynK, relDynLo, relDynHi = r0, k, lo, hi
	return func() { relDynR0, relDynK, relDynLo, relDynHi = oldR0, oldK, oldLo, oldHi }
}

func almost(t *testing.T, got, want float64, msg string) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s: got %v want %v", msg, got, want)
	}
}

// TestRelDynPeakWith_未配置退回fallback 四键任一缺失/非法 → 整体退回固定 rel, 旧行为不变。
func TestRelDynPeakWith_未配置退回fallback(t *testing.T) {
	cases := []struct {
		name           string
		r0, k, lo, hi  float64
	}{
		{"四键全 0(未配置)", 0, 0, 0, 0},
		{"r0=0", 0, 0.03, 0.10, 0.70},
		{"k=0", 0.40, 0, 0.10, 0.70},
		{"lo=0", 0.40, 0.03, 0, 0.70},
		{"hi<=lo", 0.40, 0.03, 0.70, 0.70},
		{"hi<lo", 0.40, 0.03, 0.70, 0.10},
	}
	for _, c := range cases {
		got := relDynPeakWith(7.0, 0.30, c.r0, c.k, c.lo, c.hi)
		almost(t, got, 0.30, c.name)
	}
}

// TestRelDynPeakWith_峰值非正退回fallback peak<=0 不动态化(交给"峰值不足不动作"保护)。
func TestRelDynPeakWith_峰值非正退回fallback(t *testing.T) {
	almost(t, relDynPeakWith(0, 0.30, 0.40, 0.03, 0.10, 0.70), 0.30, "peak=0")
	almost(t, relDynPeakWith(-3, 0.30, 0.40, 0.03, 0.10, 0.70), 0.30, "peak<0")
}

// TestRelDynPeakWith_公式与钳制 核心口径: rel = clamp(0.40 − 0.03×峰值, 0.10, 0.70)。
func TestRelDynPeakWith_公式与钳制(t *testing.T) {
	const r0, k, lo, hi = 0.40, 0.03, 0.10, 0.70
	cases := []struct {
		peak, want float64
	}{
		{0.01, 0.40 - 0.03*0.01}, // 0.3997
		{1.0, 0.37},
		{7.0, 0.19},  // 峰值 7%  → 回撤 19%  → 回吐 1.33%
		{8.0, 0.16},  // 峰值 8%  → 回撤 16%
		{10.0, 0.10}, // 0.40−0.30=0.10 恰好在地板上
		{12.0, 0.10}, // 撞地板
		{20.0, 0.10}, // 撞地板(防"峰值大 → rel 0 → 到峰值即平")
		{100.0, 0.10},
	}
	for _, c := range cases {
		got := relDynPeakWith(c.peak, 0.30, r0, k, lo, hi)
		if math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("peak=%v: got %v want %v", c.peak, got, c.want)
		}
	}
	// 天花板: r0 本身大于 hi 时必须被压到 hi
	almost(t, relDynPeakWith(1.0, 0.30, 0.95, 0.03, 0.10, 0.70), 0.70, "r0 超天花板")
	// lo>hi 的组合已在上一个测试里退回 fallback
}

// TestTrailDecideRel_动态回撤 端到端: 峰值 7% → 保留 5.67% → 平仓线 94.33(空单)。
func TestTrailDecideRel_动态回撤(t *testing.T) {
	defer setRelDyn(0.40, 0.03, 0.10, 0.70)()
	const entry, best = 100.0, 93.0 // 峰值 7%
	lvl, hit := trailDecideRel("sell", entry, best, true, 94.30, 7.0, 0.30)
	almost(t, lvl, 94.33, "平仓线")
	if hit {
		t.Fatalf("价格 94.30 低于平仓线 94.33, 不该触发")
	}
	lvl2, hit2 := trailDecideRel("sell", entry, best, true, 94.33, 7.0, 0.30)
	almost(t, lvl2, 94.33, "平仓线(触价)")
	if !hit2 {
		t.Fatalf("价格已到平仓线 94.33, 应当触发")
	}
}

// TestTrailDecideRel_动态未配置等同固定30 【回归】未配置动态时与旧行为逐位一致。
func TestTrailDecideRel_动态未配置等同固定30(t *testing.T) {
	defer setRelDyn(0, 0, 0, 0)()
	// 旧口径: 峰值 7%、rel 0.30 → 保留 4.9% → 平仓线 95.10
	lvl, hit := trailDecideRel("sell", 100.0, 93.0, true, 95.20, 7.0, 0.30)
	almost(t, lvl, 95.10, "平仓线(旧口径)")
	if !hit {
		t.Fatalf("价格 95.20 已过 95.10, 应当触发")
	}
	// 多单对称
	lvlB, _ := trailDecideRel("buy", 100.0, 107.0, true, 102.0, 7.0, 0.30)
	almost(t, lvlB, 104.90, "多单平仓线(旧口径)")
}

// TestTrailDecideRel_动态地板保护 峰值极大时 rel 被压到地板, 保留 90% 峰值(不能变成保本秒平)。
func TestTrailDecideRel_动态地板保护(t *testing.T) {
	defer setRelDyn(0.40, 0.03, 0.10, 0.70)()
	const entry, best = 100.0, 80.0 // 峰值 20%
	// rel = clamp(0.40−0.60, 0.10, 0.70) = 0.10 → 保留 18% → 平仓线 82.00
	lvl, _ := trailDecideRel("sell", entry, best, true, 83.0, 7.0, 0.30)
	almost(t, lvl, 82.0, "峰值20% 的平仓线")
}

// TestTrailArmOf_档位迁移取较大者 旧配置逐位不变; 全局档上调后旧仓跟上(迁移要求)。
func TestTrailArmOf_档位迁移取较大者(t *testing.T) {
	cases := []struct {
		pos, global, want float64
		name              string
	}{
		// 旧配置: 结果必须与"无条件覆盖"完全一致
		{1.25, 1.25, 1.25, "旧配置 弱单档=全局"},
		{2.5, 1.25, 2.5, "旧配置 强单档>全局"},
		{0, 1.25, 1.25, "旧配置 无档位走全局"},
		// 新配置: 全局档上调到 7, 旧仓记录 1.25/2.5 必须跟到 7(迁移要求)
		{1.25, 7, 7, "迁移 弱单档 1.25→7"},
		{2.5, 7, 7, "迁移 强单档 2.5→7"},
		// 全局档未覆盖的边界
		{10, 7, 10, "档位更高时保留档位"},
		{0, 7, 7, "无档位走全局 7"},
	}
	for _, c := range cases {
		got := trailArmOf(c.pos, c.global)
		almost(t, got, c.want, c.name)
	}
}

// TestTrailArmPctOf_与trailStep同源 契约: 两处取值必须都走 trailArmOf(否则面板显示与实盘判断漂移)。
func TestTrailArmPctOf_与trailStep同源(t *testing.T) {
	src, err := os.ReadFile("trail.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if strings.Count(s, "trailArmOf(") < 3 {
		t.Fatalf("trailArmOf 调用点不足 3 处(定义+trailStep+trailArmPctOf), 现有 %d 处", strings.Count(s, "trailArmOf("))
	}
	// 禁止出现"无条件覆盖"的旧写法(会绕过迁移)
	if strings.Contains(s, "tArm = pos.TrailArmPct\n") {
		t.Fatal("发现旧写法 tArm = pos.TrailArmPct(无条件覆盖), 会绕过档位迁移")
	}
}

// TestRelDynPeak_未配置时原样返回 生产入口 relDynPeak 在 env 未配置时必须原样返回 fallback。
func TestRelDynPeak_未配置时原样返回(t *testing.T) {
	defer setRelDyn(0, 0, 0, 0)()
	almost(t, relDynPeak(7.0, 0.30), 0.30, "未配置")
	// 配置后走动态公式
	defer setRelDyn(0.40, 0.03, 0.10, 0.70)()
	almost(t, relDynPeak(7.0, 0.30), 0.19, "已配置")
}

// setRelMode 注入 rel 模式开关(TRAIL_GAP_MODE/TRAIL_REL_GAP), 返回还原函数。理由同 setRelDyn。
func setRelMode(on bool, gap float64) func() {
	trailModeOnce.Do(func() {})
	oldOn, oldGap := trailRelMode, trailRelGap
	trailRelMode, trailRelGap = on, gap
	return func() { trailRelMode, trailRelGap = oldOn, oldGap }
}

// TestTrailModeTag_动态启用显示动态形态 面板/日志标签必须反映真实公式。
// [2026-11-28] 动态启用后标签仍写 rel30 = 显示与实盘漂移(本仓库踩过的同类坑), 必须钉死。
func TestTrailModeTag_动态启用显示动态形态(t *testing.T) {
	defer setRelMode(true, 0.30)()
	// 动态启用 -> relDyn 前缀
	defer setRelDyn(0.40, 0.03, 0.10, 0.70)()
	if tag := trailModeTag(); !strings.HasPrefix(tag, "relDyn") {
		t.Fatalf("动态启用时标签应以 relDyn 开头, 现为 %q", tag)
	}
	// 动态未启用 -> 必须回落到 rel30, 不许残留 relDyn
	defer setRelDyn(0, 0, 0, 0)()
	if tag := trailModeTag(); tag != "rel30" {
		t.Fatalf("动态未启用时标签应为 rel30, 现为 %q", tag)
	}
}
