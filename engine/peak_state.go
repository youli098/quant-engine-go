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

// [2026-11-25] 峰值连续衰减 —— 取代原来的「每 7 天硬清空」。
//
// 背景(3 年回测实测):
//   硬清空: 慢跌完全不受保护 —— 8 天从 500 阴跌到 400, 第 8 天峰值被重设成 400,
//           刹车从未触发; 实盘口径 MDD -46.0%。
//   永不重置: 长期回撤后把仓位永久锁在半仓 —— 实测最长连续 268 天。
//   连续衰减: 峰值每天按 rate 衰减, 回撤越久门槛越低。8%/+2%/天 实测:
//           全期 MDD -39.4%, 最长连续半仓 17 天, 期末与现役持平(差异 t=1.7 不显著)。
//
// 语义: resetAt 从「硬清空时刻」变为「衰减起算点」(每次更新写入)。
// 跨重启: 用 (now - resetAt) 补算停机期间的衰减, 与在线逐日衰减等价。

// decayPeak 把峰值按经过的天数做指数衰减。ratePerDay<=0 或 elapsedSec<=0 表示不衰减。
func decayPeak(peak float64, elapsedSec int64, ratePerDay float64) float64 {
	if peak <= 0 {
		return 0
	}
	if ratePerDay <= 0 || elapsedSec <= 0 {
		return peak
	}
	if ratePerDay >= 1 {
		return 0
	}
	return peak * math.Pow(1.0-ratePerDay, float64(elapsedSec)/86400.0)
}

// updatePeak 计算新的有效峰值: 旧峰值先按经过时间衰减, 再与当前权益取大。
// lastSaved<=0 表示首次运行(无历史档) → 直接取当前权益。
func updatePeak(peakOld float64, lastSaved int64, currentEq float64, now int64, ratePerDay float64) float64 {
	if peakOld <= 0 || lastSaved <= 0 {
		return currentEq
	}
	p := decayPeak(peakOld, now-lastSaved, ratePerDay)
	if currentEq > p {
		return currentEq
	}
	return p
}

var peakPersist struct {
	mu  sync.Mutex
	val float64
	at  int64
}

// maybePersistPeak 节流落盘: 相对变化 >0.1% 或距上次超过 10 分钟才写。
// 衰减让峰值每 10 秒都在变, 不节流会把磁盘写爆。
func maybePersistPeak(peak float64, now int64) {
	if peak <= 0 {
		return
	}
	peakPersist.mu.Lock()
	if peakPersist.val > 0 &&
		math.Abs(peak-peakPersist.val) < 0.001*peakPersist.val &&
		now-peakPersist.at < 600 {
		peakPersist.mu.Unlock()
		return
	}
	peakPersist.val = peak
	peakPersist.at = now
	peakPersist.mu.Unlock()
	savePeakState(peak, now)
}

// BrakeDecayPerDay 读取峰值每日衰减率(0=不衰减, 即「永不重置」口径)。
func BrakeDecayPerDay() float64 {
	return envFloat("DD_BRAKE_DECAY_PER_DAY", 0.02)
}

// brakeStatusOf 用给定权益/峰值算刹车状态(纯函数)。
//
// applies=false 表示这套刹车不作用于该账本 —— 面板据此显示「不受约束」，
// 而不是拿另一本账的数字冒充（2026-11-25 用户报的 bug：切到影子视图仍显示
// 实盘的"刹车生效中 · 峰值$476 · 恢复线$438"，而影子权益是 $2500）。
func brakeStatusOf(currentEq, peak float64, applies bool) map[string]interface{} {
	bp := envFloat("DD_BRAKE_PCT", 12) / 100.0
	rate := BrakeDecayPerDay()
	line := peak * (1.0 - bp)
	on := applies && currentEq > 0 && line > 0 && currentEq < line
	days := 0.0
	if on && rate > 0 && rate < 1 && currentEq > 0 {
		// 解 currentEq >= peak*(1-rate)^d*(1-bp)
		//   → (1-rate)^d <= currentEq/(peak*(1-bp))
		//   → d >= ln(currentEq/(peak*(1-bp))) / ln(1-rate)   (两边都是负数, 相除得正)
		need := math.Log(currentEq/((1.0-bp)*peak)) / math.Log(1.0-rate)
		if need > 0 {
			days = need
		}
	}
	dd := 0.0
	if peak > 0 {
		dd = (currentEq/peak - 1.0) * 100.0
	}
	return map[string]interface{}{
		"on":            on,
		"applies":       applies,
		"peak":          peak,
		"recoveryLine":  line,
		"thresholdPct":  envFloat("DD_BRAKE_PCT", 12),
		"scale":         envFloat("DD_BRAKE_SCALE", 0.5),
		"decayPerDay":   rate,
		"drawdownPct":   dd,
		"daysToRelease": days,
	}
}

// BrakeStatus 实盘(或纯观察模式)的刹车状态。
// 语义与 ddBrakeScale 完全同源: 峰值(已衰减) × (1-DD_BRAKE_PCT)。
// daysToRelease: 在权益不变的前提下, 还需要多少天峰值衰减到恢复线以下(0=已解除/不衰减)。
func (e *Engine) BrakeStatus(currentEq float64) map[string]interface{} {
	peak := math.Float64frombits(atomic.LoadUint64(&e.peakEquity))
	if e.executor != nil {
		peak = e.executor.ShadowPeakOr(peak)
	}
	return brakeStatusOf(currentEq, peak, true)
}

// ShadowBrakeStatus 影子账本自己的刹车状态（面板影子视图专用）。
//
// applies 的语义 —— 影子开仓到底乘不乘这一份刹车:
//   - 纯观察模式(observeOnly=true): 主扫描的 ddBrakeScale 用的就是
//     影子权益 + ShadowPeakOr 返回的影子峰值 → 真的生效, applies=true
//   - 并行影子(live + SHADOW_PARALLEL): 开仓走 shadowSizeFor()，
//     只有 posx/riskPct/capX 三项，不含 brake → applies=false
//
// 前端据此显示「影子独立尺寸 · 不占用实盘刹车」，不再把实盘的峰值/恢复线
// 摆到影子视图里。
func (e *Engine) ShadowBrakeStatus(shadowEq float64) map[string]interface{} {
	var peak float64
	applies := trade.IsObserveOnly()
	if e.executor != nil {
		peak = e.executor.ShadowPeak()
	}
	st := brakeStatusOf(shadowEq, peak, applies)
	st["note"] = "影子账户"
	return st
}

// restorePeak 由 New() 调用: 把磁盘上的峰值装回内存。
// 首次运行/旧版本无文件 → 什么都不做, 第一次 syncBalance 会把 peak 设成当前权益。
func (e *Engine) restorePeak() {
	pk, ra, ok := loadPeakState()
	if !ok {
		return
	}
	atomic.StoreUint64(&e.peakEquity, math.Float64bits(pk))
	atomic.StoreInt64(&e.peakResetBits, ra)
	peakPersist.mu.Lock()
	peakPersist.val, peakPersist.at = pk, ra
	peakPersist.mu.Unlock()
	logInfo("engine-core", "[峰值] 恢复 peak=$%.2f (resetAt=%s), 当前回撤判定基准已接上历史 (衰减%.2f%%/天)",
		pk, time.Unix(ra, 0).Format("01-02 15:04"), BrakeDecayPerDay()*100)
}
