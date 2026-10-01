package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

// [2026-10-01 P0-3 关停竞态] 全局 stop 位: Stop() 经 SetStopping() 置位 / Start() 清零。
// 契约: SetStopping() ⟹ IsStopping()==true (IsStopping 为既有方法, 语义 !running,
// 见 engine_types.go P1-3; SetStopping 同步清 running 保证两者不矛盾)。
func TestGlobalStopBit(t *testing.T) {
	e := &Engine{running: true}
	atomic.StoreInt32(&_stopping, 0) // 全局位: 从已知状态开始, 不受同包其他测试影响
	defer atomic.StoreInt32(&_stopping, 0)

	if e.IsStopping() {
		t.Fatal("running 引擎不应 IsStopping")
	}
	if e.Stopping() {
		t.Fatal("初始全局 stop 位应为 0")
	}

	e.SetStopping()
	if !e.IsStopping() {
		t.Fatal("SetStopping 后 IsStopping 应为 true")
	}
	if !e.Stopping() {
		t.Fatal("SetStopping 后全局 stop 位应为 1")
	}
	if e.running {
		t.Fatal("SetStopping 应同步清 running, 否则 IsStopping() 与 stop 位矛盾")
	}

	e.SetStopping() // 幂等
	if !e.IsStopping() || !e.Stopping() {
		t.Fatal("重复 SetStopping 应保持停止状态")
	}

	// Start() 清零语义(engine_core.go Start 开头)
	atomic.StoreInt32(&_stopping, 0)
	e.running = true
	if e.IsStopping() || e.Stopping() {
		t.Fatal("Start(清 stop 位+running=true) 后不应再是停止状态")
	}
}

// [2026-10-01 P0-3] WaitOpenPipeline: 开仓流水线收敛等待(空闲立即真/在途等超时假/结束真)。
func TestWaitOpenPipeline(t *testing.T) {
	e := &Engine{}
	atomic.StoreInt32(&_stopping, 0)
	defer atomic.StoreInt32(&_stopping, 0)
	defer atomic.StoreInt32(&e._scanning, 0)

	if !e.WaitOpenPipeline(200 * time.Millisecond) {
		t.Fatal("空闲(_scanning=0)应立即收敛")
	}

	atomic.StoreInt32(&e._scanning, 1) // 模拟 scanCycle 在途
	start := time.Now()
	if e.WaitOpenPipeline(300 * time.Millisecond) {
		t.Fatal("开仓流水线在途时不应报告收敛")
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("应等到超时才返回, 实际只等了 %v", elapsed)
	}

	atomic.StoreInt32(&e._scanning, 0) // 流水线收敛
	if !e.WaitOpenPipeline(200 * time.Millisecond) {
		t.Fatal("流水线收敛后应返回 true")
	}
}
