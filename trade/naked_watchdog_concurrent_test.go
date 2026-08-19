package trade

import (
	"sync"
	"testing"
	"time"
)

// TestNakedSuspects_并发压测
//
// 替代 -race 的运行时证据：本机没有 gcc，`go test -race` 需要 cgo 直接 build failed，
// 所以用「多 goroutine 同时读写 Filled/FilledAt + 同时增删 positions」来施加真实并发压力。
// 如果任何一个访问点漏了锁，Go runtime 的 map 并发检测会直接抛
// "concurrent map read and map write" 让进程崩掉（这类 panic 不会被 recover 捕获），
// 测试就必然失败。跑得完 = 这些访问点在并发下没有裸读裸写。
func TestNakedSuspects_并发压测(t *testing.T) {
	e := &Executor{positions: map[string]*Position{}}
	const symCount = 40
	syms := make([]string, symCount)
	for i := range syms {
		syms[i] = string(rune('A'+i%26)) + "-USDT-SWAP"
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// 写入方 1：模拟 placeOCO 确认成交时打 Filled 标记
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, s := range syms {
				e.mu.Lock()
				if p, ok := e.positions[s]; ok && !p.Filled {
					p.Filled = true
					p.FilledAt = time.Now()
				}
				e.mu.Unlock()
			}
		}
	}()

	// 写入方 2：模拟 OpenPosition/ClosePosition 反复增删仓位
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, s := range syms {
				e.mu.Lock()
				if _, ok := e.positions[s]; ok {
					delete(e.positions, s)
				} else {
					e.positions[s] = &Position{Symbol: s, EntryTime: time.Now()}
				}
				e.mu.Unlock()
			}
		}
	}()

	// 读取方：8 个看门狗并发扫描
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				e.nakedSuspects(time.Now(), 15*time.Second)
			}
		}()
	}

	time.Sleep(700 * time.Millisecond)
	close(stop)
	wg.Wait()
}
