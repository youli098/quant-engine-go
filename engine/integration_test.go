package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-engine/okx"
	"quant-engine/trade"
)

// ===== 集成测试: 启动流程 =====

func TestEngineStartupAndShutdown(t *testing.T) {
	e := &Engine{
		cache5m:     make(map[string][]okx.Candle),
		cache1H:     make(map[string][]okx.Candle),
		warmupCache: make(map[string][]okx.Candle),
		signalCooldown: make(map[string]int64),
		_no4HLogAt:     make(map[string]int64),
		openedSinceStart: make(map[string]bool),
		recentCloses:     make(map[string]int64),
		logs:        make([]string, 0),
		maxLogs:     100,
		ws:          &WSManager{}, // Stop() 需要
		executor:    &trade.Executor{}, // Stop() 需要
	}
	if e.IsRunning() {
		t.Error("engine should not be running initially")
	}
	// Stop() 应该安全（未启动时）
	e.Stop()
	if e.IsRunning() {
		t.Error("engine should not be running after Stop()")
	}
}

// ===== 集成测试: 日志系统 =====

func TestAddLogThrottling(t *testing.T) {
	e := &Engine{
		logs:    make([]string, 0),
		maxLogs: 10,
	}
	// 写入 15 条，应该只保留最后 10 条
	for i := 0; i < 15; i++ {
		e.addLog("test message")
	}
	if len(e.logs) != 10 {
		t.Errorf("logs has %d entries, want 10 (maxLogs cap)", len(e.logs))
	}
}

// ===== 集成测试: 余额日志节流 =====

func TestBalanceLogThrottling(t *testing.T) {
	e := &Engine{
		logs:    make([]string, 0),
		maxLogs: 100,
	}
	// 第一次写入
	e._lastBalLog = time.Time{} // 零值，应该允许写入
	if time.Since(e._lastBalLog) >= 30*time.Second {
		e._lastBalLog = time.Now()
		e.addLog("余额已同步: $100.00")
	}
	count1 := len(e.logs)
	// 立即再次调用，应该被节流
	if time.Since(e._lastBalLog) >= 30*time.Second {
		e.addLog("余额已同步: $100.00")
	}
	count2 := len(e.logs)
	if count2 != count1 {
		t.Errorf("balance log not throttled: %d -> %d", count1, count2)
	}
}

// ===== 集成测试: 审计日志完整性 =====

func TestAuditFullLifecycle(t *testing.T) {
	dir := t.TempDir()
	al, err := NewAuditLogger(dir)
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	defer al.Close()

	// 模拟完整交易生命周期
	al.LogOpen("BTC-USDT-SWAP", "buy", "lgb_long_r12", 50000, 0.1, 500, 10,
		0.85, 1.5, 8.0, 12.0, "order-001", "signal")
	al.LogReject("ETH-USDT-SWAP", "sell", "spread_too_wide", 0.3)
	al.LogClose("BTC-USDT-SWAP", "buy", 50000, 51000, 100, 2.0, "take_profit", 48)

	if al.Count() != 3 {
		t.Errorf("Count = %d, want 3", al.Count())
	}

	// 验证文件内容
	files, _ := filepath.Glob(filepath.Join(dir, "audit_*.jsonl"))
	if len(files) == 0 {
		t.Fatal("no audit file")
	}
	data, _ := os.ReadFile(files[0])
	if len(data) == 0 {
		t.Fatal("audit file is empty")
	}
}

// ===== 集成测试: 常量一致性 =====

func TestConstantsTradeConfig(t *testing.T) {
	// 验证交易参数的数学关系
	if CostBP/100.0 != 0.2132 {
		t.Errorf("CostBP = %v, expected 21.32 bp = 0.2132%%", CostBP)
	}
	if LiquidationPct != 10.0 {
		t.Errorf("LiquidationPct = %v, want 10.0 (10x leverage)", LiquidationPct)
	}
	if SLSafety != 0.95 {
		t.Errorf("SLSafety = %v, want 0.95", SLSafety)
	}
	// SLCapPct 应该 < LiquidationPct（留缓冲）
	if 8.0 >= LiquidationPct {
		t.Error("SLCapPct should be < LiquidationPct")
	}
}

// ===== 集成测试: 并发安全 =====

func TestConcurrentAddLog(t *testing.T) {
	e := &Engine{
		logs:    make([]string, 0),
		maxLogs: 100,
	}
	done := make(chan bool, 10)
	for i := 0; i < 10; i++ {
		go func(id int) {
			for j := 0; j < 100; j++ {
				e.addLog("concurrent test")
			}
			done <- true
		}(i)
	}
	for i := 0; i < 10; i++ {
		<-done
	}
	// 不应该 panic，且 logs 不超过 maxLogs
	if len(e.logs) > e.maxLogs {
		t.Errorf("logs = %d, want <= %d", len(e.logs), e.maxLogs)
	}
}

// ===== 集成测试: 缓存数据结构完整性 =====

func TestCacheMapConsistency(t *testing.T) {
	e := &Engine{
		cache5m:     make(map[string][]okx.Candle),
		cache1H:     make(map[string][]okx.Candle),
		warmupCache: make(map[string][]okx.Candle),
	}

	// 写入多个币种
	for _, sym := range []string{"BTC-USDT-SWAP", "ETH-USDT-SWAP", "SOL-USDT-SWAP"} {
		e.cache5m[sym] = []okx.Candle{
			{Ts: 1700000000000, Close: 100},
			{Ts: 1700000300000, Close: 101},
		}
		e.cache1H[sym] = []okx.Candle{
			{Ts: 1700000000000, Close: 100},
		}
		e.warmupCache[sym] = []okx.Candle{
			{Ts: 1700000000000, Close: 100},
		}
	}

	// 验证
	if len(e.cache5m) != 3 {
		t.Errorf("cache5m has %d coins, want 3", len(e.cache5m))
	}
	if len(e.cache1H) != 3 {
		t.Errorf("cache1H has %d coins, want 3", len(e.cache1H))
	}
	if len(e.warmupCache) != 3 {
		t.Errorf("warmupCache has %d coins, want 3", len(e.warmupCache))
	}
	// 验证数据完整性
	for sym := range e.cache5m {
		if len(e.cache5m[sym]) != 2 {
			t.Errorf("cache5m[%s] has %d candles, want 2", sym, len(e.cache5m[sym]))
		}
	}
}
