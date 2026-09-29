// console_color.go — [2026-09-29] 命令行窗口语义彩色圆点:
//
//	平仓/止损/强平/失败 = 红●   开仓/建仓/止盈 = 绿●   告警/冷却/超时 = 黄●
//
// 只包 stdout: engine.log(文件)保持纯文本, 绝不写入 ANSI 码。
// Windows 控制台需开 VT 处理(ENABLE_VIRTUAL_TERMINAL_PROCESSING), 否则转义码显示为乱码。
package main

import (
	"bytes"
	"os"
	"regexp"
)

// 语义分类(与前端日志面板同一套口径: 先判红再判绿再判黄)
var (
	reConsoleRed    = regexp.MustCompile(`平仓|止损|强平|爆仓|开仓失败|拒单|失败|错误|对账告警`)
	reConsoleGreen  = regexp.MustCompile(`开仓|建仓|买入|做多|做空|止盈`)
	reConsoleYellow = regexp.MustCompile(`警告|告警|冷却|超时|跳过|满仓`)
)

const (
	ansiReset = "\x1b[0m"
	ansiRed   = "\x1b[31m"
	ansiGreen = "\x1b[32m"
	ansiYellow = "\x1b[33m"
)

// consoleColorWriter 包装 stdout: 按行语义加彩色圆点前缀, 无语义的行原样透传。
type consoleColorWriter struct{ w *os.File }

func (c consoleColorWriter) Write(p []byte) (int, error) {
	lines := bytes.Split(p, []byte("\n"))
	for i, ln := range lines {
		lines[i] = colorizeLine(ln)
	}
	out := bytes.Join(lines, []byte("\n"))
	_, err := c.w.Write(out)
	return len(p), err // 报告原始长度, 满足 io.Writer 契约
}

func colorizeLine(ln []byte) []byte {
	s := string(ln)
	var color string
	switch {
	case reConsoleRed.MatchString(s):
		color = ansiRed
	case reConsoleGreen.MatchString(s):
		color = ansiGreen
	case reConsoleYellow.MatchString(s):
		color = ansiYellow
	default:
		return ln // 无语义: 不加圆点, 避免噪音
	}
	var b bytes.Buffer
	b.WriteString(color)
	b.WriteString("● ")
	b.WriteString(ansiReset)
	b.Write(ln)
	return b.Bytes()
}

// newConsoleWriter 返回着色 stdout(先开 VT), 供 log.SetOutput 使用。
func newConsoleWriter() interface {
	Write(p []byte) (int, error)
} {
	enableVT()
	return consoleColorWriter{w: os.Stdout}
}
