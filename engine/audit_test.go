package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAuditLogger(t *testing.T) {
	dir := t.TempDir()
	al, err := NewAuditLogger(dir)
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	defer al.Close()

	// Log an open event
	al.LogOpen("BTC-USDT-SWAP", "buy", "lgb_long_r12", 50000, 0.1, 500, 10,
		0.85, 1.5, 8.0, 12.0, "order123", "signal")
	if al.Count() != 1 {
		t.Errorf("Count = %d, want 1", al.Count())
	}

	// Log a close event
	al.LogClose("BTC-USDT-SWAP", "buy", 50000, 51000, 100, 2.0, "take_profit", 48)
	if al.Count() != 2 {
		t.Errorf("Count = %d, want 2", al.Count())
	}

	// Verify file contents
	files, _ := filepath.Glob(filepath.Join(dir, "audit_*.jsonl"))
	if len(files) == 0 {
		t.Fatal("no audit file created")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("read audit file: %v", err)
	}

	// Parse first line
	var ev AuditEvent
	firstLine := data
	for i, b := range data {
		if b == '\n' {
			firstLine = data[:i]
			break
		}
	}
	if err := json.Unmarshal(firstLine, &ev); err != nil {
		t.Fatalf("parse audit line: %v", err)
	}
	if ev.Type != "open" {
		t.Errorf("first event type = %q, want open", ev.Type)
	}
	if ev.Symbol != "BTC-USDT-SWAP" {
		t.Errorf("symbol = %q, want BTC-USDT-SWAP", ev.Symbol)
	}
}

func TestAuditLoggerNil(t *testing.T) {
	// nil logger should not panic
	var al *AuditLogger
	al.LogOpen("BTC", "buy", "test", 1, 1, 1, 1, 0.5, 1, 1, 1, "", "")
	al.LogClose("BTC", "buy", 1, 1, 1, 1, "", 0)
	al.LogReject("BTC", "buy", "test", 0.5)
	// no panic = pass
}

// ===== 常量合理性验证 =====

func TestConstantsReasonable(t *testing.T) {
	if CostBP <= 0 || CostBP > 100 {
		t.Errorf("CostBP = %v, should be in (0, 100]", CostBP)
	}
	if DefaultLeverage != 10 {
		t.Errorf("DefaultLeverage = %d, want 10", DefaultLeverage)
	}
	if MaxPos <= 0 {
		t.Error("MaxPos should be positive")
	}
	if ATRFloorPct < 0 || ATRFloorPct > 5 {
		t.Errorf("ATRFloorPct = %v, should be in [0, 5]", ATRFloorPct)
	}
	if StakePct <= 0 || StakePct > 1 {
		t.Errorf("StakePct = %v, should be in (0, 1]", StakePct)
	}
	if MarginSafetyPct <= 0 || MarginSafetyPct > 1 {
		t.Errorf("MarginSafetyPct = %v, should be in (0, 1]", MarginSafetyPct)
	}
	if LossStreakN <= 0 {
		t.Error("LossStreakN should be positive")
	}
	if LossCoolCD <= 0 {
		t.Error("LossCoolCD should be positive")
	}
}
