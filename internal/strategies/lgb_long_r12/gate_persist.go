// gate_persist.go — lgb_long_r12 滚动分位门状态持久化
// [2026-09-27 P0] perCoinGate 原为纯内存 sync.Map, 每次引擎重启清零 →
//   门永远开不了(gateWindowBars 样本攒不齐) → 做多 0 信号。
//   落盘后跨重启累计, 配合 gateWindowBars=500(~3.5h) 开门。
package lgb_long_r12

import (
	"encoding/gob"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type gateCoinDump struct {
	Buf  []float64
	Next int
}

type gateDump struct {
	SavedAt int64
	Coins   map[string]gateCoinDump
}

var _gateSaveMu sync.Mutex // 防止并发 Save 互踩 tmp 文件

func gatePath() string {
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return filepath.Join(wd, "gate_r12.gob")
	}
	return filepath.Join(filepath.Dir(exe), "gate_r12.gob")
}

// SaveGates 落盘全部币种的门缓冲
func (s *Strategy) SaveGates() {
	_gateSaveMu.Lock()
	defer _gateSaveMu.Unlock()
	dump := gateDump{SavedAt: time.Now().Unix(), Coins: make(map[string]gateCoinDump, 64)}
	s.gates.Range(func(key, value interface{}) bool {
		sym, ok := key.(string)
		if !ok {
			return true
		}
		gate, ok := value.(*perCoinGate)
		if !ok {
			return true
		}
		gate.mu.Lock()
		buf := make([]float64, len(gate.buf))
		copy(buf, gate.buf)
		next := gate.next
		gate.mu.Unlock()
		dump.Coins[sym] = gateCoinDump{Buf: buf, Next: next}
		return true
	})
	if len(dump.Coins) == 0 {
		return
	}
	path := gatePath()
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	if err := gob.NewEncoder(f).Encode(dump); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	f.Close()
	os.Rename(tmp, path)
}

// LoadGates 从磁盘恢复门缓冲; 返回恢复的币种数
func (s *Strategy) LoadGates() int {
	f, err := os.Open(gatePath())
	if err != nil {
		return 0
	}
	defer f.Close()
	var dump gateDump
	if err := gob.NewDecoder(f).Decode(&dump); err != nil {
		log.Printf("[r12门] 解码失败(忽略): %v", err)
		return 0
	}
	n := 0
	for sym, cd := range dump.Coins {
		buf := make([]float64, len(cd.Buf))
		copy(buf, cd.Buf)
		s.gates.Store(sym, &perCoinGate{buf: buf, next: cd.Next})
		n++
	}
	if n > 0 {
		log.Printf("[r12门] 恢复 %d 币种门历史 (保存于 %v)", n,
			time.Unix(dump.SavedAt, 0).Format("01-02 15:04:05"))
	}
	return n
}

// GateWarmupProgress 返回 (总币种, 已满 gateWindowBars 的币种)
func (s *Strategy) GateWarmupProgress() (total, filled int) {
	s.gates.Range(func(_, value interface{}) bool {
		total++
		gate, ok := value.(*perCoinGate)
		if !ok {
			return true
		}
		gate.mu.Lock()
		if len(gate.buf) >= gateWindowBars {
			filled++
		}
		gate.mu.Unlock()
		return true
	})
	return
}

// startGatePersist 周期落盘 + 预热进度日志 (由 New 调用)
func (s *Strategy) startGatePersist() {
	go func() {
		t := time.NewTicker(3 * time.Minute)
		defer t.Stop()
		for range t.C {
			s.SaveGates()
			total, filled := s.GateWarmupProgress()
			if total > 0 && filled < total {
				log.Printf("[r12门] 滚动门样本进度: %d/%d 币种已满 %d 样本 (滚动门休眠中——做多走固定下限%.2f, 不等此门; 样本仅供将来启用滚动门)",
					filled, total, gateWindowBars, minScoreFloor)
			}
		}
	}()
}
