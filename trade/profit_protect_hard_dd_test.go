package trade

import (
	"testing"
	"time"
)

// TestCheckProfitProtection_硬回撤评分器路径触发
// 复现 2026-08-15 RECALL 实盘案例: 做多 峰值1.25% 当前0.62% (回撤50.4%),
// 评分器 ddTerm 仅14.6分(软约束不够gate65), 但新增硬回撤应在评分器路径触发平仓。
// 注意: 必须构造 RealtimeUpdated 新鲜(<10s)以走评分器路径(而非降级legacy),
// 证明硬回撤不再依赖管线新鲜度。
func TestCheckProfitProtection_硬回撤评分器路径触发(t *testing.T) {
	e := &Executor{
		positions: make(map[string]*Position),
	}
	// 模拟 X_LIQ_GATE 默认65(评分器启用)
	t.Setenv("X_LIQ_GATE", "65")

	sym := "RECALL-USDT-SWAP"
	pos := &Position{
		Symbol:         sym,
		Side:           "buy",
		EntryPrice:     0.048150,
		HighestPnl:     1.25, // 真实峰值
		RealtimeUpdated: time.Now(),
	}
	e.positions[sym] = pos

	// 当前价0.048450 → 盈利0.62%
	currentPrice := 0.048450
	close, reason := e.CheckProfitProtection(pos, currentPrice)
	if !close {
		t.Fatalf("期望硬回撤触发平仓, 实际未触发 (ddTerm软约束不够gate却应被硬回撤拦)")
	}
	t.Logf("硬回撤触发: %s", reason)
}

// TestCheckProfitProtection_未达峰值门槛不误杀
// 峰值0.8%(<ddThresholdLong=1.0)时不触发硬回撤, 交给SL。
func TestCheckProfitProtection_未达峰值门槛不误杀(t *testing.T) {
	e := &Executor{positions: make(map[string]*Position)}
	t.Setenv("X_LIQ_GATE", "65")
	sym := "TEST-USDT-SWAP"
	pos := &Position{
		Symbol:          sym,
		Side:            "buy",
		EntryPrice:      1.0,
		HighestPnl:      0.8,
		RealtimeUpdated: time.Now(),
	}
	e.positions[sym] = pos
	// 当前价0.6 → 盈利-40%(大亏), 硬回撤只在盈利时保护, 不应触发(交给SL/水下因子)
	close, _ := e.CheckProfitProtection(pos, 0.6)
	if close {
		t.Fatalf("亏损单不应被盈利回撤硬平触发(交给SL)")
	}
}
