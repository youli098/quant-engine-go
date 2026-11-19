package trade

import (
	"math"
	"testing"
)

// ============================================================================
// [2026-11-20] 开仓偏离闸基准价修复 (MAX_DEV_PCT 从"从未触发"变成真正生效)
//
// 事故: 旧实现拿 currentPrice(=信号那一刻的实时价) 当基准去比盘口, 两者几乎相等,
//   devPct≈0 → 这道闸自上线以来零拦截。
//   实盘证据 11-19 SHLD: 17:02:35 信号按已收盘 Close 59.02 算出 p=0.0947,
//   那一刻实时价已跌到 57.93、最终成交 57.86 —— 卖便宜了 1.97% 却被放行, 该笔 -2.31U。
// ============================================================================

func TestMaxDevRefPx_优先用已收盘Close(t *testing.T) {
	// 正常: 有 RefPx 就用它(哪怕实时价已经跑远)
	if got := maxDevRefPx(59.02, 57.93, ""); math.Abs(got-59.02) > 1e-9 {
		t.Fatalf("应优先用 RefPx, got=%v", got)
	}
	// 无 RefPx(旧路径/LGB/降级) → 回退实时价, 行为与改造前逐位一致
	if got := maxDevRefPx(0, 57.93, ""); math.Abs(got-57.93) > 1e-9 {
		t.Fatalf("RefPx=0 应回退 livePx, got=%v", got)
	}
	// 负值同样视为无效(防脏数据)
	if got := maxDevRefPx(-1, 57.93, ""); math.Abs(got-57.93) > 1e-9 {
		t.Fatalf("RefPx<0 应回退 livePx, got=%v", got)
	}
	// 回退开关: env MAX_DEV_REF=live → 恢复旧口径
	if got := maxDevRefPx(59.02, 57.93, "live"); math.Abs(got-57.93) > 1e-9 {
		t.Fatalf("mode=live 应回退 livePx, got=%v", got)
	}
}

func TestDevFromRefPx_方向与符号(t *testing.T) {
	const ref = 100.0

	// 做空: bid 低于基准 → 卖便宜了 → 正数(该拦)
	if got := devFromRefPx("sell", 98.0, 98.1, ref); math.Abs(got-2.0) > 1e-9 {
		t.Fatalf("做空卖便宜应得 +2%%, got=%v", got)
	}
	// 做空: bid 高于基准 → 卖贵了 → 负数(放行, 不许误伤好价)
	if got := devFromRefPx("sell", 100.5, 100.6, ref); got >= 0 {
		t.Fatalf("做空卖贵应为负数, got=%v", got)
	}
	// 做多: ask 高于基准 → 买贵了 → 正数(该拦)
	if got := devFromRefPx("buy", 101.9, 102.0, ref); math.Abs(got-2.0) > 1e-9 {
		t.Fatalf("做多买贵应得 +2%%, got=%v", got)
	}
	// 做多: ask 低于基准 → 买便宜了 → 负数(放行)
	if got := devFromRefPx("buy", 99.4, 99.5, ref); got >= 0 {
		t.Fatalf("做多买便宜应为负数, got=%v", got)
	}
	// 基准无效 → 0(不产生拒绝)
	if got := devFromRefPx("sell", 98, 98.1, 0); got != 0 {
		t.Fatalf("refPx=0 应返回 0, got=%v", got)
	}
}

// TestDevFromRefPx_实盘事故回放_SHLD —— 用 11-19 真实数字钉住: 这笔必须被拦。
func TestDevFromRefPx_实盘事故回放_SHLD(t *testing.T) {
	const (
		barClose = 59.02 // 16:55-17:00 这根已收盘 Close (信号就是按它算的)
		liveAt   = 57.93 // 17:02:35 信号生成那一刻的实时价
		bid      = 57.86 // 实际成交(挂对手价 bid)
		ask      = 58.06
		limitPct = 0.5 // MAX_DEV_PCT
	)
	if got := devFromRefPx("sell", bid, ask, barClose); math.Abs(got-1.966) > 0.01 {
		t.Fatalf("SHLD 偏离应约 1.97%%, got=%.3f%%", got)
	}
	if devFromRefPx("sell", bid, ask, barClose) <= limitPct {
		t.Fatal("SHLD 必须被 0.5% 闸拦下")
	}
	// 旧口径(拿实时价当基准)永远算不出偏离 —— 这就是闸失效的证明
	if got := devFromRefPx("sell", bid, ask, liveAt); got >= limitPct {
		t.Fatalf("旧口径(基准=实时价)偏差应远小于阈值, got=%.4f%%", got)
	}
}
