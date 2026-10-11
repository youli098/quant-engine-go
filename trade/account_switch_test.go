package trade

import (
	"testing"
	"time"

	"quant-engine/okx"
)

// account_switch_test.go — [2026-10-11 E组] demo↔live 账户切换的状态隔离:
//   切换时清空 per-symbol 状态; recordedKeys 指纹带账户前缀;
//   risk_state.json / pos_stops.json 文件名带 demo/live 后缀, 两账户互不可见。

func demoClient() *okx.Client {
	c := okx.NewClient("k", "s", "p", "")
	c.SetDemo(true)
	return c
}

func liveClient() *okx.Client {
	c := okx.NewClient("k", "s", "p", "")
	c.SetDemo(false)
	return c
}

// fillAllStates 把 E组列的 7 张状态表全部填上标记。
func fillAllStates(e *Executor) { // revive:disable-line
	e.mu.Lock()
	e.positions["X-USDT-SWAP"] = &Position{Symbol: "X-USDT-SWAP"}
	e.cooldowns["X-USDT-SWAP"] = time.Now().Add(time.Hour)
	e.blacklist["X-USDT-SWAP"] = time.Now().Add(time.Hour)
	e.lossStreak["X-USDT-SWAP"] = 3
	e.mu.Unlock()
	e.recentClosesMu.Lock()
	e.recentCloses["X-USDT-SWAP"] = time.Now().Unix()
	e.recentClosesMu.Unlock()
	e.makerFailMu.Lock()
	e.makerFailUntil["X-USDT-SWAP"] = time.Now().Add(time.Hour)
	e.makerFailMu.Unlock()
	e.recordedKeysMu.Lock()
	e.recordedKeys["live|X"] = time.Now().UnixNano()
	e.recordedKeysMu.Unlock()
}

func assertAllStatesEmpty(t *testing.T, e *Executor) {
	t.Helper()
	if len(e.positions) != 0 || len(e.cooldowns) != 0 || len(e.blacklist) != 0 ||
		len(e.lossStreak) != 0 || len(e.recentCloses) != 0 || len(e.makerFailUntil) != 0 ||
		len(e.recordedKeys) != 0 {
		t.Fatalf("账户切换后 7 张状态表必须全清, got pos=%d cd=%d bl=%d ls=%d rc=%d mf=%d rk=%d",
			len(e.positions), len(e.cooldowns), len(e.blacklist), len(e.lossStreak),
			len(e.recentCloses), len(e.makerFailUntil), len(e.recordedKeys))
	}
}

// bareExecutor 不经 NewExecutor(不读磁盘风险状态), 状态从零开始, 判定才确定。
func bareExecutor(c *okx.Client) *Executor {
	return &Executor{client: c,
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{},
		recentCloses: map[string]int64{}, makerFailUntil: map[string]time.Time{},
		recordedKeys: map[string]int64{}}
}

// TestSetClient_账户切换清状态 [⑧] demo↔live 切换必须清空全部 per-symbol 状态。
func TestSetClient_账户切换清状态(t *testing.T) {
	e := bareExecutor(liveClient())
	fillAllStates(e)
	e.SetClient(demoClient()) // live → demo = 换账户
	assertAllStatesEmpty(t, e)

	// 反向 demo → live 同样清
	fillAllStates(e)
	e.SetClient(liveClient())
	assertAllStatesEmpty(t, e)
}

// TestSetClient_同账户重设不清 [⑧] 同模式重设(同账户重连/重启)不得清:
// 10-09「重启不清零连亏/冷却」的修复不能被这次改动回退。
func TestSetClient_同账户重设不清(t *testing.T) {
	e := bareExecutor(liveClient())
	fillAllStates(e)
	e.SetClient(liveClient()) // live → live = 同账户
	if len(e.positions) == 0 || len(e.cooldowns) == 0 || len(e.lossStreak) == 0 ||
		len(e.recentCloses) == 0 || len(e.makerFailUntil) == 0 || len(e.recordedKeys) == 0 {
		t.Fatal("同账户重设不得清状态(重启不清零连亏/冷却)")
	}
}

// TestRiskState_账户文件隔离 [⑧] risk_state/pos_stops 文件名带 demo/live 后缀:
// demo 落盘的状态 live 看不到, 反之亦然。
func TestRiskState_账户文件隔离(t *testing.T) {
	dir := t.TempDir()
	db, err := NewTradeDB(dir + "/trades.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	demo := &Executor{client: demoClient(),
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{}}
	demo.SetDB(db)
	demo.mu.Lock()
	demo.setCooldownLocked("ISO-USDT-SWAP", 30*time.Minute)
	demo.mu.Unlock()
	demo.SavePosStops("ISO-USDT-SWAP", 0.63, 0.40)

	if demo.riskStateFileName() == "risk_state.json" || demo.posStopsPath() == "pos_stops.json" {
		t.Fatal("文件名必须带账户后缀(两账户共用一份=状态串账户)")
	}

	// live 执行器: demo 的冷却/止损原值不得渗入
	live := &Executor{client: liveClient(),
		positions: map[string]*Position{}, cooldowns: map[string]time.Time{},
		blacklist: map[string]time.Time{}, lossStreak: map[string]int{}}
	live.SetDB(db)
	if _, ok := live.cooldowns["ISO-USDT-SWAP"]; ok {
		t.Fatal("demo 的冷却不得渗入 live(风险状态文件必须按账户隔离)")
	}
	if _, _, ok := live.LoadPosStopsAt("ISO-USDT-SWAP", time.Now()); ok {
		t.Fatal("demo 的止损原值不得渗入 live(pos_stops 文件必须按账户隔离)")
	}
	// demo 自己仍能看到(隔离≠丢失)
	if _, ok := demo.cooldowns["ISO-USDT-SWAP"]; !ok {
		t.Fatal("demo 自己的冷却必须保留")
	}
	if _, _, ok := demo.LoadPosStopsAt("ISO-USDT-SWAP", time.Now()); !ok {
		t.Fatal("demo 自己的止损原值必须保留")
	}
}

// TestMarkRecorded_指纹账户前缀 [⑧] 同指纹在 demo/live 两账户互不去重
// (否则新账户首笔平仓被旧账户指纹吞掉 = 漏记)。
func TestMarkRecorded_指纹账户前缀(t *testing.T) {
	live := &Executor{client: liveClient()}
	demo := &Executor{client: demoClient()}
	if live.markRecorded("SYM|buy|100|0.5") {
		t.Fatal("live 首次登记不应命中")
	}
	if demo.markRecorded("SYM|buy|100|0.5") {
		t.Fatal("demo 与 live 指纹必须互不去重(账户前缀隔离)")
	}
	if !live.markRecorded("SYM|buy|100|0.5") {
		t.Fatal("同账户同指纹必须命中去重")
	}
}
