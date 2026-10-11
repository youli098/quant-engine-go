package trade

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-engine/okx"
)

// ---------------------------------------------------------------------------
// [P0-B1] risk_state.json 原子写 + .bak 回退 + trades.db 同目录绝对路径
// ---------------------------------------------------------------------------

// TestRiskState_原子写与bak回退:
// 主文件损坏(半截 JSON)时 LoadRiskState 必须读 .bak 恢复, 不整表蒸发。
func TestRiskState_原子写与bak回退(t *testing.T) {
	dir := t.TempDir()
	db, err := NewTradeDB(filepath.Join(dir, "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := &Executor{
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{},
	}
	e.SetDB(db)

	// 第一次保存: 冷却15分钟
	e.mu.Lock()
	e.setCooldownLocked("AA-USDT-SWAP", 15*time.Minute)
	e.mu.Unlock()
	// 第二次保存: .bak 保留第一次的内容(含 AA)
	e.mu.Lock()
	e.setCooldownLocked("BB-USDT-SWAP", 5*time.Minute)
	e.mu.Unlock()

	path := filepath.Join(dir, e.riskStateFileName()) // [E组] 文件名带账户后缀
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("风险状态应写在 trades.db 同目录: %v", err)
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("每次保存前应留 .bak: %v", err)
	}
	// 主文件必须是完整合法 JSON(原子写)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var chk map[string]interface{}
	if json.Unmarshal(b, &chk) != nil {
		t.Fatalf("主文件应为完整 JSON(原子写), 实际 %q", string(b))
	}

	// 模拟"截断后被杀": 主文件写坏
	if err := os.WriteFile(path, []byte(`{"cooldowns":{"XX":1`), 0644); err != nil {
		t.Fatal(err)
	}

	// 新进程恢复: 解析失败 -> .bak 回退 -> AA 还在
	e2 := &Executor{
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{},
	}
	e2.SetDB(db)
	if _, ok := e2.cooldowns["AA-USDT-SWAP"]; !ok {
		t.Fatal("主文件损坏时必须从 .bak 恢复(冷却不应整表蒸发)")
	}
}

// TestRiskState_recordedKeys落盘重启不双记: 记账指纹必须随 risk_state.json 持久化。
func TestRiskState_recordedKeys落盘重启不双记(t *testing.T) {
	dir := t.TempDir()
	db, err := NewTradeDB(filepath.Join(dir, "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := &Executor{
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{},
	}
	e.SetDB(db)

	if e.markRecorded("KEY-1|test") {
		t.Fatal("首次登记应返回 false")
	}
	// 落盘(任何一次冷却写都会带上 recordedKeys)
	e.mu.Lock()
	e.setCooldownLocked("CC-USDT-SWAP", time.Minute)
	e.mu.Unlock()

	// "重启": 新实例从磁盘恢复后同指纹必须视为已记
	e2 := &Executor{
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{},
	}
	e2.SetDB(db)
	if !e2.markRecorded("KEY-1|test") {
		t.Fatal("重启后同指纹必须命中去重(recordedKeys 未持久化?)")
	}
}

// TestSetCooldownLocked_短冷却不覆盖长冷却 [P0-B2]:
// recordGhostClose 尾部的 5min 曾覆盖 setCooldownByPnl 的 15min/24h 连亏冷却(MAGIC 事故)。
func TestSetCooldownLocked_短冷却不覆盖长冷却(t *testing.T) {
	e := &Executor{
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{},
	}
	before := time.Now()
	e.mu.Lock()
	e.setCooldownLocked("MAGIC-USDT-SWAP", 15*time.Minute)
	e.setCooldownLocked("MAGIC-USDT-SWAP", 5*time.Minute) // 短冷却不得压过长冷却
	e.mu.Unlock()
	until := e.cooldowns["MAGIC-USDT-SWAP"]
	if until.Sub(before) < 14*time.Minute {
		t.Fatalf("冷却只应被延长不应被缩短, 实际 %v", until.Sub(before))
	}
	// 延长方向仍然生效
	e.mu.Lock()
	e.setCooldownLocked("MAGIC-USDT-SWAP", 24*time.Hour)
	e.mu.Unlock()
	if time.Until(e.cooldowns["MAGIC-USDT-SWAP"]) < 23*time.Hour {
		t.Fatal("更长的冷却必须生效")
	}
}

// TestSetBlacklistLocked_同款max语义
func TestSetBlacklistLocked_同款max语义(t *testing.T) {
	e := &Executor{
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{},
	}
	e.mu.Lock()
	e.setBlacklistLocked("BL-USDT-SWAP", 30*time.Minute)
	e.setBlacklistLocked("BL-USDT-SWAP", time.Minute)
	e.mu.Unlock()
	if time.Until(e.blacklist["BL-USDT-SWAP"]) < 29*time.Minute {
		t.Fatalf("黑名单也只应被延长, 实际 %v", time.Until(e.blacklist["BL-USDT-SWAP"]))
	}
}

// ---------------------------------------------------------------------------
// [P1-⑥] GetPendingProtectAlgos 半份列表 fail-closed
// ---------------------------------------------------------------------------

func TestParseProtectAlgoIDs_半份列表作废(t *testing.T) {
	ok := []map[string]interface{}{
		{"algoId": "a1"}, {"algoId": "a2"},
	}
	ids, good := parseProtectAlgoIDs(ok)
	if !good || len(ids) != 2 || ids[0] != "a1" || ids[1] != "a2" {
		t.Fatalf("完整列表应原样取 id: %v %v", ids, good)
	}
	// 任一条目缺 algoId = 半份列表 -> 整表作废
	half := []map[string]interface{}{{"algoId": "a1"}, {"algoId": nil}}
	if _, good := parseProtectAlgoIDs(half); good {
		t.Fatal("缺 algoId 的条目必须让整表按半份列表作废")
	}
	// 空表是合法结果(确实没有保护单)
	if ids, good := parseProtectAlgoIDs(nil); !good || len(ids) != 0 {
		t.Fatalf("空表应是合法空结果: %v %v", ids, good)
	}
}

// ---------------------------------------------------------------------------
// [P1-④] 平完没平完按张数算
// ---------------------------------------------------------------------------

func TestSumFillsContracts_按ordID累加无时间窗(t *testing.T) {
	now := int64(1_000_000_000_000)
	fills := []okx.Fill{
		{Symbol: "X-USDT-SWAP", Side: "sell", OrderID: "o1", Price: 1, Size: 3, Timestamp: now - 300000}, // 5分钟前的分段成交
		{Symbol: "X-USDT-SWAP", Side: "sell", OrderID: "o1", Price: 1, Size: 2, Timestamp: now - 5000},
		{Symbol: "X-USDT-SWAP", Side: "sell", OrderID: "o2", Price: 1, Size: 7, Timestamp: now - 1000}, // 别的单
		{Symbol: "Y-USDT-SWAP", Side: "sell", OrderID: "o1", Price: 1, Size: 5, Timestamp: now - 1000}, // 别的币
	}
	// 同 ordID 全行都是本单, 不设时间窗: 3+2=5
	if got := sumFillsContracts(fills, "o1", "X-USDT-SWAP", "sell", now); got != 5 {
		t.Fatalf("同 ordID 必须无时间窗全额累加, 实际 %v", got)
	}
	// 拿不到 ordID: 退回方向+15s窗口旧口径(o1 的5秒前成交2张 + o2 的7张 = 9)
	if got := sumFillsContracts(fills, "", "X-USDT-SWAP", "sell", now); got != 9 {
		t.Fatalf("兜底口径应只算15秒窗口内同向成交, 实际 %v", got)
	}
	// 反向成交不算
	if got := sumFillsContracts(fills, "", "X-USDT-SWAP", "buy", now); got != 0 {
		t.Fatalf("反向成交不应计入, 实际 %v", got)
	}
}
