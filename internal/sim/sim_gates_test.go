package sim

// sim_gates_test.go — [2026-10-10 防线F3/F4] 回测闸真实生效验证
//   旧实现四闸在回测里恒死: heldMap/cdMap 恒空(loss_cooldown) / barsOf 仅末60根<chase需73
//   (chase_short 恒 fail-open) / Symbol="c%d" 假名(夜里拉盘闸与美股币闸查不到表) /
//   barsOf 取全序列末60根 = 含未来函数(F4)。
//   本文件用 on/off 对照或精确笔数钉住修复后闸确实改变了回测行为。

import (
	"testing"

	"quant-engine/internal/contract"
	"quant-engine/internal/portfolio"
	"quant-engine/internal/risk"
)

func mkEngine(cfg risk.Config, barsL, barsS, gap int) *Engine {
	// PerPosFloor 0.4: equity=1 时 dyn=int(1*0.95/0.4)=2 个并发床位
	// (Default 的 1.5 → dyn=1, 同币对照场景会被单槽饿死)。
	port := portfolio.Config{MaxPos: 5, MinMargin: 0.1, MinNotional: 5.0, MaxDynDiv: 1.5, PerPosFloor: 0.4}
	return &Engine{
		Pipe:    risk.NewPipeline(cfg),
		PortCfg: port,
		Fill:    Fill{CostPct: 0.2132, Lev: 10, Stake: 0.1},
		DayCap:  1000, GapBars: gap,
		LossN: 0, LossBars: 288, // LossN=0: 关掉引擎自带连亏延长冷却, 隔离被测闸
		ThrL: 0.74, ThrS: 0.30,
		BarsL: barsL, BarsS: barsS,
		SLL: 8, SLS: 8, TPL: 24, TPS: 24,
	}
}

func flatGrid(nT, nC int, symbols []string) Grid {
	g := Grid{
		TL: make([]int64, nT), LongPV: make([][]float64, nT), ShortPV: make([][]float64, nT),
		GV: make([][]float64, nT), GH: make([][]float64, nT), GL: make([][]float64, nT),
		GATR: make([][]float64, nT), Live: make([][]bool, nT), Bad: make([][]bool, nT),
		BtcCI: -1, Symbols: symbols,
	}
	for i := 0; i < nT; i++ {
		g.TL[i] = int64(i) * 300000
		g.LongPV[i] = make([]float64, nC)
		g.ShortPV[i] = make([]float64, nC)
		g.GV[i] = make([]float64, nC)
		g.GH[i] = make([]float64, nC)
		g.GL[i] = make([]float64, nC)
		g.GATR[i] = make([]float64, nC)
		g.Live[i] = make([]bool, nC)
		g.Bad[i] = make([]bool, nC)
		for j := 0; j < nC; j++ {
			g.LongPV[i][j] = 0.5  // 默认无信号 (>=0.74 才发多)
			g.ShortPV[i][j] = 0.5 // 默认无信号 (<=0.30 才发空; 0.0 会被当信号!)
			p := 100.0
			g.GV[i][j] = p
			g.GH[i][j] = p * 1.001
			g.GL[i][j] = p * 0.999
			g.GATR[i][j] = 0.5
			g.Live[i][j] = true
		}
	}
	return g
}

// ==================== F4: barsOf 因果化 ====================

func TestBarsOfCausalNoFutureData(t *testing.T) {
	g := flatGrid(300, 2, nil)
	for i := 0; i < 300; i++ {
		for j := 0; j < 2; j++ {
			g.GV[i][j] = float64(i + 1)
			g.GH[i][j] = float64(i + 1)
			g.GL[i][j] = float64(i + 1)
		}
	}
	b := barsOf(g, 0, 150)
	if len(b) != 151 {
		t.Fatalf("ti=150 应给 151 根(0..150), got %d", len(b))
	}
	if b[len(b)-1].Ts != g.TL[150] || b[0].Ts != g.TL[0] {
		t.Fatal("窗口必须截至 ti(含)")
	}
	for _, o := range b {
		if o.Ts > g.TL[150] {
			t.Fatalf("未来函数: 出现 ti 之后的 bar ts=%d", o.Ts)
		}
	}
	// 未来数据探针: ti 之后的价格改动不得影响 barsOf(g, ci, ti)
	g.GV[151][0] = 999999
	g.GH[200][0] = 888888
	g.TL[250] = g.TL[250] + 7
	b2 := barsOf(g, 0, 150)
	for k := range b {
		if b[k] != b2[k] {
			t.Fatalf("barsOf 含未来函数: 第%d根 %v != %v", k, b[k], b2[k])
		}
	}
	// lookback=200 截断: ti=250 → 200 根(51..250)
	b3 := barsOf(g, 0, 250)
	if len(b3) != 200 || b3[0].Ts != g.TL[51] {
		t.Fatalf("深历史应截 200 根且起于 ti-199, got len=%d first=%d", len(b3), b3[0].Ts)
	}
	// chase6h 需 73 根: ti=72 起必须够 (旧实现 60 根恒不够)
	if n := len(barsOf(g, 0, 72)); n != 73 {
		t.Fatalf("ti=72 应给 73 根(chase6h 需要), got %d", n)
	}
}

// ==================== F3: loss_cooldown 闸 (heldMap/cdMap) 真实生效 ====================

// 两列同币名(DUPE): 闸按币名查 Held/CdUntil —— 币名接线 + map 接线同时验证。
// col0 开仓并长持, col1 只在 bar1 发一次信号:
//
//	闸关: col1 在 bar1 跟着开(引擎列级簿记看不见同币持仓) → 总笔数多 1
//	闸开: col1 被 "already held"(bar1-50) 与 "in cooldown"(bar51) 连续拦死 → 不成交
func TestSimLossCooldownGateWired(t *testing.T) {
	run := func(lossOn bool) Report {
		g := flatGrid(60, 2, []string{"DUPE-USDT-SWAP", "DUPE-USDT-SWAP"})
		for i := 0; i < 60; i++ {
			g.LongPV[i][0] = 0.9 // col0 每根都发多信号
		}
		g.LongPV[1][1] = 0.9 // col1 只在 bar1 发一次
		cfg := risk.Default()
		cfg.LossCooldown = lossOn
		e := mkEngine(cfg, 50, 3, 1) // col0 持 50 根
		return e.RunDual(g)
	}
	on := run(true)
	off := run(false)
	if off.Long.N <= on.Long.N {
		t.Fatalf("loss_cooldown 闸未生效: 开闸笔数 %d 不小于关闸 %d (heldMap/cdMap 仍恒空?)", on.Long.N, off.Long.N)
	}
	if on.Long.N != 1 {
		t.Fatalf("开闸应只有 col0 bar0 一笔(col1 被同币 held/cd 拦死), got %d", on.Long.N)
	}
	if off.Long.N != 2 {
		t.Fatalf("关闸应 col0+col1 各一笔, got %d", off.Long.N)
	}
}

// ==================== F3: chase_short 闸 (barsOf 补足因果 73 根) 真实生效 ====================

// 价格 2%/bar 拉升: 任何 ti≥72 的 6h 动量远超 20% → 空单必须全拦(旧 barsOf 仅60根→恒 fail-open)。
func TestSimChaseShortGateWired(t *testing.T) {
	run := func(chaseOn bool) Report {
		g := flatGrid(90, 1, nil)
		for i := 0; i < 90; i++ {
			p := 100.0
			for k := 0; k < i; k++ {
				p *= 1.02
			}
			g.GV[i][0] = p
			g.GH[i][0] = p * 1.001
			g.GL[i][0] = p * 0.999
			if i >= 72 {
				g.ShortPV[i][0] = 0.1 // ti≥72 才有空信号(此前无 73 根历史)
			}
		}
		cfg := risk.Default()
		cfg.ChaseShort = chaseOn
		cfg.LossCooldown = false
		e := mkEngine(cfg, 3, 2, 1)
		return e.RunDual(g)
	}
	on := run(true)
	off := run(false)
	if on.Short.N != 0 {
		t.Fatalf("chase6h>20%% 必须全拦空单, got %d 笔(闸未生效?)", on.Short.N)
	}
	if off.Short.N == 0 {
		t.Fatal("对照组(闸关)应有空单成交 —— 测试场景本身失效")
	}
}

// ==================== F3: us_open_stock_block 闸 (Symbol 接线) 真实生效 ====================

// Symbol 必须是真币名(如 SPCX-USDT-SWAP), "c%d" 假名查不到美股币清单=闸恒死。
func TestSimStockTokenGateWired(t *testing.T) {
	run := func(blockOn bool) Report {
		g := flatGrid(30, 1, []string{"SPCX-USDT-SWAP"})
		for i := 0; i < 30; i++ {
			g.LongPV[i][0] = 0.9
		}
		cfg := risk.Default()
		cfg.LossCooldown = false
		cfg.ChaseShort = false
		cfg.LongStockBlock = false // 本测只管us_open_stock_block; Default的多单禁美股会把SPCX多单全拦致对照组失效
		if blockOn {
			cfg.UsOpenStockBlock = "00:00-24:00"
		}
		e := mkEngine(cfg, 2, 2, 1)
		return e.RunDual(g)
	}
	on := run(true)
	off := run(false)
	if on.Long.N+on.Short.N != 0 {
		t.Fatalf("SPCX 全天禁开必须零成交, got %d 笔(Symbol 假名导致闸死?)", on.Long.N+on.Short.N)
	}
	if off.Long.N == 0 {
		t.Fatal("对照组(闸关)应有成交 —— 测试场景本身失效")
	}
}

// ==================== F3: night_mom24 闸 (Symbol + SymChg24h 接线) 真实生效 ====================

// TL 起点=北京 23:00(夜窗内), 价格缓涨 → ti≥288 后 24h 涨幅 ≈ +5.9% > 3%,
// 夜窗内(ti mod 288 ∈ [0,84), 且有 24h 数据)的空单必须被拦。
func TestSimNightMom24GateWired(t *testing.T) {
	run := func(nightOn bool) Report {
		g := flatGrid(400, 1, []string{"MAGIC-USDT-SWAP"})
		g.TL[0] = 1760108400000 // 2026-10-10 23:00 北京(周六)
		for i := 0; i < 400; i++ {
			g.TL[i] = g.TL[0] + int64(i)*300000
			p := 100.0
			for k := 0; k < i; k++ {
				p *= 1.0002
			}
			g.GV[i][0] = p
			g.GH[i][0] = p * 1.001
			g.GL[i][0] = p * 0.999
			g.ShortPV[i][0] = 0.1
		}
		cfg := risk.Default()
		cfg.LossCooldown = false
		cfg.ChaseShort = false
		if nightOn {
			cfg.NightMom24Hours = "23:00-06:00"
			cfg.NightMom24Pct = 3.0
		}
		e := mkEngine(cfg, 3, 2, 1)
		return e.RunDual(g)
	}
	on := run(true)
	off := run(false)
	if on.Short.N >= off.Short.N {
		t.Fatalf("night_mom24 闸未生效: 开闸 %d 笔不小于关闸 %d 笔(SymChg24h/Symbol 未接线?)", on.Short.N, off.Short.N)
	}
	if off.Short.N == 0 {
		t.Fatal("对照组(闸关)应有空单成交 —— 测试场景本身失效")
	}
	if on.Short.N == 0 {
		t.Fatal("开闸不应全拦(仅夜窗+24h涨>3%拦截), 场景需修正")
	}
}

// 确认回测 ctx 带 Backtest 标记(时间窗闸按 NowMs 判窗, 不串墙钟)。
func TestSimCtxBacktestFlag(t *testing.T) {
	// 通过一个记录型 gate 不可行(Pipeline 门固定), 改为行为验证: 窗口闸在回测按 TL 时刻判窗。
	g := flatGrid(20, 1, []string{"SPCX-USDT-SWAP"})
	base := int64(1760108400000) // 2026-10-10 23:00 北京 — 夜窗内
	for i := 0; i < 20; i++ {
		g.TL[i] = base + int64(i)*300000
		g.LongPV[i][0] = 0.9
	}
	cfg := risk.Default()
	cfg.LossCooldown = false
	cfg.ChaseShort = false
	cfg.LongStockBlock = false // 本测只管时间窗; Default的多单禁美股会把SPCX多单全拦致"窗外放行"对照失效
	cfg.UsOpenStockBlock = "23:00-06:00" // 夜窗禁 → 按 TL 判应全拦
	e := mkEngine(cfg, 2, 2, 1)
	rep := e.RunDual(g)
	if rep.Long.N+rep.Short.N != 0 {
		t.Fatalf("回测时间窗必须按 TL(NowMs) 判: 夜窗内应零成交, got %d", rep.Long.N+rep.Short.N)
	}
	// 窗外(白天)应放行 —— 证明不是"恒拦", 而是真按时钟判
	g2 := flatGrid(20, 1, []string{"SPCX-USDT-SWAP"})
	base2 := int64(1760148000000) // 2026-10-11 10:00 北京 — 窗外
	for i := 0; i < 20; i++ {
		g2.TL[i] = base2 + int64(i)*300000
		g2.LongPV[i][0] = 0.9
	}
	rep2 := e.RunDual(g2)
	if rep2.Long.N+rep2.Short.N == 0 {
		t.Fatal("白天(窗外)应放行成交 —— 时间窗判反或恒拦")
	}
}

var _ = contract.SideBuy // 保持 import 语义稳定
