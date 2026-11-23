package engine

import (
	"strings"
	"testing"
	"time"
)

// TestPrioritizeCacheSyms [2026-11-24 A+] 刷新排序: 近 24h 出过信号的币按时间倒序排前,
// 其余保持原序; 超过 24h 的信号不参与排序; 不增不减任何币。
func TestPrioritizeCacheSyms(t *testing.T) {
	e := &Engine{}
	now := time.Now().Unix()
	e.sigRecent = map[string]int64{
		"A": now - 100,   // 24h 内(较早)
		"B": now - 50,    // 24h 内(最新)
		"D": now - 90000, // 25h 前 → 过期, 不参与
		"Z": now - 10,    // 不在本轮池子里 → 不许被塞进来
	}
	got := e.prioritizeCacheSyms([]string{"A", "B", "C", "D"})
	want := []string{"B", "A", "C", "D"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
	// 不增不减: 长度必须等于输入
	if len(got) != 4 {
		t.Fatalf("币数变化: %d", len(got))
	}
	// 无近期信号 → 原序不变
	e2 := &Engine{}
	got2 := e2.prioritizeCacheSyms([]string{"X", "Y"})
	if strings.Join(got2, ",") != "X,Y" {
		t.Fatalf("空信号表应保持原序, got %v", got2)
	}
}
