package lr_short

import (
	"os"
	"path/filepath"
	"testing"

	"quant-engine/internal/contract"
)

func writeLRPack(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pack.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// #33 LongP==0 的 short-only 合法包不得被拒
func TestLoadShortOnlyPackAllowed(t *testing.T) {
	p := writeLRPack(t, `{
	  "version": "t",
	  "thresholds": {"long_p": 0, "short_p_long": 0.3},
	  "execution": {"sl_atr": 8, "sl_cap_pct": 8, "tp_atr": 12, "max_hold_min": 240, "stake": 0.1, "max_pos": 5},
	  "models": {"BTC-USDT-SWAP": {"w": [0,0,0,0,0,0,0], "b": 0}}
	}`)
	if _, err := LoadLRPack(p); err != nil {
		t.Fatalf("short-only pack (long_p=0) must load: %v", err)
	}
}

func TestLoadMissingShortPStillFails(t *testing.T) {
	p := writeLRPack(t, `{
	  "version": "t",
	  "thresholds": {"long_p": 0.95, "short_p_long": 0},
	  "execution": {"sl_atr": 8, "sl_cap_pct": 8, "tp_atr": 12, "max_hold_min": 240, "stake": 0.1, "max_pos": 5},
	  "models": {"BTC-USDT-SWAP": {"w": [0,0,0,0,0,0,0], "b": 0}}
	}`)
	if _, err := LoadLRPack(p); err == nil {
		t.Fatal("short_p_long<=0 must still error")
	}
}

func TestExecPartialConfigBackfillsPerField(t *testing.T) {
	p := writeLRPack(t, `{
	  "version": "t",
	  "thresholds": {"long_p": 0, "short_p_long": 0.3},
	  "execution": {"sl_atr": 8, "sl_cap_pct": 8, "tp_atr": 12, "max_hold_min": 240, "stake": 0.1, "max_pos": 5},
	  "models": {"BTC-USDT-SWAP": {"w": [0,0,0,0,0,0,0], "b": 0}}
	}`)
	s, err := New(p, 0, 0, 0, contract.ExecParams{SLAtr: 3})
	if err != nil {
		t.Fatal(err)
	}
	e := s.Exec()
	if e.SLAtr != 3 {
		t.Fatalf("SLAtr=%v want 3", e.SLAtr)
	}
	if e.TPAtr != 12 {
		t.Fatalf("TPAtr=%v want 12 (per-field default)", e.TPAtr)
	}
	if e.MaxHoldMin != 240 {
		t.Fatalf("MaxHoldMin=%v want 240 (per-field default)", e.MaxHoldMin)
	}
	if e.SLCapPct != 8 {
		t.Fatalf("SLCapPct=%v want 8 (per-field default)", e.SLCapPct)
	}
}
