package signal

import "testing"

func TestSetScanThresholds_RollingSentinelSkipsCompare(t *testing.T) {
	// long sentinel -1 must not be coerced to 0.50 and must not count as pass
	SetScanThresholds(-1, 0.50)
	lt, st := GetScanThresholds()
	if lt != -1 {
		t.Fatalf("long thr=%v want -1", lt)
	}
	if st != 0.50 {
		t.Fatalf("short thr=%v want 0.50", st)
	}
	_sstN.Store(0)
	_sstHi.Store(0)
	RecordScanProb(0.99, 0.0)
	n, _, _, hi := TakeScanStats()
	if n != 1 { t.Fatalf("n=%d want 1", n) }
	if hi != 0 { t.Fatalf("hi=%d want 0", hi) }
	SetScanThresholds(0.74, 0.50)
	RecordScanProb(0.80, 0.0)
	_, _, _, hi2 := TakeScanStats()
	if hi2 != 1 { t.Fatalf("hi2=%d want 1", hi2) }
	SetScanThresholds(0, 0)
	lt3, _ := GetScanThresholds()
	if lt3 != 0.50 { t.Fatalf("unset thr=%v want 0.50", lt3) }
}
