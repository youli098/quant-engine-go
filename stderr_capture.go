package main

// stderr_capture.go — [2026-10-13 崩溃现场保全]
//
// Go 的 panic 与 runtime.fatal(concurrent map writes / out of memory 等)只打 stderr。
// 用户习惯双击 engine_new.exe 直接启动(不经过 bat), stderr 指向控制台 →
// 2026-10-13 10:52:41 引擎暴毙, panic 现场随窗口丢失, 死因无从查证。
//
// 对策: 进程启动第一毫秒(init)把 stderr 双层重定向到 exe 同目录 engine_crash.log:
//   ① syscall.SetStdHandle —— 操作系统句柄层, runtime 的 fatal write 走这里
//   ② os.Stderr 赋值 —— fmt/log 包层
// 并写一条启动心跳行, 区分"上次崩在这"与"正常退出"。
//
// 不影响正常日志: log.SetOutput(MultiWriter(stdout, engine.log)) 与 stderr 无关。
// 崩溃后文件末尾必然残留 panic 文本, 复发时一眼定罪。

import (
	"fmt"
	"os"
	"time"
)

func init() {
	captureStderr()
}

func captureStderr() {
	f, err := os.OpenFile(exeRelative("engine_crash.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return // 打不开就不重定向, 不许反而弄丢原有 stderr
	}
	setStderrHandle(f) // 操作系统句柄层(Windows 专属, 其他平台 no-op)
	os.Stderr = f
	fmt.Fprintf(f, "=== engine start %s pid=%d ===\n", time.Now().Format("2006-01-02 15:04:05"), os.Getpid())
}
