package trade

import (
	"math"
	"os"
	"testing"
	"time"
)

// ============================================================================
// [2026-11-28 P1] SaveHighestPnl 节流基准
//
// 事故: ROBO 2026-11-28 重启后监控行「最高」从 8.67% 掉到 8.29%(磁盘 highest_pnl=8.2908),
//   丢 0.38pp。根因是节流基准写错 —— engine_monitor 用 `highNew - pos.HighestPnl >= 0.1`,
//   而 pos 是 GetPositions() 的深拷贝(engine_price.go「pos已经是深拷贝」), 比的是
//   【本 tick 增量】而不是【距上次落盘值】。峰值以 <0.1pp 小步爬升时永远不触发落盘。
//
// 修法: 节流下沉进 SaveHighestPnl —— 它是唯一持有"上次落盘值"的位置, 基准不可能再错。
//   单调 + 只增的语义不变。
// ============================================================================

// TestHighestPnl_小步爬升必须落盘 [P1 回归] 0.05pp 一格往上爬, 累计够 0.1pp 就必须写。
//   旧实现下这一串永远不落盘(每格增量都 <0.1)。
func TestHighestPnl_小步爬升必须落盘(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })
	now := time.Now()
	sym := "ROBO-USDT-SWAP"
	e.SavePosStops(sym, 1.12, 0.48) // 无基础记录时 SaveHighestPnl 不建(防复活幽灵记录)

	// 复刻事故: 8.29 落盘后, 峰值以 0.05pp 一格爬到 8.67
	creep := []float64{8.29, 8.34, 8.39, 8.44, 8.49, 8.54, 8.59, 8.64, 8.67}
	for _, v := range creep {
		e.SaveHighestPnl(sym, v)
	}
	got, ok := e.LoadHighestPnl(sym, now)
	if !ok {
		t.Fatal("读不回 highest_pnl")
	}
	// 断言契约而不是精确值: 「小步爬升必须被捕捉」。旧实现在这里恒为 8.29(丢 0.38pp)。
	//   新实现下落盘值 = 8.64(8.29→8.39→8.54→8.64 三次落盘, 中间 0.05 的格子被节流),
	//   具体停在哪一格取决于浮点步进, 所以只要求「爬升被捕捉到」+ 不许停在起点。
	if got < 8.6 {
		t.Fatalf("小步爬升没被捕捉: 落盘=%v, 期望 >=8.6 (旧实现在这里恒为 8.29 = 丢 0.38pp)", got)
	}
	if math.Abs(got-8.29) < 1e-9 {
		t.Fatal("落盘值卡在首次写入值 = 节流基准仍是错的")
	}
}

// TestHighestPnl_单调不回退 [契约] 低于已落盘值一律不写。
func TestHighestPnl_单调不回退(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })
	now := time.Now()
	sym := "AAA-USDT-SWAP"
	e.SavePosStops(sym, 1.12, 0.48)
	e.SaveHighestPnl(sym, 5.0)
	e.SaveHighestPnl(sym, 1.0)  // 大幅回退
	e.SaveHighestPnl(sym, 5.05) // 只高出 0.05 < 0.1: 不写
	got, _ := e.LoadHighestPnl(sym, now)
	if math.Abs(got-5.0) > 1e-9 {
		t.Fatalf("单调被破坏: 落盘=%v, want 5.0", got)
	}
	e.SaveHighestPnl(sym, 5.2) // 距上次落盘 0.2: 写
	got, _ = e.LoadHighestPnl(sym, now)
	if math.Abs(got-5.2) > 1e-9 {
		t.Fatalf("创新高未落盘: 落盘=%v, want 5.2", got)
	}
}

// TestHighestPnl_无基础记录不复活 [契约] 与 SaveTrailState 同一条防线:
// ClearPosStops 之后的残留不允许被单字段写入复活成一条假记录。
func TestHighestPnl_无基础记录不复活(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })
	e.SaveHighestPnl("GHOST-USDT-SWAP", 3.0)
	if _, ok := e.LoadHighestPnl("GHOST-USDT-SWAP", time.Now()); ok {
		t.Fatal("无 SL/TP 基础记录时不应新建 highest_pnl 记录")
	}
}
