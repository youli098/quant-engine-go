package main

import (
	"log"
	"os"
	"os/exec"
	"time"
)

// startProxyWatchdog [2026-09-29] 引擎启动时拉起代理看门狗(节点抖动自动换稳节点)。
//
//	设计: 引擎怎么启动(双击exe/bat)都自动带上它 —— 看门狗自带单实例锁,
//	已在跑则新拉的实例秒退, 引擎重启无重复。看门狗检测到引擎进程消失后自毁,
//	与引擎同生命周期。失败只记日志, 绝不阻塞引擎启动(看门狗是锦上添花, 不是依赖)。
func startProxyWatchdog() {
	const script = `C:/Users/A/Desktop/text/proxy-watchdog/proxy_watchdog.py`
	py := `D:\python3.13.7\pythonw.exe` // [2026-09-29] 隐藏运行: 日志经 /api/watchdog/log 并入引擎日志流, 不开独立窗口
	if _, err := os.Stat(py); err != nil {
		py = "pythonw" // 回退 PATH
	}
	if _, err := os.Stat(script); err != nil {
		log.Printf("[看门狗] 脚本不存在, 跳过拉起: %s", script)
		return
	}
	cmd := exec.Command(py, script)
	cmd.Dir = `C:/Users/A/Desktop/text/proxy-watchdog`
	if err := cmd.Start(); err != nil {
		log.Printf("[看门狗] 拉起失败(不影响引擎): %v", err)
		return
	}
	go func() { _ = cmd.Process.Release() }()
	log.Printf("[看门狗] 已拉起 PID=%d (已有实例则其单实例锁自动退出)", cmd.Process.Pid)
}

// watchdogHeartbeat [2026-09-29] 看门狗的看门狗: 每60s看心跳文件(wd.hb), >2分钟不跳=看门狗已死 → 补拉。
// 补拉由单实例锁去重; 10分钟内最多补拉一次防风暴; 引擎退出则本协程随之终止(生命周期不变)。
func watchdogHeartbeat() {
	const hb = `C:/Users/A/Desktop/text/proxy-watchdog/wd.hb`
	lastSpawn := time.Time{}
	for range time.Tick(60 * time.Second) {
		fi, err := os.Stat(hb)
		alive := err == nil && time.Since(fi.ModTime()) < 2*time.Minute
		if alive || time.Since(lastSpawn) < 10*time.Minute {
			continue
		}
		lastSpawn = time.Now()
		log.Printf("[看门狗] 心跳缺失(>2分钟), 补拉看门狗")
		startProxyWatchdog()
	}
}
