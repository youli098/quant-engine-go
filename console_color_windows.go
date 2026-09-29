//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

// enableVT 打开 Windows 控制台 VT 转义处理 (ENABLE_VIRTUAL_TERMINAL_PROCESSING=0x4)。
// Win10 1511+ 支持; 失败静默(退化为无色输出, 绝不因此起不来)。
func enableVT() {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getStd := kernel32.NewProc("GetStdHandle")
	getMode := kernel32.NewProc("GetConsoleMode")
	setMode := kernel32.NewProc("SetConsoleMode")

	const stdOutputHandle = ^uintptr(10) // (DWORD)STD_OUTPUT_HANDLE = -11
	h, _, _ := getStd.Call(stdOutputHandle)
	if h == 0 || h == ^uintptr(0) {
		return
	}
	var mode uint32
	if r, _, _ := getMode.Call(h, uintptr(unsafe.Pointer(&mode))); r == 0 {
		return
	}
	setMode.Call(h, uintptr(mode|0x0004))
}
