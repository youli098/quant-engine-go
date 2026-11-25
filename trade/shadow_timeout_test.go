package trade

import (
	"os"
	"strings"
	"testing"
	"time"
)

// [2026-11-25 修 bug] 影子超时的第二驱动点。
//
// 事故: 影子超时原来只在 CheckShadowPositions()（2s REST 轮询）里判, 而那个函数挂在
// CheckNakedPositions() 的 CAS 锁后面。锁一旦卡住 → 影子超时永不触发。实测 2026-11-25
// HYUNDAI 影子仓持有 778 分钟（HoldMaxMin=600）仍挂着, 当日 30 笔影子平仓全是 TRAIL、
// 超时 0 笔。修法: 在 engine_price.go 的 WS 循环里加本函数（与 SL/TP 同源）。
func TestShadowForceCloseTimeout(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)

	if err := e.OpenShadowPosition("A-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 60, false, 0); err != nil {
		t.Fatalf("开影子仓失败: %v", err)
	}
	p := e.shadowPos["A-USDT-SWAP"]
	if p == nil {
		t.Fatal("影子仓未落地到 shadowPos")
	}

	// ① 未到时限: 绝不平（否则会把正常持仓提前砍掉）
	p.FilledAt = time.Now()
	if e.ShadowForceCloseTimeout(p, 100) {
		t.Fatal("未到 HoldMaxMin 不该平仓")
	}
	if n := len(e.GetShadowPositions()); n != 1 {
		t.Fatalf("未超时仓不该消失, 实际 n=%d", n)
	}

	// ② 刚好差 1 分钟: 仍不平（边界必须是 >=, 不是 >）
	p.FilledAt = time.Now().Add(-59 * time.Minute)
	if e.ShadowForceCloseTimeout(p, 100) {
		t.Fatal("59/60 分钟不该平仓")
	}

	// ③ 已超时: 必须平, 且从 shadowPos 删除
	p.FilledAt = time.Now().Add(-61 * time.Minute)
	if !e.ShadowForceCloseTimeout(p, 99) {
		t.Fatal("超过 HoldMaxMin 必须平仓")
	}
	if n := len(e.GetShadowPositions()); n != 0 {
		t.Fatalf("平仓后影子仓必须从表里删除, 实际 n=%d", n)
	}
	// 不能误删实盘表
	if _, ok := e.positions["A-USDT-SWAP"]; ok {
		t.Fatal("shadowClose 绝不能碰 e.positions（分表铁律）")
	}
}

// 四个不触发条件: HoldMaxMin<=0 / FilledAt 零值 / 非影子仓 / 价格<=0。
// 任何一个判断错都会造成「莫名其妙被平」或「永久挂着」。
func TestShadowForceCloseTimeoutGuards(t *testing.T) {
	e := newShadowExec(4)
	defer SetObserveOnly(false)

	if err := e.OpenShadowPosition("B-USDT-SWAP", "sell", 10, 100, 12, 24, 10, 60, false, 0); err != nil {
		t.Fatalf("开影子仓失败: %v", err)
	}
	p := e.shadowPos["B-USDT-SWAP"]
	old := time.Now().Add(-999 * time.Minute)

	// HoldMaxMin=0 = 不限时（实盘手动仓/恢复仓的语义），不能当成已超时
	p.FilledAt = old
	p.HoldMaxMin = 0
	if e.ShadowForceCloseTimeout(p, 100) {
		t.Fatal("HoldMaxMin=0 表示不限时, 不该平仓")
	}

	// FilledAt 零值: 时间不明, fail-safe 不动（宁可挂着也不误平）
	p.HoldMaxMin = 60
	p.FilledAt = time.Time{}
	if e.ShadowForceCloseTimeout(p, 100) {
		t.Fatal("FilledAt 零值不该平仓")
	}

	// 价格无效: 不能按 0 价结算
	p.FilledAt = old
	if e.ShadowForceCloseTimeout(p, 0) {
		t.Fatal("price=0 不该平仓")
	}

	// 非影子仓: 绝不接管
	q := *p
	q.Shadow = false
	if e.ShadowForceCloseTimeout(&q, 100) {
		t.Fatal("非影子仓不该被影子路径平掉")
	}

	// nil 安全
	if e.ShadowForceCloseTimeout(nil, 100) {
		t.Fatal("nil 仓不该崩也不能返回 true")
	}
}

// 源码契约: engine_price.go 的 WS 循环必须调用它, 否则修完等于没修。
func TestEnginePriceDrivesShadowTimeout(t *testing.T) {
	src, err := os.ReadFile("../engine/engine_price.go")
	if err != nil {
		t.Fatalf("读 engine_price.go 失败: %v", err)
	}
	s := string(src)
	if !strings.Contains(s, "e.executor.ShadowForceCloseTimeout(&spCopy, smd.Price)") {
		t.Error("engine_price.go 的影子循环没有调用 ShadowForceCloseTimeout —— 超时又会退回只有 REST 路径")
	}
	// 顺序契约: 必须先走 checkPositionPriceEx（SL/TP 价格触发优先），再判超时
	iExit := strings.Index(s, "e.checkPositionPriceEx(&spCopy, smd.Price, strailPx, strailPx)")
	iTo := strings.Index(s, "e.executor.ShadowForceCloseTimeout(&spCopy, smd.Price)")
	if iExit < 0 || iTo < 0 || iTo < iExit {
		t.Error("调用顺序错了: 必须 checkPositionPriceEx 在前(SL/TP 优先), 超时兜底在后")
	}
}