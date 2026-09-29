//go:build !windows

package main

// enableVT 非 Windows 平台无操作 (Linux/macOS 终端原生支持 ANSI)。
func enableVT() {}
