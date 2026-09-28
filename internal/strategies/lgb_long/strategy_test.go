package lgb_long

import (
	"os"
	"path/filepath"
	"testing"

	"quant-engine/internal/contract"
)

func writePackFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pack.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const execPackJSON = `{
  "version": "t",
  "feature_count": 34,
  "tree_count": 1,
  "best_thresholds": {"long": 0.5, "short": 0.0},
  "execution": {"sl_atr": 8, "sl_cap_pct": 8, "tp_atr": 24, "max_hold_min": 240, "stake": 0.1, "max_pos": 5},
  "trees": [{"tree_structure": {"leaf_value": 0.0}}]
}`

// #11 只配 sl_atr 时, 其余字段逐个回填模型包默认 (不再全有或全无)
func TestExecPartialConfigBackfillsPerField(t *testing.T) {
	s, err := New(writePackFile(t, execPackJSON), 0, contract.ExecParams{SLAtr: 3})
	if err != nil {
		t.Fatal(err)
	}
	e := s.Exec()
	if e.SLAtr != 3 {
		t.Fatalf("SLAtr=%v want 3 (config wins)", e.SLAtr)
	}
	if e.TPAtr == 0 {
		t.Fatalf("TPAtr must backfill pack default, got %v", e.TPAtr)
	}
	if e.MaxHoldMin == 0 {
		t.Fatalf("MaxHoldMin must backfill pack default, got %v", e.MaxHoldMin)
	}
	if e.SLCapPct == 0 {
		t.Fatalf("SLCapPct must backfill pack default, got %v", e.SLCapPct)
	}
	if e.TPAtr != 24 {
		t.Fatalf("TPAtr=%v want 24", e.TPAtr)
	}
	if e.MaxHoldMin != 240 {
		t.Fatalf("MaxHoldMin=%v want 240", e.MaxHoldMin)
	}
}
