package trade

import "testing"

// P0-1: 缩仓/降档之后必须再过 minSz 与名义闸，禁止 floor 到 lotSz 后送非法单。
func TestEnsureLegalOrderSize_低于minSz必须拒绝(t *testing.T) {
	// lotSz=0.01 minSz=0.1：风险缩仓把 size 压到 0.05 → align 后 0.05 < minSz
	_, ok, reason := ensureLegalOrderSize(0.05, 100, 0.01, 0.1, 1)
	if ok {
		t.Fatal("sz < minSz 必须拒绝")
	}
	if reason == "" {
		t.Fatal("拒绝时必须给原因")
	}
}

func TestEnsureLegalOrderSize_名义不足必须拒绝(t *testing.T) {
	// sz=0.1 px=30 ctVal=1 → 名义 3 < 5
	_, ok, _ := ensureLegalOrderSize(0.1, 30, 0.1, 0.1, 1)
	if ok {
		t.Fatal("名义 < 5 USDT 必须拒绝")
	}
}

func TestEnsureLegalOrderSize_对齐且过闸(t *testing.T) {
	sz, ok, reason := ensureLegalOrderSize(0.19, 100, 0.1, 0.1, 1)
	if !ok {
		t.Fatalf("合法单被拒: %s", reason)
	}
	if sz != 0.1 {
		t.Fatalf("应向下对齐到 0.1, 得 %v", sz)
	}
}

func TestEnsureLegalOrderSize_不足lotSz不得抬到minSz(t *testing.T) {
	// 0.04 align 后 0 < minSz，禁止把 0 抬成 minSz 硬开
	_, ok, _ := ensureLegalOrderSize(0.04, 100, 0.1, 0.1, 1)
	if ok {
		t.Fatal("不足一个 lotSz 必须拒绝，不得抬量")
	}
}
