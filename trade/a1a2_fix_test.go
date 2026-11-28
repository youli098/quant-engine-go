package trade

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// [2026-11-29 A2] coinDayLoss / recentCloses 跨重启持久化
// ---------------------------------------------------------------------------

// mkExecIn 在指定目录构造最小 Executor(带 DB, riskStatePath 依赖 DB 目录)
func mkExecIn(t *testing.T, dir string) *Executor {
	t.Helper()
	db, err := NewTradeDB(filepath.Join(dir, "trades.db"))
	if err != nil {
		t.Fatalf("NewTradeDB: %v", err)
	}
	e := &Executor{
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{},
		recentCloses: map[string]int64{}, coinDayLoss: map[string]float64{},
	}
	e.SetDB(db)
	// Windows: 不关句柄 t.TempDir 的 RemoveAll 会 unlinkat 失败(WinError 32)
	t.Cleanup(func() { db.Close() })
	return e
}

func todayCST() string { return time.Now().In(execCST).Format("2006-01-02") }

// TestA2_落盘字段存在 两个新字段必须真的写进 risk_state 文件(不是只加结构体)。
func TestA2_落盘字段存在(t *testing.T) {
	dir := t.TempDir()
	e := mkExecIn(t, dir)
	e.mu.Lock()
	e.coinDayLoss["AAA-USDT-SWAP"] = 12.5
	e.coinDayLossDay = todayCST()
	e.saveRiskStateLocked()
	e.mu.Unlock()
	e.recentClosesMu.Lock()
	e.recentCloses["BBB-USDT-SWAP"] = time.Now().Unix()
	e.recentClosesMu.Unlock()
	e.mu.Lock()
	e.saveRiskStateLocked()
	e.mu.Unlock()

	b, err := os.ReadFile(e.riskStatePath())
	if err != nil {
		t.Fatalf("读 risk_state: %v", err)
	}
	var got map[string]interface{}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("解析: %v", err)
	}
	cd, ok := got["coinDayLoss"].(map[string]interface{})
	if !ok {
		t.Fatalf("缺少 coinDayLoss 字段, 实际键=%v", keysOf(got))
	}
	if v, _ := cd["AAA-USDT-SWAP"].(float64); v != 12.5 {
		t.Fatalf("coinDayLoss[AAA] = %v, want 12.5", cd["AAA-USDT-SWAP"])
	}
	if got["coinDayLossDay"] != todayCST() {
		t.Fatalf("coinDayLossDay = %v, want %v", got["coinDayLossDay"], todayCST())
	}
	rc, ok := got["recentCloses"].(map[string]interface{})
	if !ok {
		t.Fatalf("缺少 recentCloses 字段")
	}
	if _, has := rc["BBB-USDT-SWAP"]; !has {
		t.Fatalf("recentCloses 缺 BBB")
	}
}

func keysOf(m map[string]interface{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestA2_跨重启恢复 重启后 CoinDayLossU / ghostImportBlocked 必须仍然生效。
func TestA2_跨重启恢复(t *testing.T) {
	dir := t.TempDir()
	e := mkExecIn(t, dir)
	e.mu.Lock()
	e.coinDayLoss["AAA-USDT-SWAP"] = 20.0
	e.coinDayLossDay = todayCST()
	e.saveRiskStateLocked()
	e.mu.Unlock()
	e.recentClosesMu.Lock()
	e.recentCloses["BBB-USDT-SWAP"] = time.Now().Unix()
	e.recentClosesMu.Unlock()
	e.mu.Lock()
	e.saveRiskStateLocked()
	e.mu.Unlock()

	// 模拟重启: 同目录新实例
	e2 := mkExecIn(t, dir)
	e2.LoadRiskState()

	if got := e2.CoinDayLossU()["AAA-USDT-SWAP"]; got != 20.0 {
		t.Fatalf("重启后 CoinDayLossU[AAA] = %v, want 20.0 (日内亏损闸失效)", got)
	}
	if !e2.ghostImportBlocked("BBB-USDT-SWAP") {
		t.Fatalf("重启后 ghostImportBlocked(BBB) = false, want true (幽灵仓防重导窗口失效)")
	}
}

// TestA2_跨日自动失效 恢复的是昨天 → CoinDayLossU 必须返回空表(不能在次日继续拦单)。
func TestA2_跨日自动失效(t *testing.T) {
	dir := t.TempDir()
	e := mkExecIn(t, dir)
	e.mu.Lock()
	e.coinDayLoss["AAA-USDT-SWAP"] = 99.0
	e.coinDayLossDay = time.Now().In(execCST).AddDate(0, 0, -1).Format("2006-01-02")
	e.saveRiskStateLocked()
	e.mu.Unlock()

	e2 := mkExecIn(t, dir)
	e2.LoadRiskState()
	if got := e2.CoinDayLossU(); len(got) != 0 {
		t.Fatalf("跨日应返回空表, 实际 %v", got)
	}
}

// TestA2_时钟漂移过滤 未来时间戳 / 超 24h 的时间戳都不得恢复。
func TestA2_时钟漂移过滤(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().Unix()
	e := mkExecIn(t, dir)
	e.recentClosesMu.Lock()
	e.recentCloses["FUT-USDT-SWAP"] = now + 3600        // 未来 1h(时钟漂移)
	e.recentCloses["OLD-USDT-SWAP"] = now - 25*3600     // 25h 前
	e.recentCloses["OK-USDT-SWAP"] = now - 60           // 1 分钟前, 应保留
	e.recentClosesMu.Unlock()
	e.mu.Lock()
	e.saveRiskStateLocked()
	e.mu.Unlock()

	e2 := mkExecIn(t, dir)
	e2.LoadRiskState()
	if e2.ghostImportBlocked("FUT-USDT-SWAP") {
		t.Fatalf("未来时间戳不应恢复")
	}
	if e2.ghostImportBlocked("OLD-USDT-SWAP") {
		t.Fatalf("25h 前的时间戳不应恢复")
	}
	if !e2.ghostImportBlocked("OK-USDT-SWAP") {
		t.Fatalf("1 分钟前的时间戳应恢复")
	}
}

// TestA2_旧文件向后兼容 没有新字段的旧 risk_state.json 加载不得 panic。
func TestA2_旧文件向后兼容(t *testing.T) {
	dir := t.TempDir()
	e := mkExecIn(t, dir)
	old := `{"cooldowns":{"X-USDT-SWAP":` +
		itoa(time.Now().Add(10*time.Minute).Unix()) + `},"blacklist":{},"lossStreak":{},"recordedKeys":{},"savedAt":1}`
	if err := os.WriteFile(e.riskStatePath(), []byte(old), 0o644); err != nil {
		t.Fatalf("写旧文件: %v", err)
	}
	e2 := mkExecIn(t, dir)
	e2.LoadRiskState() // 不得 panic
	if len(e2.cooldowns) != 1 {
		t.Fatalf("旧字段应正常恢复, cooldowns=%d", len(e2.cooldowns))
	}
	if len(e2.CoinDayLossU()) != 0 {
		t.Fatalf("旧文件无 coinDayLoss, 应为空")
	}
}

func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}

// ---------------------------------------------------------------------------
// [2026-11-29 A1] 首轮防抖 4 秒复核
// ---------------------------------------------------------------------------

// TestA1_复核延迟契约 钉住 4 秒(改大=记账仍慢; 改太小=两次采样可能撞同一瞬间的抖).
func TestA1_复核延迟契约(t *testing.T) {
	if followupSyncDelay != 4*time.Second {
		t.Fatalf("followupSyncDelay = %v, want 4s", followupSyncDelay)
	}
}

// TestA1_槽位CAS合并 同一轮里多个币命中防抖只能派发一次; 释放后可再次派发。
func TestA1_槽位CAS合并(t *testing.T) {
	e := &Executor{}
	if !e.tryTakeFollowupSlot() {
		t.Fatal("首次应拿到槽位")
	}
	if e.tryTakeFollowupSlot() {
		t.Fatal("第二次应拿不到(合并重复派发)")
	}
	e.releaseFollowupSlot()
	if !e.tryTakeFollowupSlot() {
		t.Fatal("释放后应能再拿")
	}
	e.releaseFollowupSlot()
}

// TestA1_异步执行并释放槽位 复核轮必须真的异步跑起来(即便 SyncFromOKX panic 也要释放槽位)。
func TestA1_异步执行并释放槽位(t *testing.T) {
	old := followupSyncDelay
	followupSyncDelay = time.Millisecond
	defer func() { followupSyncDelay = old }()

	e := &Executor{} // 故意不设 client: SyncFromOKX 会 panic, 由复核轮 defer recover 兜住
	e.scheduleFollowupSync(2)
	if atomic.LoadInt32(&e.syncFollowBusy) != 1 {
		t.Fatal("派发后槽位应被占用")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt32(&e.syncFollowBusy) == 0 {
			return // 槽位已释放 = 复核轮跑完(含 recover)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("槽位未释放: 复核轮没跑或 panic 未被 recover(后续防抖将永不派发)")
}