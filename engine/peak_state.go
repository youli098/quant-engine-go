package engine

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"quant-engine/trade"
)

// [2026-11-20 P0] peakEquity 跨重启持久化。
//
// 事故(实盘实测): peakEquity 只存在内存里, 每次重启归零重算。
//   11-19 13:01 实盘上线峰值 $508.98 → 11-20 12:00 权益 $434.43 (−14.7%),
//   回撤刹车 DD_BRAKE_PCT=12% 本应早触发, 实际日志里 11-20 一次都没有。
//   根因: 期间重启 10+ 次, 每次 peak 被重置成当时的权益(约 $462),
//   系统认为只回撤 6% → 不刹车 → 全程满仓继续开新单。
//
// 方案: peak + resetAt 落盘(peak_state.<live|shadow>.json, 与 risk_state 同路径规矩),
// 启动时 restorePeak 读回。只在【峰值创新高】或【7天窗口重置】时写盘
// (不是每次余额同步都写 —— syncBalance 每 10 秒跑一次)。
//
// 账户隔离: 观察模式与实盘分文件。否则实盘启动会继承影子的高峰值(实测影子峰值 $2462),
// 一上线就被判"回撤 82%"全仓减半。

const peakStateFileBase = "peak_state"

var peakFileMu sync.Mutex

type peakStateRec struct {
	Peak    float64 `json:"peak"`
	ResetAt int64   `json:"resetAt"`
	SavedAt int64   `json:"savedAt"`
}

func peakStatePath() string {
	name := peakStateFileBase + ".live.json"
	if trade.IsObserveOnly() {
		name = peakStateFileBase + ".shadow.json"
	}
	if d := os.Getenv("RISK_STATE_DIR"); d != "" { // 单测隔离, 与 riskStatePath 同款
		return filepath.Join(d, name)
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return filepath.Join(filepath.Dir(exe), name)
	}
	return name
}

// savePeakState 原子写(.tmp → rename), 防半截 JSON 让 Load 解析失败静默丢峰值。
func savePeakState(peak float64, resetAt int64) {
	if peak <= 0 {
		return
	}
	peakFileMu.Lock()
	defer peakFileMu.Unlock()
	b, err := json.Marshal(peakStateRec{Peak: peak, ResetAt: resetAt, SavedAt: time.Now().Unix()})
	if err != nil {
		return
	}
	path := peakStatePath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func loadPeakState() (peak float64, resetAt int64, ok bool) {
	b, err := os.ReadFile(peakStatePath())
	if err != nil {
		return 0, 0, false
	}
	var r peakStateRec
	if json.Unmarshal(b, &r) != nil || r.Peak <= 0 {
		return 0, 0, false
	}
	return r.Peak, r.ResetAt, true
}

// restorePeak 由 New() 调用: 把磁盘上的峰值装回内存。
// 首次运行/旧版本无文件 → 什么都不做, 第一次 syncBalance 会走 7 天重置分支
// 把 peak 设成当前权益 —— 与改造前行为逐位一致。
func (e *Engine) restorePeak() {
	pk, ra, ok := loadPeakState()
	if !ok {
		return
	}
	atomic.StoreUint64(&e.peakEquity, math.Float64bits(pk))
	atomic.StoreInt64(&e.peakResetBits, ra)
	logInfo("engine-core", "[峰值] 恢复 peak=$%.2f (resetAt=%s), 当前回撤判定基准已接上历史",
		pk, time.Unix(ra, 0).Format("01-02 15:04"))
}
