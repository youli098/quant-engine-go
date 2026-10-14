package trade

import (
	"encoding/json"
	"testing"
)

// [动态空闸 2026-10-15] 滚动战绩缓冲: 入环/截尾/顺序/裸实例防御 + 落盘格式往返 + 老格式兼容。
func TestNoteRecentPnlRing(t *testing.T) {
	var e Executor // 裸实例(不经 NewExecutor)必须安全
	for i := 0; i < 20; i++ {
		e.noteRecentPnlLocked(float64(i))
	}
	if len(e.recentPnl) != 16 {
		t.Fatalf("环上限16: got %d", len(e.recentPnl))
	}
	if e.recentPnl[0] != 4 || e.recentPnl[15] != 19 {
		t.Fatalf("旧→新顺序/截尾错: %v", e.recentPnl)
	}
}

func TestRiskStateRecentPnlRoundTrip(t *testing.T) {
	out := riskStateJSON{RecentPnl: []float64{-1.5, 2, 3.25}}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var in riskStateJSON
	if err := json.Unmarshal(b, &in); err != nil {
		t.Fatal(err)
	}
	if len(in.RecentPnl) != 3 || in.RecentPnl[2] != 3.25 {
		t.Fatalf("roundtrip: %v", in.RecentPnl)
	}
	// 老格式文件(无 recentPnl 键)必须解出空切片且不 panic
	var old riskStateJSON
	if err := json.Unmarshal([]byte(`{"lossStreak":{"A":2}}`), &old); err != nil {
		t.Fatal(err)
	}
	if len(old.RecentPnl) != 0 {
		t.Fatalf("老格式应为空: %v", old.RecentPnl)
	}
}
