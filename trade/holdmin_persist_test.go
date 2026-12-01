package trade

import (
	"os"
	"testing"
	"time"
)

// TestHoldMin_往返与串仓防线 [2026-11-20] hold_min 跨重启持久化:
// 开仓即写 → 按开仓时刻读回 → 超30min 拒(串仓) → OCO 落盘不冲掉 → 清除 → 非法输入不写。
// 背景: 恢复仓的 hold 原先只来自常量(recoveredHoldMinShort), 策略 hold_min 一改,
// 任何重启都把在途仓静默降回旧时长, 账单上看不出差异(与 11-11 TrailArmPct 丢失同类)。
func TestHoldMin_往返与串仓防线(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })
	now := time.Now()

	e.SaveHoldMin("GRVT-USDT-SWAP", 600)
	if hm, ok := e.LoadHoldMin("GRVT-USDT-SWAP", now); !ok || hm != 600 {
		t.Fatalf("往返失败 ok=%v hm=%v", ok, hm)
	}
	// 串仓防线: 旧记录套到 2 小时后的新仓 → 拒
	if _, ok := e.LoadHoldMin("GRVT-USDT-SWAP", now.Add(2*time.Hour)); ok {
		t.Error("超30min 偏差应拒(串仓)")
	}
	// OCO 落盘(SavePosStops)不得冲掉 hold —— 它可能晚于 SaveHoldMin 数秒
	e.SavePosStops("GRVT-USDT-SWAP", 0.17885, 0.07792)
	if hm, ok := e.LoadHoldMin("GRVT-USDT-SWAP", now); !ok || hm != 600 {
		t.Fatalf("SavePosStops 冲掉了 hold_min: ok=%v hm=%v", ok, hm)
	}
	// 清除后不复活
	e.ClearPosStops("GRVT-USDT-SWAP")
	if _, ok := e.LoadHoldMin("GRVT-USDT-SWAP", now); ok {
		t.Error("清除后不应读到")
	}
	// 非法输入不落盘
	e.SaveHoldMin("", 600)
	e.SaveHoldMin("X-USDT-SWAP", 0)
	if _, ok := e.LoadHoldMin("X-USDT-SWAP", now); ok {
		t.Error("非法输入不应落盘")
	}
}

// TestRecoveredHoldMin_常量与生产对齐 恢复仓兜底常量必须 = 生产 hold_min(空720/多180),
// 它是"记录缺失"时的兜底, 与 configs/config.flex.json 的 lr_short.exec.hold_min 同步维护。
func TestRecoveredHoldMin_常量与生产对齐(t *testing.T) {
	if recoveredHoldMinLong != 180 || recoveredHoldMinShort != 1260 {
		t.Fatalf("恢复仓兜底常量被改: 多=%d 空=%d, want 180/1260", recoveredHoldMinLong, recoveredHoldMinShort)
	}
}