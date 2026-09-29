// engine/reconcile_hook_test.go — [P0-1] 对账 hook 自测(不依赖网络)
package engine

import (
	"strings"
	"testing"
	"time"

	"quant-engine/trade"
)

func TestReconcileSummary_摘要含计数与报告路径(t *testing.T) {
	rep := &trade.ReconcileReport{
		GeneratedAt:  time.Now(),
		OKXCount:     3,
		DBCount:      1,
		MatchedCount: 1,
		Diffs: []trade.Diff{
			{Kind: trade.DiffMissingInDB, Symbol: "A-USDT-SWAP", Detail: "漏单"},
			{Kind: trade.DiffPnlMismatch, Symbol: "B-USDT-SWAP", Detail: "盈亏偏差"},
			{Kind: trade.DiffLiquidation, Symbol: "C-USDT-SWAP", Detail: "强平"},
		},
	}
	s := reconcileSummary(rep, "reports/reconcile_20260929.txt")
	for _, want := range []string{"差异 3 条", "漏单:1", "MISSING_IN_DB", "报告: reports/reconcile_20260929.txt"} {
		if !strings.Contains(s, want) {
			t.Errorf("摘要缺少 %q:\n%s", want, s)
		}
	}
}

func TestReconcileSummary_超过5条截断(t *testing.T) {
	rep := &trade.ReconcileReport{}
	for i := 0; i < 8; i++ {
		rep.Diffs = append(rep.Diffs, trade.Diff{Kind: trade.DiffMissingInDB, Symbol: "X", Detail: "d"})
	}
	s := reconcileSummary(rep, "")
	if !strings.Contains(s, "其余 3 条见报告") {
		t.Errorf("应截断提示其余条数:\n%s", s)
	}
}

// runReconcileOnce 遇 tradeDB=nil 只跳过, 绝不 panic
func TestRunReconcileOnce_DB为nil安全(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic: %v", r)
		}
	}()
	runReconcileOnce(nil, "config.json")
}
