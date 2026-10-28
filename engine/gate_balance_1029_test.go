package engine

import (
	"testing"

	"quant-engine/trade"
)

// ============================================================================
// 2026-10-29 P0 回归: 观察模式的余额闸必须走影子权益
//
// 事故: 10-28 20:59 INIT 强平 → 真账户余额 $0.01 → engine_scan.go 两道闸
//   (L454 <$0.5 与 碎片化保护) 直接用 getPaperBal() → 直接 return,
//   下方 IsObserveOnly 的 OpenShadowPosition 分支永远走不到:
//   10-29 06:00~07:02 17 个「全闸通过」信号全部死在 [跳过开仓] 可用余额$0.01 < $0.5,
//   🟢🟢 0 条, 影子账本卡在 35 笔。
//
// 契约: 观察模式 → 影子权益; 实盘模式 → 真账户可用余额(逐位不变)。
// ============================================================================
func TestGateBalance_ObserveUsesShadowNotPaperBal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHADOW_STATE_DIR", dir) // 单测隔离: 不读仓库根目录的真实影子账本
	trade.SetShadowStartEquity(1000)
	defer trade.SetShadowStartEquity(100)
	defer trade.SetObserveOnly(false)

	ex := trade.NewExecutor(nil, 4, 0.0005, 1, 2, 120, 120, 0.5)
	e := &Engine{executor: ex, maxPos: 4}
	e.setPaperBal(0.01) // 10-28 强平后的真实余额
	e.setTotalEq(0.01)

	// ---- 1) 实盘模式: 三处必须是真账户口径(改动前语义, 逐位一致) ----
	trade.SetObserveOnly(false)
	if got := e.gateBalance(); got != 0.01 {
		t.Fatalf("实盘模式 gateBalance=%.4f, 期望真账户 paperBal=0.01（旧行为不许变）", got)
	}
	if got := e.getDynamicMaxPos(); got != 1 {
		t.Fatalf("实盘 getDynamicMaxPos=%d, 期望 1（$0.01 只够 1 床, 旧行为不许变）", got)
	}

	// 2) 观察模式: 必须是影子权益, 不能被真账户 $0.01 饿死
	trade.SetObserveOnly(true)
	got := e.gateBalance()
	if got < 0.5 {
		t.Fatalf("观察模式 gateBalance=%.4f < 0.5 —— 影子开仓会被余额闸饿死（本 bug 复现）", got)
	}
	if got < 999 || got > 1001 {
		t.Fatalf("观察模式 gateBalance=%.2f, 期望影子启动资金 1000", got)
	}
	// 床位同源: $0.01 真账户曾把影子床位夹到 1(应 4)
	if mp := e.getDynamicMaxPos(); mp != 4 {
		t.Fatalf("观察模式 getDynamicMaxPos=%d, 期望 4 床（影子 $1000 撑满 maxPos）", mp)
	}

	// 3) executor 缺失时必须回落 paperBal, 不制造新口子
	e2 := &Engine{maxPos: 4}
	e2.setPaperBal(0.01)
	e2.setTotalEq(0.01)
	if got := e2.gateBalance(); got != 0.01 {
		t.Fatalf("executor=nil 应回落 paperBal=0.01, got %.4f", got)
	}
	if mp := e2.getDynamicMaxPos(); mp != 1 {
		t.Fatalf("executor=nil 应回落 1 床, got %d", mp)
	}
}