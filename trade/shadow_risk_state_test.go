// 影子风险状态分流（2026-10-29）
//
// 背景: 2026-10-26 的 8b579d7 在 observeOnly 时直接从 saveRiskStateLocked 返回,
// 影子冷却/连亏只活内存 → 每次重启归零 → 刚平仓的币立刻重开(实测 MVLL 16 分钟、
// SAMSUNG 4 分钟即重开, 违反 reentryCooldownMin 的赢单 30 分钟再入冷却)。
// 修法: 按模式分流文件名, 影子写 shadow_risk.<acct>.json, 实盘写 risk_state.<acct>.json。
//
// 本文件把四个不变量逐条钉死:
//  1. 文件名按模式分流
//  2. 影子冷却跨"重启"(新建 executor + LoadRiskState)可恢复
//  3. 影子绝不写实盘文件(哨兵内容一字不变)
//  4. 实盘模式行为不变(仍写 risk_state)
package trade

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// newRiskTestExec 在隔离目录里建执行器(RISK_STATE_DIR 同 SHADOW_STATE_DIR 的用法)。
func newRiskTestExec(t *testing.T, dir string) *Executor {
	t.Helper()
	t.Setenv("RISK_STATE_DIR", dir)
	t.Cleanup(func() { SetObserveOnly(false) })
	return NewExecutor(nil, 4, 0.0005, 1, 2, 120, 120, 0.5)
}

// 1) 文件名分流: 观察模式 → shadow_risk.live.json; 实盘 → risk_state.live.json
func TestRiskStateFileNameSwitchesByMode(t *testing.T) {
	e := newRiskTestExec(t, t.TempDir())

	SetObserveOnly(false)
	if got := e.riskStateFileName(); got != "risk_state.live.json" {
		t.Fatalf("实盘模式文件名 = %q, 应为 risk_state.live.json", got)
	}
	SetObserveOnly(true)
	if got := e.riskStateFileName(); got != "shadow_risk.live.json" {
		t.Fatalf("观察模式文件名 = %q, 应为 shadow_risk.live.json", got)
	}
}

// 2) 影子冷却跨重启可恢复 —— 这是本次修复的核心目的
func TestShadowCooldownPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	SetObserveOnly(true)

	e1 := newRiskTestExec(t, dir)
	SetObserveOnly(true)
	// 赢单平仓 → reentryCooldownMin 给 30 分钟冷却, 内部末尾会落盘
	e1.setCooldownByPnl("AAA-USDT-SWAP", 0.01, "sell")

	shadowPath := filepath.Join(dir, "shadow_risk.live.json")
	if _, err := os.Stat(shadowPath); err != nil {
		t.Fatalf("影子冷却未落盘 %s: %v", shadowPath, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "risk_state.live.json")); err == nil {
		t.Fatal("观察模式下写入了实盘 risk_state.live.json —— 分流失效")
	}

	// 模拟重启: 新建执行器(内部 LoadRiskState) 读回影子冷却
	SetObserveOnly(true)
	e2 := NewExecutor(nil, 4, 0.0005, 1, 2, 120, 120, 0.5)
	e2.PrepareCooldownSnapshot()
	if !e2.IsCooldownFast("AAA-USDT-SWAP") {
		t.Fatal("重启后影子冷却丢失 —— 刚平仓的币会被立刻重开")
	}
	// 冷却必须仍然是"未过期"的(约 30 分钟)
	e2.mu.RLock()
	until, ok := e2.cooldowns["AAA-USDT-SWAP"]
	e2.mu.RUnlock()
	if !ok {
		t.Fatal("冷却表里没有该币")
	}
	if d := time.Until(until); d < 25*time.Minute || d > 31*time.Minute {
		t.Fatalf("冷却剩余 %.1f 分钟, 应约 30 分钟", d.Minutes())
	}
}

// 3) 影子绝不碰实盘文件: 预置哨兵内容, 影子保存后必须一字不变
func TestShadowDoesNotTouchRealRiskFile(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "risk_state.live.json")
	sentinel := []byte(`{"cooldowns":{"SENTINEL-USDT-SWAP":9999999999},"blacklist":{},"lossStreak":{},"recordedKeys":{}}`)
	if err := os.WriteFile(realPath, sentinel, 0644); err != nil {
		t.Fatal(err)
	}

	e := newRiskTestExec(t, dir)
	SetObserveOnly(true)
	e.setCooldownByPnl("BBB-USDT-SWAP", -0.01, "sell") // 亏单也走同一条落盘链

	got, err := os.ReadFile(realPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(sentinel) {
		t.Fatalf("实盘文件被影子改写:\n原: %s\n后: %s", sentinel, got)
	}
	if _, err := os.Stat(filepath.Join(dir, "shadow_risk.live.json")); err != nil {
		t.Fatal("影子文件未生成")
	}
}

// 4) 实盘模式行为不变: 仍写 risk_state, 且不产生影子文件
func TestLiveModeStillWritesRealRiskState(t *testing.T) {
	dir := t.TempDir()
	e := newRiskTestExec(t, dir)
	SetObserveOnly(false)
	e.setCooldownByPnl("CCC-USDT-SWAP", 0.02, "sell")

	if _, err := os.Stat(filepath.Join(dir, "risk_state.live.json")); err != nil {
		t.Fatalf("实盘模式未写 risk_state: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "shadow_risk.live.json")); err == nil {
		t.Fatal("实盘模式不该产生 shadow_risk 文件")
	}

	// 重启后实盘冷却照样恢复
	e2 := NewExecutor(nil, 4, 0.0005, 1, 2, 120, 120, 0.5)
	e2.PrepareCooldownSnapshot()
	if !e2.IsCooldownFast("CCC-USDT-SWAP") {
		t.Fatal("实盘冷却重启后丢失")
	}
}

// 5) 过期冷却不恢复(两边同一口径)
func TestExpiredShadowCooldownNotRestored(t *testing.T) {
	dir := t.TempDir()
	past := time.Now().Add(-time.Hour).Unix()
	body := `{"cooldowns":{"OLD-USDT-SWAP":` + strconv.FormatInt(past, 10) + `},"blacklist":{},"lossStreak":{"OLD-USDT-SWAP":2}}`
	if err := os.WriteFile(filepath.Join(dir, "shadow_risk.live.json"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	_ = newRiskTestExec(t, dir) // 只为设置 RISK_STATE_DIR
	SetObserveOnly(true)
	e2 := NewExecutor(nil, 4, 0.0005, 1, 2, 120, 120, 0.5)
	e2.PrepareCooldownSnapshot()
	if e2.IsCooldownFast("OLD-USDT-SWAP") {
		t.Fatal("过期冷却不应恢复")
	}
}
