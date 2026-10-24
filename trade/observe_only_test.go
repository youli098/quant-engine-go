package trade

import (
	"strings"
	"testing"

	"quant-engine/signal"
)

// [2026-10-24 观察模式] 行为级验收:
//   observe_only=true → 不开仓(OpenPosition 必返错) / 不主动平仓(ClosePosition* 静默 nil)
//   语义铁律: 平仓入口必须"静默跳过"而不是返回"无持仓"错误 —— 后者会让上层重试/告警。
func TestObserveOnly_BlocksOpenAndClose(t *testing.T) {
	defer SetObserveOnly(false)
	SetObserveOnly(true)
	if !IsObserveOnly() {
		t.Fatal("IsObserveOnly 应为 true")
	}

	e := &Executor{}

	if err := e.ClosePosition("BTC-USDT-SWAP", "L1止盈"); err != nil {
		t.Fatalf("观察模式 ClosePosition 应静默跳过, got %v", err)
	}
	if err := e.ClosePositionLimit("BTC-USDT-SWAP", "超时平仓:兜底上限360min"); err != nil {
		t.Fatalf("观察模式 ClosePositionLimit 应静默跳过, got %v", err)
	}

	_, err := e.OpenPosition(&signal.Signal{Symbol: "BTC-USDT-SWAP", Direction: "sell"}, 5, 1, 8, 36, 100, 20)
	if err == nil {
		t.Fatal("观察模式 OpenPosition 必须返回错误")
	}
	if !strings.Contains(err.Error(), "观察模式") {
		t.Fatalf("错误信息应含'观察模式', got %v", err)
	}
}

func TestObserveOnly_OffKeepsNormalPath(t *testing.T) {
	SetObserveOnly(false)
	if IsObserveOnly() {
		t.Fatal("IsObserveOnly 应为 false")
	}
	e := &Executor{}
	// 关闭时走真实路径: 无持仓 → 返回错误(证明不是无条件短路)
	if err := e.ClosePosition("BTC-USDT-SWAP", "test"); err == nil {
		t.Fatal("观察模式关闭时, 无持仓的 ClosePosition 应返回错误")
	}
	if err := e.ClosePositionLimit("BTC-USDT-SWAP", "test"); err == nil {
		t.Fatal("观察模式关闭时, 无持仓的 ClosePositionLimit 应返回错误")
	}
}