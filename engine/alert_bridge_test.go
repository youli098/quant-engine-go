// alert_bridge_test.go — [告警通道统一] logWarn 埋点镜像进 alerts.log 的回归测试
//
// 保证: ①logWarn("[告警][CAT] ...") 会落 alerts.log 且分类正确
//       ②Alertf 的 module=="alert" 兜底路径不双写
package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func withTmpAlertLog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	SetAlertLogPath(filepath.Join(dir, "alerts.log"))
	ResetAlertThrottle()
	t.Cleanup(func() { SetAlertLogPath(""); ResetAlertThrottle() })
	return filepath.Join(dir, "alerts.log")
}

func readAlertLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("alerts.log 未生成: %v", err)
	}
	return string(b)
}

func TestLogWarn告警镜像进alertsLog(t *testing.T) {
	path := withTmpAlertLog(t)
	logWarn("engine", "[告警][DATA_STALE] bridge test %d", 42)
	content := readAlertLog(t, path)
	if !strings.Contains(content, "[DATA_STALE] bridge test 42") {
		t.Fatalf("alerts.log 缺少镜像行, got:\n%s", content)
	}
	// 时间戳前缀格式(Alertf 同款)
	if !strings.Contains(content, time.Now().Format("2006-01-02")) {
		t.Fatalf("alerts.log 缺少时间戳, got:\n%s", content)
	}
}

func TestLogWarn普通日志不进alertsLog(t *testing.T) {
	path := withTmpAlertLog(t)
	logWarn("engine", "普通警告 %d", 1) // 无 [告警] 前缀
	logInfo("engine", "[监控] 正常心跳")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		content := readAlertLog(t, path)
		if strings.Contains(content, "普通警告") {
			t.Fatalf("普通警告不应进 alerts.log, got:\n%s", content)
		}
	}
}

func TestAlertf兜底路径不双写(t *testing.T) {
	path := withTmpAlertLog(t)
	// sink 未注册 → Alertf 走 logWarn("alert", ...) 兜底; Alertf 自己写 alerts.log,
	// 桥接必须跳过(module=="alert"), 否则同一告警落两行。
	savedSink := alertSink
	alertMu.Lock()
	alertSink = nil
	alertMu.Unlock()
	t.Cleanup(func() {
		alertMu.Lock()
		alertSink = savedSink
		alertMu.Unlock()
	})
	Alertf("RECONCILE", "dup check %d", 7)
	content := readAlertLog(t, path)
	if n := strings.Count(content, "dup check 7"); n != 1 {
		t.Fatalf("告警应恰好落 1 行, 实际 %d 行:\n%s", n, content)
	}
}
