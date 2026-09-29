// engine/alerts.go — [P2 可观测性] 统一 [告警] 聚合通道
//
// 所有告警走 Alertf(category, format, args...), 写两处:
//  1. engine.addLog  — 前端可见(经 onLog → WS 实时推送)
//  2. alerts.log     — 追加落盘, 带时间戳+分类, 便于事后 grep
//
// 铁律: 本文件只做「记录+播报」。绝不做任何自动停机/熔断/减仓动作 —— 告警只准打日志。
package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 告警分类(预留五类, 新增分类直接加常量即可)
const (
	AlertLossThreshold = "LOSS_THRESHOLD" // 亏损阈值类
	AlertReconcile     = "RECONCILE"      // 对账差异类
	AlertDataStale     = "DATA_STALE"     // 数据陈旧类
	AlertSignalAnomaly = "SIGNAL_ANOMALY" // 信号异常类
	AlertSLViolation   = "SL_VIOLATION"   // 止损违规类
)

var (
	alertMu      sync.Mutex
	alertLast    = map[string]time.Time{} // 同分类节流: 60s 内只出一条防刷屏
	alertSink    *Engine                  // 可选: 挂到 Engine.addLog 走前端可见通道
	alertLogPath string                   // 默认 exe 目录 alerts.log

	// AlertThrottleWindow 同分类节流窗口(测试可调小)
	AlertThrottleWindow = 60 * time.Second
)

// SetAlertSink 注册前端可见日志通道(引擎创建后调用一次)
func SetAlertSink(e *Engine) {
	alertMu.Lock()
	alertSink = e
	alertMu.Unlock()
}

// SetAlertLogPath 自定义 alerts.log 路径(默认 exe 目录; 测试注入临时目录)
func SetAlertLogPath(p string) {
	alertMu.Lock()
	alertLogPath = p
	alertMu.Unlock()
}

// Alertf 统一告警入口。
// 返回 true=实际输出; false=被节流窗口吞掉(同分类 60s 内只出一条)。
// 绝不触发任何自动动作, 仅写日志。
func Alertf(category, format string, args ...interface{}) bool {
	if category == "" {
		category = "GENERAL"
	}
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("[告警][%s] %s", category, msg)

	alertMu.Lock()
	now := time.Now()
	if last, ok := alertLast[category]; ok && now.Sub(last) < AlertThrottleWindow {
		alertMu.Unlock()
		return false // 节流: 静默丢弃, 防刷屏
	}
	alertLast[category] = now
	sink := alertSink
	path := alertLogPath
	alertMu.Unlock()

	// ① 前端可见: Engine.addLog → 内存环形缓冲 + onLog(WS 推送) + engine.log
	if sink != nil {
		sink.addLog(line)
	} else {
		logWarn("alert", "%s", line) // sink 未注册时兜底走统一日志
	}

	// ② alerts.log 追加(带时间戳+分类)
	if path == "" {
		path = defaultAlertLogPath()
	}
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
		fmt.Fprintf(f, "%s [%s] %s\n", now.Format("2006-01-02 15:04:05"), category, msg)
		f.Close()
	} else {
		logWarn("alert", "[告警] alerts.log 写入失败(%s): %v", path, err)
	}
	return true
}

// ResetAlertThrottle 清空节流状态(测试/手动重放用)
func ResetAlertThrottle() {
	alertMu.Lock()
	alertLast = map[string]time.Time{}
	alertMu.Unlock()
}

// defaultAlertLogPath 默认落 exe 目录(双击启动时 cwd 不可控)
func defaultAlertLogPath() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "alerts.log")
	}
	return "alerts.log"
}

// mirrorAlertLog 把 logWarn 直发的 "[告警][分类] msg" 埋点镜像进 alerts.log,
// 统一告警出口: Alertf 是分类入口, logWarn 埋点是兼容入口, 最终都落同一文件。
// 只追加文件: 无节流(调用方已节流)、无前端播报(已在 engine.log)、绝不自动动作。
// 只解析 "[告警][分类] rest" 形态; 解析不出分类用 GENERAL。
func mirrorAlertLog(line string) {
	category := "GENERAL"
	rest := line
	if strings.HasPrefix(line, "[告警][") {
		body := line[len("[告警]["):]
		if idx := strings.Index(body, "]"); idx > 0 {
			category = body[:idx]
			rest = strings.TrimSpace(body[idx+1:])
		}
	}
	alertMu.Lock()
	path := alertLogPath
	alertMu.Unlock()
	if path == "" {
		path = defaultAlertLogPath()
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return // 镜像失败静默: engine.log 已有原始告警, 不递归告警
	}
	fmt.Fprintf(f, "%s [%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), category, rest)
	f.Close()
}
