package engine

import (
	"math"
	"sync/atomic"
	"testing"
)

// [2026-11-25] 峰值连续衰减 —— 取代「每 7 天硬清空」。
// 这些用例钉死三件事:
//  1. 衰减公式正确(指数衰减, 跨天可累加, 跨重启等价)
//  2. 旧行为(7 天硬清空)确实不存在了 —— 慢跌不再被遗忘
//  3. 创新高时峰值必须抬上去(衰减不能吃掉新高)

func almostEq(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol*math.Max(math.Abs(b), 1.0)
}

func TestDecayPeakBasic(t *testing.T) {
	peak := 500.0
	// 关衰减 = 原样返回(即「永不重置」口径)
	if got := decayPeak(peak, 86400*365, 0); got != peak {
		t.Fatalf("rate=0 应原样返回, got %.4f", got)
	}
	// 1 天 2% → ×0.98
	if got := decayPeak(peak, 86400, 0.02); !almostEq(got, 490, 1e-9) {
		t.Fatalf("1 天 2%% 应为 490, got %.6f", got)
	}
	// 30 天 2% → ×0.98^30
	want := peak * math.Pow(0.98, 30)
	if got := decayPeak(peak, 86400*30, 0.02); !almostEq(got, want, 1e-9) {
		t.Fatalf("30 天 2%% 应为 %.4f, got %.4f", want, got)
	}
	// 半天 = 0.5 天
	want = peak * math.Pow(0.98, 0.5)
	if got := decayPeak(peak, 43200, 0.02); !almostEq(got, want, 1e-9) {
		t.Fatalf("半天 2%% 应为 %.4f, got %.4f", want, got)
	}
}

func TestDecayPeakGuards(t *testing.T) {
	if got := decayPeak(0, 86400, 0.02); got != 0 {
		t.Fatalf("峰值<=0 应返回 0, got %v", got)
	}
	if got := decayPeak(-5, 86400, 0.02); got != 0 {
		t.Fatalf("负峰值应返回 0, got %v", got)
	}
	if got := decayPeak(500, 0, 0.02); got != 500 {
		t.Fatalf("elapsed=0 应原样返回, got %v", got)
	}
	if got := decayPeak(500, -100, 0.02); got != 500 {
		t.Fatalf("elapsed<0 应原样返回, got %v", got)
	}
	if got := decayPeak(500, 86400, 1.0); got != 0 {
		t.Fatalf("rate=1 应归零, got %v", got)
	}
	if got := decayPeak(500, 86400, 2.0); got != 0 {
		t.Fatalf("rate>1 应归零, got %v", got)
	}
}

func TestDecayAccumulatesAcrossCalls(t *testing.T) {
	// 逐日衰减 10 次 == 一次衰减 10 天(跨重启补算的等价性)
	peak := 1000.0
	p := peak
	for i := 0; i < 10; i++ {
		p = decayPeak(p, 86400, 0.02)
	}
	one := decayPeak(peak, 86400*10, 0.02)
	if !almostEq(p, one, 1e-9) {
		t.Fatalf("逐日衰减 %.6f != 一次 10 天 %.6f", p, one)
	}
}

func TestUpdatePeakDecayWindow(t *testing.T) {
	const now = int64(1_700_000_000)
	// 10 天 2%: 峰值 500 → 408.5, 仍高于权益 400 → 用衰减后的峰值(刹车门槛还压着)
	got := updatePeak(500, now-10*86400, 400, now, 0.02)
	if !almostEq(got, decayPeak(500, 10*86400, 0.02), 1e-9) {
		t.Fatalf("10 天应返回衰减峰值 %.4f, got %.4f", decayPeak(500, 10*86400, 0.02), got)
	}
	// 20 天 2%: 峰值 500 → 333.7 < 权益 400 → 峰值被权益接管(回撤归零, 这是衰减的本意)
	got = updatePeak(500, now-20*86400, 400, now, 0.02)
	if got != 400 {
		t.Fatalf("衰减到权益之下后应取权益 400, got %.4f", got)
	}
}

func TestUpdatePeakRateZeroNeverForgets(t *testing.T) {
	const now = int64(1_700_000_000)
	// rate=0(永不重置口径): 无论过多久, 峰值都不许被清成当前权益。
	// 旧实现(7 天硬清空)在 100 天时会把 500 清成 400 —— 这里钉死它不会发生。
	if got := updatePeak(500, now-100*86400, 400, now, 0); got != 500 {
		t.Fatalf("rate=0 时 100 天后应仍为 500, got %.4f", got)
	}
	if got := updatePeak(500, now-365*86400, 400, now, 0); got != 500 {
		t.Fatalf("rate=0 时 365 天后应仍为 500, got %.4f", got)
	}
}

func TestUpdatePeakTracksNewHigh(t *testing.T) {
	const now = int64(1_700_000_000)
	// 权益创新高 → 峰值必须抬到权益(衰减不能吃掉新高)
	got := updatePeak(500, now-30*86400, 620, now, 0.02)
	if got != 620 {
		t.Fatalf("创新高应抬到 620, got %.4f", got)
	}
	// 首次运行(无历史档) → 直接取当前权益
	if got := updatePeak(0, 0, 403.29, now, 0.02); got != 403.29 {
		t.Fatalf("首次运行应取当前权益, got %.4f", got)
	}
}

// 复现用户实盘那一天的具体数字, 钉死「多久解除刹车」。
func TestUpdatePeakRealCase1125(t *testing.T) {
	const now = int64(1_795_600_000) // 2026-11-25 前后
	peak := 524.4548
	eq := 403.29
	// 部署当天: 恢复线 482.50 > 403.29 → 仍刹车
	got := updatePeak(peak, now, eq, now, 0.02)
	line := got * 0.92
	if line <= eq {
		t.Fatalf("部署当天应仍在刹车, 恢复线 %.2f <= 权益 %.2f", line, eq)
	}
	// 逐日推进, 记录首次满仓的天数
	p := peak
	releaseDay := -1
	for d := 0; d <= 30; d++ {
		if eq >= p*0.92 {
			releaseDay = d
			break
		}
		p = decayPeak(p, 86400, 0.02)
	}
	if releaseDay < 0 {
		t.Fatalf("30 天内未解除, 逻辑不符预期")
	}
	// 回测与手算都是第 9 天(约 12-04); 允许 ±1 天的容差
	if releaseDay < 8 || releaseDay > 10 {
		t.Fatalf("解除天数应在 9±1, got %d", releaseDay)
	}
	t.Logf("实盘案例: 第 %d 天解除(峰值 %.2f → 恢复线 %.2f)", releaseDay, p, p*0.92)
}
// [2026-11-25] 面板展示用: BrakeStatus 的 daysToRelease 必须与手算一致(实盘案例)。
func TestBrakeStatusRealCase(t *testing.T) {
	t.Setenv("DD_BRAKE_PCT", "8")
	t.Setenv("DD_BRAKE_DECAY_PER_DAY", "0.02")
	t.Setenv("DD_BRAKE_SCALE", "0.5")
	e := &Engine{}
	atomic.StoreUint64(&e.peakEquity, math.Float64bits(524.4548))
	st := e.BrakeStatus(403.29)
	if st["on"] != true {
		t.Fatalf("403.29 应处于刹车状态")
	}
	if line := st["recoveryLine"].(float64); math.Abs(line-482.50) > 0.01 {
		t.Fatalf("恢复线应为 482.50, got %.2f", line)
	}
	days := st["daysToRelease"].(float64)
	if days < 8.5 || days > 9.2 {
		t.Fatalf("解除天数应在 8.86 附近, got %.2f", days)
	}
	// 权益高于恢复线时不该刹车
	e2 := &Engine{}
	atomic.StoreUint64(&e2.peakEquity, math.Float64bits(500))
	st2 := e2.BrakeStatus(470)
	if st2["on"] != false {
		t.Fatalf("470 > 500*0.92=460 不应刹车")
	}
}
