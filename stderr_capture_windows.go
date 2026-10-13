//go:build windows

package main

// setStderrHandle [Windows] 把进程的 STD_ERROR_HANDLE 换成 crash 日志文件句柄。
// 可靠性依据(Go SDK 实证): runtime/os_windows.go write1 每次写 stderr 都
// 动态 stdcall GetStdHandle(STD_ERROR_HANDLE)(os_windows.go:564), 不缓存句柄,
// 所以换句柄后 panic/fatal 文本必然落到 crash 文件。
// syscall 包只导出常量不导出 SetStdHandle(SDK 无此函数), kernel32 直调。
import (
	"os"
	"syscall"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procSetStdHandle = kernel32.NewProc("SetStdHandle")
)

func setStderrHandle(f *os.File) {
	const stdErrorHandle = ^uintptr(11) // -12, 与 syscall.STD_ERROR_HANDLE 同值
	procSetStdHandle.Call(stdErrorHandle, f.Fd())
}
