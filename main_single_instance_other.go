//go:build !windows

package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// [Linux 移植 2026-11-18] Windows 用命名互斥体(kernel32.CreateMutexW)保证单实例;
// Linux 上语义等价的做法是 flock: 进程存活期间独占该文件锁, 进程退出(含崩溃/被 kill -9)
// 时由内核自动释放 —— 不会像普通锁文件那样残留, 导致下次启动被自己挡住。
//
// [2026-11-18 修正] 上一版把 os.File 局部变量用 `_ = f` 丢弃 —— os.File 带 finalizer,
// 被 GC 回收时会 close(fd), 锁被提前释放, 单实例保护形同虚设。必须持有句柄引用。
//
// 锁文件按"互斥体名字"派生: 同名互斥、异名共存
// (以后同机跑多个交易所实例时, 各用不同的 mutexName 即可, 不必再改代码)。
//
// 与 Windows 版行为严格对齐: 拿不到锁 -> 打同样的日志 -> sleep 3s -> exit(2)。
// 互斥语义不可省: 双开会让两个实例各自 RestoreShadowPositions() 读同一份
// shadow_state.live.json 再互相覆写, 实测导致保证金显示翻倍(2 仓显示 4 仓)、
// 仓位互相覆盖、平仓记录对不上。

// lockFiles 持有已获取的锁文件句柄, 防止 GC 回收导致 fd 被关闭、锁被释放。
var lockFiles []*os.File

// lockPath 把互斥体名字转成合法文件名(去掉反斜杠等路径字符)。
func lockPath(name string) string {
	rep := strings.NewReplacer(`\`, "_", "/", "_", ":", "_", " ", "_")
	return filepath.Join(os.TempDir(), "quant-engine-"+rep.Replace(name)+".lock")
}

// acquireSingleInstance 与 Windows 版同签名: (句柄,true)=拿到锁; (0,false)=已有实例在跑。
func acquireSingleInstance(name string) (uintptr, bool) {
	f, err := os.OpenFile(lockPath(name), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		// 宁可放行也不因锁自身故障拒绝启动(与 Windows 版一致)
		log.Printf("[单实例] 打开锁文件失败(%v), 跳过互斥", err)
		return 0, true
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return 0, false
	}
	lockFiles = append(lockFiles, f)
	return f.Fd(), true
}

// ensureSingleInstance 已有实例则打日志并退出(退出码 2), 供 main 首行调用。
func ensureSingleInstance(name string) {
	if _, ok := acquireSingleInstance(name); !ok {
		log.Printf("[单实例] 已有引擎在运行(锁 %s 被占用), 本实例退出 —— 双开会互写 shadow_state 造成保证金翻倍", lockPath(name))
		// 留 3 秒让用户看清提示
		time.Sleep(3 * time.Second)
		os.Exit(2)
	}
}
