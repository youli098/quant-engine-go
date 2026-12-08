package engine

import (
	"os"
	"path/filepath"
	"testing"
)

// TestEntryPaused_Env [2026-12-08] 环境变量开关: PAUSE_ENTRY=1 必须暂停开仓。
func TestEntryPaused_Env(t *testing.T) {
	t.Setenv("PAUSE_ENTRY", "1")
	var e Engine
	if !e.entryPaused() {
		t.Fatal("PAUSE_ENTRY=1 时 entryPaused 必须为 true")
	}
}

// TestEntryPaused_File [2026-12-08] 文件开关: 可执行文件同目录存在 PAUSE_ENTRY 即暂停, 删除即恢复。
func TestEntryPaused_File(t *testing.T) {
	t.Setenv("PAUSE_ENTRY", "")
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("无法定位测试可执行文件: %v", err)
	}
	path := filepath.Join(filepath.Dir(exe), "PAUSE_ENTRY")
	if err := os.WriteFile(path, []byte("1"), 0o644); err != nil {
		t.Skipf("测试目录不可写: %v", err)
	}
	defer os.Remove(path)

	var e Engine
	if !e.entryPaused() {
		t.Fatal("PAUSE_ENTRY 文件存在时 entryPaused 必须为 true")
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("删除 %s 失败: %v", path, err)
	}
	if e.entryPaused() {
		t.Fatal("PAUSE_ENTRY 文件删除后 entryPaused 必须为 false")
	}
}