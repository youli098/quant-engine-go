// engine/logger.go — 统一结构化日志
// [2026-09-28 重构] 原代码 log.Printf 散落各处, 无级别/无结构/不可过滤。
// 格式: [YYYY/MM/DD HH:MM:SS] [LEVEL] [模块] 消息
package engine

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// LogLevel 日志级别
type LogLevel int

const (
	LogDebug LogLevel = iota
	LogInfo
	LogWarn
	LogError
)

func (l LogLevel) String() string {
	switch l {
	case LogDebug:
		return "DEBUG"
	case LogInfo:
		return "INFO"
	case LogWarn:
		return "WARN"
	case LogError:
		return "ERROR"
	}
	return "?"
}

var (
	_logMu     sync.Mutex
	_logLevel  = LogInfo // 默认 INFO
	_logModule = "engine"
)

// SetLogLevel 设置全局日志级别
func SetLogLevel(lv LogLevel) {
	_logMu.Lock()
	_logLevel = lv
	_logMu.Unlock()
}

// logf 统一格式化日志
// [2026-09-28] 不用 _logMu: WS 冻结时 log.Printf 阻塞, _logMu 不释放导致所有日志调用堵死
func logf(lv LogLevel, module, format string, args ...interface{}) {
	if lv < _logLevel {
		return
	}
	msg := fmt.Sprintf(format, args...)
	log.Printf("[%s] [%s] %s", lv.String(), module, msg)
}

// 便捷方法
func logDebug(module, format string, args ...interface{}) { logf(LogDebug, module, format, args...) }
func logInfo(module, format string, args ...interface{})  { logf(LogInfo, module, format, args...) }
func logWarn(module, format string, args ...interface{}) {
	// [告警通道统一] logWarn 直发的 "[告警][分类]" 埋点镜像进 alerts.log,
	// 与 Alertf 分类入口汇流到同一文件。module=="alert" 是 Alertf 的兜底路径
	// (Alertf 自己已写 alerts.log), 跳过避免双写; 解析/写失败均静默不递归。
	msg := fmt.Sprintf(format, args...)
	logf(LogWarn, module, format, args...)
	if module != "alert" && strings.HasPrefix(msg, "[告警]") {
		mirrorAlertLog(msg)
	}
}
func logError(module, format string, args ...interface{}) { logf(LogError, module, format, args...) }

// [P2-13/P2-10] 高频路径补日志的节流器: 同一 key 在 every 间隔内只打一条, 防刷屏。
// key 集合是固定有限的(操作名±symbol), map 不会膨胀; 并发下偶发多打一条, 日志语义无损。
var _warnThrottle sync.Map // key(string) -> int64(上次打印的 UnixNano)

func logWarnThrottled(key string, every time.Duration, module, format string, args ...interface{}) {
	now := time.Now().UnixNano()
	last, loaded := _warnThrottle.LoadOrStore(key, now)
	if loaded {
		if now-last.(int64) < int64(every) {
			return
		}
		_warnThrottle.Store(key, now)
	}
	logWarn(module, format, args...)
}

// Engine.AddLog 保持兼容 — 内部走统一日志 + 内存环形缓冲
func (e *Engine) addLogCompat(msg string) {
	// 提取模块标签(方括号前缀)
	module := "engine"
	if strings.HasPrefix(msg, "[") {
		if idx := strings.Index(msg, "]"); idx > 1 {
			module = msg[1:idx]
		}
	}
	logInfo(module, "%s", msg)
}
