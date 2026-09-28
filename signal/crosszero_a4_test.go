package signal

import "testing"

// TestGetCSCTXMissingSymbolFillsZero 训练端缺席币 CS=zeros；生产曾误填 50。
// 2026-09-18 A4: GetCSCTX 必须与 ml_train_v6.py feat_zero/cross_dims 对齐。
func TestGetCSCTXMissingSymbolFillsZero(t *testing.T) {
	resetCSTablesForTest(t, 400) // [2026-09-25 2-2] ready 闸 50→390, 测试池必须够大
	cs, ctx, st := GetCSCTXEx("NOT-IN-UNIVERSE-USDT-SWAP", 1780000000000)
	if cs[0] != 0 || cs[1] != 0 || cs[2] != 0 {
		t.Fatalf("missing symbol CS want 0,0,0 got %v", cs)
	}
	if !st.Ready || st.InUniverse {
		t.Fatalf("status want Ready=true InUniverse=false got %+v", st)
	}
	_ = ctx
}

func TestGetCSCTXUniverseNotReady(t *testing.T) {
	resetCSTablesForTest(t, 10) // <<390
	_, _, st := GetCSCTXEx("ANY-USDT-SWAP", 1780000000000)
	if st.Ready {
		t.Fatalf("universe n=10 should not be Ready, got %+v", st)
	}
	if st.UniverseN != 11 { // helper: n + BTC
		t.Fatalf("UniverseN=%d", st.UniverseN)
	}
}

func TestGetCSCTXInUniverseHasRank(t *testing.T) {
	resetCSTablesForTest(t, 400)
	sym := testCSSymbol(0) // BTC-USDT-SWAP in helper uses index 0 rename
	// helper 把 i=0 命名为 BTC；用 i=1 的普通币
	sym = testCSSymbol(1)
	cs, _, st := GetCSCTXEx(sym, 1780000000000)
	if !st.InUniverse || !st.Ready {
		t.Fatalf("status %+v", st)
	}
	for i, v := range cs {
		if v < 0 || v > 100 {
			t.Fatalf("cs[%d]=%v out of range", i, v)
		}
	}
}
