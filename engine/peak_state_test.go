package engine

import (
	"encoding/json"
	"math"
	"os"
	"sync/atomic"
	"testing"

	"quant-engine/trade"
)

// ============================================================================
// [2026-11-20 P0] 峰值跨重启持久化
//
// 事故: peakEquity 只在内存, 每次重启被重置成当时权益。
//   实盘 11-19 峰值 $508.98 → 11-20 $434.43 (−14.7%), 回撤刹车(12%)一次没触发,
//   因为重启 10+ 次后系统认为只回撤 6%, 全程满仓开新单。
// ============================================================================

func TestPeakState_往返与原子写(t *testing.T) {
	t.Setenv("RISK_STATE_DIR", t.TempDir())
	t.Cleanup(func() { _ = os.Remove(peakStatePath()) })

	if _, _, ok := loadPeakState(); ok {
		t.Fatal("首次运行不该读到峰值")
	}
	savePeakState(508.98, 1795100000)
	pk, ra, ok := loadPeakState()
	if !ok || math.Abs(pk-508.98) > 1e-9 || ra != 1795100000 {
		t.Fatalf("往返失败 pk=%v ra=%v ok=%v", pk, ra, ok)
	}
	// 半截/脏文件不崩、视为无数据
	if err := os.WriteFile(peakStatePath(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := loadPeakState(); ok {
		t.Fatal("脏 JSON 应视为无数据")
	}
	// peak<=0 不落盘
	savePeakState(0, 1)
	if _, _, ok := loadPeakState(); ok {
		t.Fatal("peak<=0 不该写盘")
	}
}

// TestPeakState_重启不重置_回撤判定接上历史 —— 核心回归:
// 磁盘上有 peak=508.98, 新进程 restorePeak 后, 权益 434.43 必须被判成回撤 14.7% → 刹车。
func TestPeakState_重启不重置_回撤判定接上历史(t *testing.T) {
	t.Setenv("RISK_STATE_DIR", t.TempDir())
	t.Cleanup(func() { _ = os.Remove(peakStatePath()) })
	trade.SetObserveOnly(false)

	savePeakState(508.98, 1795100000)

	e := &Engine{}
	e.restorePeak()
	got := math.Float64frombits(atomic.LoadUint64(&e.peakEquity))
	if math.Abs(got-508.98) > 1e-9 {
		t.Fatalf("restorePeak 后 peak=%v, 期望 508.98", got)
	}

	// 回撤 14.7% > 12% → 必须刹车(0.5)
	if sc := ddBrakeScale(434.43, got); math.Abs(sc-0.5) > 1e-9 {
		t.Fatalf("回撤 14.7%% 应触发刹车 0.5, 实际 %v", sc)
	}
	// 对照: 旧行为(重启后 peak 被重置成当时权益 434.43) → 回撤 0% → 不刹车
	if sc := ddBrakeScale(434.43, 434.43); sc != 1.0 {
		t.Fatalf("峰值=当前权益时不该刹车, 实际 %v", sc)
	}
}

// TestPeakState_观察与实盘分文件 —— 实盘不能继承影子的高峰值(影子峰值实测 $2462)。
func TestPeakState_观察与实盘分文件(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RISK_STATE_DIR", dir)
	t.Cleanup(func() {
		_ = os.Remove(filepath_join(dir, "peak_state.live.json"))
		_ = os.Remove(filepath_join(dir, "peak_state.shadow.json"))
	})

	trade.SetObserveOnly(false)
	trade.SetObserveOnly(true)
	shadowPath := peakStatePath()
	trade.SetObserveOnly(false)
	livePath := peakStatePath()

	if livePath == shadowPath {
		t.Fatalf("观察与实盘必须分文件, 实际都是 %s", livePath)
	}
	if !containsStr(livePath, "peak_state.live.json") || !containsStr(shadowPath, "peak_state.shadow.json") {
		t.Fatalf("文件名不符: live=%s shadow=%s", livePath, shadowPath)
	}
}

func filepath_join(a, b string) string { return a + string(os.PathSeparator) + b }

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestPeakState_旧版本无文件_行为不变 —— 首次部署时不应改变任何现有逻辑。
func TestPeakState_旧版本无文件_行为不变(t *testing.T) {
	t.Setenv("RISK_STATE_DIR", t.TempDir())
	t.Cleanup(func() { _ = os.Remove(peakStatePath()) })

	e := &Engine{}
	e.restorePeak() // 无文件 → 什么都不做
	if got := math.Float64frombits(atomic.LoadUint64(&e.peakEquity)); got != 0 {
		t.Fatalf("无文件时 peak 应保持 0, 实际 %v", got)
	}
	// peak=0 时 ddBrakeScale 必须返回 1(不刹车), 与改造前一致
	if sc := ddBrakeScale(434.43, 0); sc != 1.0 {
		t.Fatalf("peak=0 不该刹车, 实际 %v", sc)
	}
}

var _ = json.Marshal // 保持 import 使用
