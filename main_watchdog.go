package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// [2026-10-01 P0-3] 硬编码路径改 env 配置(原 16-17 行写死两台机器的绝对路径,
// 换机器/挪目录即静默失效)。两个变量都带默认值(=原硬编码路径, 行为不变), 可用 env 覆盖:
//
//	QUANT_WATCHDOG_PY  看门狗脚本路径   默认 <项目目录>/proxy-watchdog/proxy_watchdog.py (2026-10-01 随项目内迁)
//	QUANT_PYTHONW      pythonw 解释器  默认 D:\python3.13.7\pythonw.exe (隐藏运行)
//
// 找不到一律 logWarn 说明原因和所查路径, 不再静默跳过/静默回退。
const (
	defaultWatchdogScript = `C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/proxy-watchdog/proxy_watchdog.py`
	defaultPythonw        = `D:\python3.13.7\pythonw.exe`
)

// watchdogScriptPath 看门狗脚本路径: QUANT_WATCHDOG_PY 优先, 缺省用默认值。
func watchdogScriptPath() string {
	if p := os.Getenv("QUANT_WATCHDOG_PY"); p != "" {
		return p
	}
	return defaultWatchdogScript
}

// pythonwPath pythonw 解释器: QUANT_PYTHONW 优先, 缺省用默认值。
func pythonwPath() string {
	if p := os.Getenv("QUANT_PYTHONW"); p != "" {
		return p
	}
	return defaultPythonw
}

// startProxyWatchdog [2026-09-29] 引擎启动时拉起代理看门狗(节点抖动自动换稳节点)。
//
//	设计: 引擎怎么启动(双击exe/bat)都自动带上它 —— 看门狗自带单实例锁,
//	已在跑则新拉的实例秒退, 引擎重启无重复。看门狗检测到引擎进程消失后自毁,
//	与引擎同生命周期。失败只记日志, 绝不阻塞引擎启动(看门狗是锦上添花, 不是依赖)。
func startProxyWatchdog() {
	script := watchdogScriptPath()
	py := pythonwPath() // [2026-09-29] 隐藏运行: 日志经 /api/watchdog/log 并入引擎日志流, 不开独立窗口
	if _, err := os.Stat(py); err != nil {
		logWarn("watchdog", "[看门狗] QUANT_PYTHONW=%s 不可用(%v), 回退 PATH 上的 pythonw", py, err)
		py = "pythonw"
	}
	if _, err := os.Stat(script); err != nil {
		logWarn("watchdog", "[看门狗] 脚本不存在(QUANT_WATCHDOG_PY=%s), 跳过拉起: %v", script, err)
		return
	}
	cmd := exec.Command(py, script)
	cmd.Dir = filepath.Dir(script) // [2026-10-01] 工作目录跟脚本走, 不再写死
	if err := cmd.Start(); err != nil {
		logWarn("watchdog", "[看门狗] 拉起失败(不影响引擎): %v", err)
		return
	}
	go func() { _ = cmd.Process.Release() }()
	logInfo("watchdog", "[看门狗] 已拉起 PID=%d (已有实例则其单实例锁自动退出)", cmd.Process.Pid)
}

// watchdogHeartbeat [2026-09-29] 看门狗的看门狗: 每60s看心跳文件(wd.hb), >2分钟不跳=看门狗已死 → 补拉。
// 补拉由单实例锁去重; 10分钟内最多补拉一次防风暴; 引擎退出则本协程随之终止(生命周期不变)。
// [2026-10-01] wd.hb 位置跟看门狗脚本目录走(同 QUANT_WATCHDOG_PY), 不再写死。
func watchdogHeartbeat() {
	lastSpawn := time.Time{}
	for range time.Tick(60 * time.Second) {
		hb := filepath.Join(filepath.Dir(watchdogScriptPath()), "wd.hb")
		fi, err := os.Stat(hb)
		alive := err == nil && time.Since(fi.ModTime()) < 2*time.Minute
		if alive || time.Since(lastSpawn) < 10*time.Minute {
			continue
		}
		lastSpawn = time.Now()
		logWarn("watchdog", "[看门狗] 心跳缺失(>2分钟, %s), 补拉看门狗", hb)
		startProxyWatchdog()
	}
}
