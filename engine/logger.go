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
func logf(lv LogLevel, module, format string, args ...interface{}) {
	_logMu.Lock()
	minLevel := _logLevel
	_logMu.Unlock()
	if lv < minLevel {
		return
	}
	msg := fmt.Sprintf(format, args...)
	ts := time.Now().Format("2006/01/02 15:04:05")
	log.Printf("[%s] [%-5s] [%s] %s", ts, lv.String(), module, msg)
}

// 便捷方法
func logDebug(module, format string, args ...interface{}) { logf(LogDebug, module, format, args...) }
func logInfo(module, format string, args ...interface{})  { logf(LogInfo, module, format, args...) }
func logWarn(module, format string, args ...interface{})  { logf(LogWarn, module, format, args...) }
func logError(module, format string, args ...interface{}) { logf(LogError, module, format, args...) }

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
