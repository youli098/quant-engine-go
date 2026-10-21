package trade

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// pos_stops.json — 开仓止损止盈原值持久化 [2026-10-11]。
//
// 动机(10-11 实证): 带仓重启且保护单缺失时, 补挂用 Position.StopLoss/TakeProfit,
// 而重启后记录由 SyncFromOKX 新建, SL/TP 来自默认 2%/3% —— TIA 被 2% 假止损打掉
// (-3.82U), MAGIC 差 0.09% 被 3% 假止盈收走(大鱼变小鱼)。
//
// 方案: OCO 成功落地时把真实触发价落盘(与 risk_state.json 同目录、同 .bak/.tmp/rename
// 原子写, 防 CWD 漂移与半截文件); 同步导入/启动补挂时按开仓时刻匹配读回, 差 >30min
// 视为串仓不认(退回默认值), 防旧记录套到新仓头上。

const posStopsFile = "pos_stops.json"

// posStopsMaxSkewSec 记录与开仓时刻的最大偏差(秒): OCO 挂单在成交后数秒内发生。
const posStopsMaxSkewSec = 1800

type stopsRec struct {
	SL float64 `json:"sl"`
	TP float64 `json:"tp"`
	Ts int64   `json:"ts"` // 落盘时刻(≈OCO 挂出时刻)
}

var posStopsMu sync.Mutex

// posStopsPath 与 riskStatePath 同规矩: 优先 trades.db 同目录, 次 exe 目录, 兜底相对名。
// [2026-10-11 E组] 文件名带账户后缀(demo/live): 两个账户共用一份 = 切账户后
// 旧账户的止损原值串到新账户的恢复仓头上(按开仓时刻匹配也挡不住同币秒级重开)。
func (e *Executor) posStopsPath() string {
	name := "pos_stops." + e.accountTag() + ".json"
	if e.db != nil {
		if p := e.db.Path(); p != "" {
			return filepath.Join(filepath.Dir(p), name)
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return filepath.Join(filepath.Dir(exe), name)
	}
	return name
}

// SavePosStops OCO 成功落地时记录真实触发价(同币覆盖旧记录)。
func (e *Executor) SavePosStops(symbol string, sl, tp float64) {
	if e == nil || symbol == "" || sl <= 0 {
		return
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	m := e.loadPosStopsLocked()
	m[symbol] = stopsRec{SL: sl, TP: tp, Ts: time.Now().Unix()}
	e.savePosStopsLocked(m)
}

// LoadPosStopsAt 按开仓时刻读回原止损止盈。
// filledAt 与记录时刻差 >30min 视为串仓(同币旧记录), 返回 false 由调用方走默认值。
// [P2-① 修复] filledAt 零值(开仓时刻未知)不再整体旁路串仓防线:
//   旧实现在 filledAt.IsZero() 时直接跳过偏差校验 → 任意陈旧同币记录(几天前的仓)
//   都能套到新仓头上 = 30min 串仓防线整体失效。新行为: 零值降级为保守校验 ——
//   仅认【记录落盘时刻距今 ≤30min】的记录(OCO 挂单落盘≈开仓时刻, 新记录才可能是
//   这个仓的), 超期一律拒绝走默认值; 并 logWarn 留痕。
//   (调用方在 trade/executor.go 与 engine/, 本路禁改, 零值告警在此函数内发出。)
func (e *Executor) LoadPosStopsAt(symbol string, filledAt time.Time) (float64, float64, bool) {
	if e == nil || symbol == "" {
		return 0, 0, false
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	r, ok := e.loadPosStopsLocked()[symbol]
	if !ok || r.SL <= 0 {
		return 0, 0, false
	}
	if filledAt.IsZero() {
		logWarn("executor", "[止损原值] %s filledAt零值(开仓时刻未知), 降级保守校验: 仅认落盘距今≤%dmin的记录(ts=%d)",
			symbol, posStopsMaxSkewSec/60, r.Ts)
		if math.Abs(float64(r.Ts-time.Now().Unix())) > posStopsMaxSkewSec {
			logWarn("executor", "[止损原值] %s 记录落盘距今超%dmin且开仓时刻未知, 按串仓拒绝(走默认值)", symbol, posStopsMaxSkewSec/60)
			return 0, 0, false
		}
		return r.SL, r.TP, true
	}
	if math.Abs(float64(r.Ts-filledAt.Unix())) > posStopsMaxSkewSec {
		return 0, 0, false
	}
	return r.SL, r.TP, true
}

// ClearPosStops 仓位终结(正常平仓/强平/幽灵清理)后清除, 防旧记录套新仓。
func (e *Executor) ClearPosStops(symbol string) {
	if e == nil || symbol == "" {
		return
	}
	posStopsMu.Lock()
	defer posStopsMu.Unlock()
	m := e.loadPosStopsLocked()
	if _, ok := m[symbol]; !ok {
		return
	}
	delete(m, symbol)
	e.savePosStopsLocked(m)
}

func (e *Executor) loadPosStopsLocked() map[string]stopsRec {
	m := map[string]stopsRec{}
	b, err := os.ReadFile(e.posStopsPath())
	if err != nil {
		return m
	}
	var file struct {
		Stops map[string]stopsRec `json:"stops"`
	}
	if json.Unmarshal(b, &file) == nil && file.Stops != nil {
		m = file.Stops
	}
	return m
}

// savePosStopsLocked 原子写(.bak→.tmp→rename), 与 saveRiskStateLocked 同款。
func (e *Executor) savePosStopsLocked(m map[string]stopsRec) {
	b, err := json.Marshal(struct {
		Stops map[string]stopsRec `json:"stops"`
	}{Stops: m})
	if err != nil {
		logWarn("executor", "[止损原值] 序列化失败, 保留旧文件: %v", err)
		return
	}
	path := e.posStopsPath()
	if old, rerr := os.ReadFile(path); rerr == nil {
		_ = os.WriteFile(path+".bak", old, 0644)
	}
	tmp := path + ".tmp"
	if werr := os.WriteFile(tmp, b, 0644); werr != nil {
		logWarn("executor", "[止损原值] 写临时文件失败, 保留旧文件: %v", werr)
		return
	}
	if rerr := os.Rename(tmp, path); rerr != nil {
		logWarn("executor", "[止损原值] 原子替换失败, 保留旧文件: %v", rerr)
	}
}
