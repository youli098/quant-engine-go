package engine

import (
	"strings"
	"testing"
	"time"
)

// TestScanPrioritySyms [2026-11-24 ①] 扫描优先币: 近 24h 信号按时间倒序、超 24h 剔除、
// 上限生效、不重复。持仓在 executor 为 nil 时不参与(实盘必填)。
func TestScanPrioritySyms(t *testing.T) {
	e := &Engine{}
	now := time.Now().Unix()
	e.sigRecent = map[string]int64{
		"A": now - 100,
		"B": now - 10,    // 最新
		"C": now - 90000, // 25h 前 → 剔除
	}
	got := e.scanPrioritySyms(25)
	if len(got) != 2 {
		t.Fatalf("应只保留 2 个(>24h 的 C 剔除), got %v", got)
	}
	if strings.Join(got, ",") != "B,A" {
		t.Fatalf("应按时间倒序 [B A], got %v", got)
	}
	// 上限
	e2 := &Engine{}
	m := map[string]int64{}
	for i := 0; i < 40; i++ {
		m[string(rune('a'+i))] = now - int64(i)
	}
	e2.sigRecent = m
	if n := len(e2.scanPrioritySyms(25)); n != 25 {
		t.Fatalf("上限 25 未生效, got %d", n)
	}
	// 空表/limit<=0
	if got := e2.scanPrioritySyms(0); got != nil {
		t.Fatalf("limit<=0 应返回 nil, got %v", got)
	}
	if got := (&Engine{}).scanPrioritySyms(25); len(got) != 0 {
		t.Fatalf("空信号表应返回空, got %v", got)
	}
}
