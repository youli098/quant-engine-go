package signal

import (
	"testing"

	"quant-engine/okx"
)

// ---------------------------------------------------------------------------
// 2-2 截面排名池：停更/退市币必须被清掉
// ---------------------------------------------------------------------------

// TestPurgeStaleUniverse1H_只清停更的币
//
// cs1H 是"扫描池 ∪ CS名单"的并集（两个调用方各喂一部分），
// 所以清理不能按"在不在某一方的名单里"做 —— 只能按数据新不新鲜做。
func TestPurgeStaleUniverse1H_只清停更的币(t *testing.T) {
	csMu.Lock()
	cs1H = map[string][]okx.Candle{
		"FRESH-USDT-SWAP": {{Ts: 1780000000000, Close: 1, High: 1, Low: 1, Open: 1}},
		"OLD-USDT-SWAP":   {{Ts: 1780000000000 - 100*3600*1000, Close: 1, High: 1, Low: 1, Open: 1}},
		"EMPTY-USDT-SWAP": {},
	}
	csMu.Unlock()

	cutoff := int64(1780000000000 - 48*3600*1000)
	n := PurgeStaleUniverse1H(cutoff)
	if n != 2 {
		t.Fatalf("应清掉 OLD + EMPTY 共 2 个，实际 %d", n)
	}
	csMu.RLock()
	defer csMu.RUnlock()
	if _, ok := cs1H["FRESH-USDT-SWAP"]; !ok {
		t.Fatal("新鲜的币不该被清掉")
	}
	if _, ok := cs1H["OLD-USDT-SWAP"]; ok {
		t.Fatal("停更的币必须被清掉")
	}
	if _, ok := cs1H["EMPTY-USDT-SWAP"]; ok {
		t.Fatal("空数据的币必须被清掉")
	}
}

// TestPurgeStaleUniverse1H_边界正好等于cutoff不清
func TestPurgeStaleUniverse1H_边界正好等于cutoff不清(t *testing.T) {
	ts := int64(1780000000000)
	csMu.Lock()
	cs1H = map[string][]okx.Candle{
		"BORDER-USDT-SWAP": {{Ts: ts, Close: 1, High: 1, Low: 1, Open: 1}},
	}
	csMu.Unlock()

	if n := PurgeStaleUniverse1H(ts); n != 0 {
		t.Fatalf("ts 正好等于 cutoff 应保留(判定是「早于」而非「等于」)，实际清掉 %d", n)
	}
	if n := PurgeStaleUniverse1H(ts + 1); n != 1 {
		t.Fatalf("cutoff 比 ts 晚 1ms 就该清掉，实际清掉 %d", n)
	}
}

// TestPurgeStaleUniverse1H_无停更时返回0且不置脏
func TestPurgeStaleUniverse1H_无停更时返回0(t *testing.T) {
	resetCSTablesForTest(t, 60)
	csMu.Lock()
	csDirty = false
	csMu.Unlock()

	if n := PurgeStaleUniverse1H(0); n != 0 {
		t.Fatalf("全是新数据时不该清掉任何币，实际 %d", n)
	}
	csMu.RLock()
	defer csMu.RUnlock()
	if csDirty {
		t.Fatal("没清掉任何币时不该把表置脏(否则每小时白白重算一次排名)")
	}
}

// TestCSReadyMinUniverse提高到训练量级
//
// 50 币池里排第 25 = 50 分位；410 币池里排第 25 = 6 分位。
// 百分位是相对量，池子规模差一个量级时特征语义完全不同。
func TestCSReadyMinUniverse提高到训练量级(t *testing.T) {
	if CSReadyMinUniverse() < 300 {
		t.Fatalf("就绪闸应在训练池(~410)量级，实际 %d", CSReadyMinUniverse())
	}
	// 小池子必须判未就绪
	resetCSTablesForTest(t, 50)
	if st := CSUniverseSnapshot(1780000000000); st.Ready {
		t.Fatalf("50 币的排名池必须判未就绪(n=%d)", st.UniverseN)
	}
}
