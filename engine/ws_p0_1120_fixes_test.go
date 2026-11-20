package engine

import (
	"sync"
	"testing"
)

// [2026-11-20 P0-2 回归钉] workerStopCh 并发关闭/重建不 panic:
// 原 select-default-close 在并发 Stop()/Stop+Start 交错下双 close panic 崩进程。
// 现 workerMu+workerStopClosed 标志单次关闭; startUpdateWorkers 先关旧再建新。
func TestWorkerStopChConcurrentClose(t *testing.T) {
	w := NewWSManager("")
	var wg sync.WaitGroup
	// 并发 Stop x 20: 双关 panic 会直接 fail 本测试进程
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Stop()
		}()
	}
	// 并发 worker 池重建 x 10 与 Stop 交错
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.startUpdateWorkers(1)
		}()
	}
	wg.Wait()
	// 收尾: 最终 Stop 不得 panic, 且幂等
	w.Stop()
	w.Stop()
}
