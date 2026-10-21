package sim

// sim_gate_feed_test.go — [P2-③ 2026-10-21] 回测快照灌数验证:
// 旧 st 不灌 SymTopDist24h/DayPnl/HaltDay/ShortCount/RecentPnls → 贴顶禁空/日亏熔断/动态空闸
// 回测恒 fail-open(sim 与实盘闸行为分叉)。本文件用 on/off 对照钉住补齐后三闸在回测里真实生效。
// 复用 sim_gates_test.go 的 mkEngine/flatGrid 驱动真实 RunDual, 禁止复刻副本。

import (
	"testing"

	"quant-engine/internal/risk"
)

// TestSimTopProxGateWired 贴顶禁空(short_top_prox)读 SymTopDist24h:
//
//	dist=(high24-px)/px; dist < pct 禁空。高点数据来自 Grid 288 根滚动高点(topDist24h)。
func TestSimTopProxGateWired(t *testing.T) {
	run := func(topProxPct float64, spike bool) Report {
		g := flatGrid(40, 1, []string{"TPX-USDT-SWAP"})
		for i := 0; i < 40; i++ {
			g.LongPV[i][0] = 0.5  // 不发多
			g.ShortPV[i][0] = 0.1 // 每根发空
			g.GV[i][0] = 100
			g.GH[i][0] = 100.2 // dist = 0.2%
			g.GL[i][0] = 99.8
		}
		if spike {
			g.GH[0][0] = 200 // 24h 窗口含 bar0 → high24=200, dist=100% ≥ pct
		}
		e := mkEngine(risk.Config{ShortTopProxPct: topProxPct}, 3, 3, 0)
		return e.RunDual(g)
	}
	blocked := run(0.05, false) // dist 0.2% < 5% → 全拦
	allowed := run(0.05, true)  // dist 100% ≥ 5% → 放
	off := run(0, false)        // 闸关(0=off) → 放
	if blocked.Short.N != 0 {
		t.Fatalf("贴顶(dist=0.2%% < 5%%)应全拦空单, got %d 笔", blocked.Short.N)
	}
	if allowed.Short.N == 0 {
		t.Fatal("远离高点(dist=100%)应放行空单 —— 供数链路疑似断了")
	}
	if off.Short.N == 0 {
		t.Fatal("闸关时应照常开空(对照组)")
	}
}

// TestSimDailyLossHaltWired 日亏熔断(daily_loss_halt)读 DayPnl(CST 自然日累计):
//
//	当日已实现亏损 <= -pct%×权益 → 熔断开新仓。多单连环止损日亏累积应把后续开仓掐掉。
func TestSimDailyLossHaltWired(t *testing.T) {
	run := func(pct float64) Report {
		g := flatGrid(80, 2, []string{"D1-USDT-SWAP", "D2-USDT-SWAP"})
		for i := 0; i < 80; i++ {
			p := 100.0 - 0.5*float64(i) // 单边下跌 → 多单连环止损(亏损)
			for j := 0; j < 2; j++ {
				g.LongPV[i][j] = 0.9 // 每根发多
				g.ShortPV[i][j] = 0.5
				g.GV[i][j] = p
				g.GH[i][j] = p * 1.001
				g.GL[i][j] = p * 0.999
				g.GATR[i][j] = 0.5
			}
		}
		e := mkEngine(risk.Config{DailyLossHaltPct: pct}, 3, 3, 0)
		return e.RunDual(g)
	}
	halt := run(1.0) // 当日亏到权益 1% 即熔断
	free := run(0)   // 闸关对照
	if halt.Long.N == 0 {
		t.Fatal("熔断触发前应有成交(前置条件不成立)")
	}
	if free.Long.N-halt.Long.N < 3 {
		t.Fatalf("日亏熔断应砍掉后续开仓: halt=%d free=%d(差值<3)", halt.Long.N, free.Long.N)
	}
}

// TestSimShortDynCapWired 动态空闸(short_dyn_cap)读 ShortCount + RecentPnls:
//
//	滚动战绩收紧(最近 window 笔均值<0) → 空单并发收至 cap; 样本不足 fail-open(与闸逐位同判)。
//	列间 ATR 不同 → SL 触发时刻错开(±4/8/16 根), 避免全列同根齐平仓造成的"评估瞬间在仓=0"批次效应。
func TestSimShortDynCapWired(t *testing.T) {
	run := func(on bool, window int) Report {
		g := flatGrid(120, 3, []string{"S1-USDT-SWAP", "S2-USDT-SWAP", "S3-USDT-SWAP"})
		atr := []float64{0.25, 0.5, 1.0} // SL距离 2/4/8 → 平仓时刻错开
		for i := 0; i < 120; i++ {
			p := 100.0 + 0.5*float64(i) // 单边上涨 → 空单连环止损(亏损)
			for j := 0; j < 3; j++ {
				g.ShortPV[i][j] = 0.1 // 每根发空
				g.LongPV[i][j] = 0.5
				g.GV[i][j] = p
				g.GH[i][j] = p * 1.001
				g.GL[i][j] = p * 0.999
				g.GATR[i][j] = atr[j]
			}
		}
		e := mkEngine(risk.Config{ShortDynOn: on, ShortDynCap: 1, ShortDynWindow: window}, 40, 40, 0)
		return e.RunDual(g)
	}
	capped := run(true, 3)   // 亏 3 笔后收紧 → 空单并发 1
	free := run(false, 3)    // 闸关对照
	sparse := run(true, 100) // window=100 永远攒不够样本 → fail-open, 应与闸关同行为
	if free.Short.N == 0 || capped.Short.N == 0 {
		t.Fatalf("对照组必须都有空单成交: capped=%d free=%d", capped.Short.N, free.Short.N)
	}
	if capped.Short.N >= free.Short.N {
		t.Fatalf("动态空闸收紧后空单应显著减少: capped=%d free=%d", capped.Short.N, free.Short.N)
	}
	if sparse.Short.N != free.Short.N {
		t.Fatalf("样本不足必须 fail-open(与闸关同行为): sparse=%d free=%d", sparse.Short.N, free.Short.N)
	}
}
