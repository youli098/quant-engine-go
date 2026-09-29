// engine/alerts_test.go — [P2] 告警聚合通道自测
package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAlertf_写alerts_log带时间戳与分类(t *testing.T) {
	ResetAlertThrottle()
	path := filepath.Join(t.TempDir(), "alerts.log")
	SetAlertLogPath(path)
	defer SetAlertLogPath("")

	if !Alertf(AlertReconcile, "测试告警 %d", 42) {
		t.Fatal("首次告警不应被节流")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("alerts.log 未写入: %v", err)
	}
	line := string(raw)
	if !strings.Contains(line, "[RECONCILE]") || !strings.Contains(line, "测试告警 42") {
		t.Errorf("分类/内容缺失: %q", line)
	}
	// 时间戳格式: "2006-01-02 15:04:05"
	if len(line) < 20 || line[4] != '-' || line[10] != ' ' || line[13] != ':' {
		t.Errorf("时间戳格式错: %q", line)
	}
}

func TestAlertf_同分类60s节流(t *testing.T) {
	ResetAlertThrottle()
	path := filepath.Join(t.TempDir(), "alerts.log")
	SetAlertLogPath(path)
	defer SetAlertLogPath("")

	if !Alertf(AlertDataStale, "第一次") {
		t.Fatal("首次应输出")
	}
	if Alertf(AlertDataStale, "第二次(应被节流)") {
		t.Fatal("同分类 60s 内应被节流")
	}
	// 不同分类不受节流影响
	if !Alertf(AlertSignalAnomaly, "另一分类") {
		t.Fatal("不同分类不应被节流")
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "第二次") {
		t.Errorf("被节流的告警不应落盘: %q", raw)
	}
	if !strings.Contains(string(raw), "另一分类") {
		t.Errorf("不同分类应落盘: %q", raw)
	}

	// 节流窗口过期后重新输出
	AlertThrottleWindow = 10 * time.Millisecond
	defer func() { AlertThrottleWindow = 60 * time.Second }()
	time.Sleep(20 * time.Millisecond)
	if !Alertf(AlertDataStale, "窗口过期后") {
		t.Fatal("节流窗口过期后应重新输出")
	}
}

func TestAlertf_五类分类常量存在(t *testing.T) {
	for _, c := range []string{AlertLossThreshold, AlertReconcile, AlertDataStale, AlertSignalAnomaly, AlertSLViolation} {
		if c == "" {
			t.Error("分类常量为空")
		}
	}
}
