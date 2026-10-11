package trade

import (
	"math"
	"os"
	"testing"
	"time"
)

// TestPosStops_往返与串仓防线 [2026-10-11] 止损原值持久化:
//   落盘→按开仓时刻读回→过期(>30min)拒绝→清除。
func TestPosStops_往返与串仓防线(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })

	now := time.Now()
	e.SavePosStops("TIA-USDT-SWAP", 0.6428, 0.3533)
	sl, tp, ok := e.LoadPosStopsAt("TIA-USDT-SWAP", now)
	if !ok || math.Abs(sl-0.6428) > 1e-9 || math.Abs(tp-0.3533) > 1e-9 {
		t.Fatalf("往返失败: ok=%v sl=%v tp=%v", ok, sl, tp)
	}
	// 30min 内的偏差仍认(OCO 挂单与成交之间的正常延迟)
	if _, _, ok := e.LoadPosStopsAt("TIA-USDT-SWAP", now.Add(-20*time.Minute)); !ok {
		t.Error("20min 偏差应认")
	}
	// 串仓防线: 旧记录套到 2 小时后的新仓 → 拒
	if _, _, ok := e.LoadPosStopsAt("TIA-USDT-SWAP", now.Add(2*time.Hour)); ok {
		t.Error("超30min偏差应拒(串仓)")
	}
	// 覆盖写 + 清除
	e.SavePosStops("TIA-USDT-SWAP", 0.7, 0.3)
	if sl, _, _ := e.LoadPosStopsAt("TIA-USDT-SWAP", now); math.Abs(sl-0.7) > 1e-9 {
		t.Errorf("覆盖写失败 sl=%v", sl)
	}
	e.ClearPosStops("TIA-USDT-SWAP")
	if _, _, ok := e.LoadPosStopsAt("TIA-USDT-SWAP", now); ok {
		t.Error("清除后不应读到")
	}
	// 空/非法输入不炸不写
	e.SavePosStops("", 1, 1)
	e.SavePosStops("X-USDT-SWAP", 0, 1)
	if _, _, ok := e.LoadPosStopsAt("X-USDT-SWAP", now); ok {
		t.Error("sl<=0 不应落盘")
	}
}
