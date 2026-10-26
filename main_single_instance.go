//go:build windows

package main

import (
	"log"
	"os"
	"syscall"
	"time"
	"unsafe"
)

var (
	k32              = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW = k32.NewProc("CreateMutexW")
)

const errAlreadyExists = syscall.Errno(183) // ERROR_ALREADY_EXISTS

// acquireSingleInstance 用命名互斥体保证同一登录会话只有一个引擎实例。
//
// [2026-10-27 双开事故] 引擎没有单实例锁, 双击两次会并起两个进程:
//   - 各自 RestoreShadowPositions() 读同一份 shadow_state.live.json
//   - 各自 saveShadowLocked() 覆写该文件
//   → 影子保证金翻倍(实测 2 仓 $207.93 显示 $415.96/$748.57)、仓位互相覆盖、
//     平仓记录对不上。互斥体在进程崩溃时由内核自动释放, 不会像锁文件那样卡死。
// 返回 (handle, true) 表示成功拿到锁; (handle, false) 表示已有实例在跑。
func acquireSingleInstance(name string) (uintptr, bool) {
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		log.Printf("[单实例] 名称非法: %v", err)
		return 0, true // 宁可放行也不因锁自身故障拒绝启动
	}
	h, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(p)))
	if h == 0 {
		log.Printf("[单实例] CreateMutex 失败(%v), 跳过互斥", callErr)
		return 0, true
	}
	if e, ok := callErr.(syscall.Errno); ok && e == errAlreadyExists {
		return h, false
	}
	return h, true
}

// ensureSingleInstance 已有实例则打日志并退出(退出码 2), 供 main 首行调用。
func ensureSingleInstance(mutexName string) {
	if _, ok := acquireSingleInstance(mutexName); !ok {
		log.Printf("[单实例] 已有引擎在运行(互斥体 %s 被占用), 本实例退出 —— 双开会互写 shadow_state 造成保证金翻倍", mutexName)
		// 留 3 秒让用户看清窗口里的提示(双击启动时窗口会一闪而过)
		time.Sleep(3 * time.Second)
		os.Exit(2)
	}
}