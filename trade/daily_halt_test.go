package trade

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-engine/internal/contract"
	"quant-engine/internal/risk"
)

// TestDailyLossHalt_重启后同日仍熔断 [日亏熔断 2026-10-12] 熔断触发日落盘 risk_state.json(haltDay,
// 现有 .bak→.tmp→rename 原子写), 重启(新进程=全新 Executor)读盘后同日仍熔断, 次日由闸按
// CST 自然日自动失效; 拦截点唯一在 risk.Pipeline.dailyLossHaltGate 同一裁判层。
func TestDailyLossHalt_重启后同日仍熔断(t *testing.T) {
	dir := t.TempDir()
	db, err := NewTradeDB(filepath.Join(dir, "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	newExec := func() *Executor {
		return &Executor{
			db: db, positions: map[string]*Position{},
			cooldowns: map[string]time.Time{}, blacklist: map[string]time.Time{},
			lossStreak: map[string]int{},
		}
	}
	day := time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")

	e1 := newExec()
	e1.SetDailyLossHalt(day)
	if e1.DailyLossHaltDay() != day {
		t.Fatalf("内存标志位应为触发日 %s, got=%q", day, e1.DailyLossHaltDay())
	}

	// "重启": 全新 Executor(内存从零) 从盘读回
	e2 := newExec()
	e2.LoadRiskState()
	if e2.DailyLossHaltDay() != day {
		t.Fatalf("重启后同日仍熔断(读盘): 期望 %s, got=%q", day, e2.DailyLossHaltDay())
	}

	// 拦截走 risk.Pipeline 同一裁判层(不是 executor 私设第二道拦截)
	p := risk.NewPipeline(risk.Config{DailyLossHaltPct: 10})
	ctx := contract.MarketCtx{Backtest: true, NowMs: time.Now().UnixMilli()}
	for _, side := range []contract.Side{contract.SideBuy, contract.SideSell} {
		st := &risk.PortfolioState{HaltDay: e2.DailyLossHaltDay(), Held: map[string]bool{}, CdUntil: map[string]int64{}}
		ok, why := p.Check(&contract.Signal{Symbol: "BTC-USDT-SWAP", Side: side}, st, ctx, false)
		if ok {
			t.Fatalf("重启读盘恢复后 side=%v 应被拦", side)
		}
		if !strings.Contains(why, "daily_loss_halt") {
			t.Fatalf("理由应点名 daily_loss_halt 闸, got=%q", why)
		}
	}
}
