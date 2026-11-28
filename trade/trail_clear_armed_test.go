package trade

import (
	"os"
	"testing"
	"time"
)

// TestClearTrailArmed_清标志保留峰值与档位 [2026-11-28] arm 7->10 档位上调:
// 在途仓 pos_stops 里留着旧档的 trail_armed=true, 若不一并落盘清零, 每次重启都会先读回 true,
// 面板短暂误显"TRAIL 上膛"(峰值 7.8% 距 10% 还差 2.2pp, 实际不会平)。
// 清零必须保留 trail_best(峰值浮盈是客观事实)与 trail_arm_pct(下次武装按当前档写入)。
func TestClearTrailArmed_清标志保留峰值与档位(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })
	const sym = "AT-USDT-SWAP"

	e.SavePosStops(sym, 0.06203, 0.03465)
	e.SaveTrailState(sym, 0.05256, true, 10)

	best, armed, arm, ok := e.LoadTrailState(sym, time.Time{})
	if !ok || !armed || arm != 10 || best != 0.05256 {
		t.Fatalf("前置失败 ok=%v armed=%v arm=%v best=%v", ok, armed, arm, best)
	}

	e.ClearTrailArmed(sym)

	best, armed, arm, ok = e.LoadTrailState(sym, time.Time{})
	if !ok || armed || arm != 10 {
		t.Fatalf("清零后 ok=%v armed=%v arm=%v (档位必须保留)", ok, armed, arm)
	}
	// [2026-11-28 P1] 未武装也必须带回 best: 峰值浮盈是客观事实, 丢了会让面板/上膛判定失真
	//   (AT 实测重启后 trailBest 0.05179 → 0.05205, 峰值 9.22% 缩水成 8.76%)
	if best != 0.05256 {
		t.Fatalf("清零后 best 必须保留 0.05256, got %v", best)
	}
	rec := e.loadPosStopsLocked()[sym]
	if rec.TrailArmed {
		t.Fatal("落盘记录 trail_armed 仍为 true")
	}
	if rec.TrailBest != 0.05256 {
		t.Fatalf("落盘记录 trail_best 被改: %v", rec.TrailBest)
	}
	if rec.SL <= 0 || rec.TP <= 0 {
		t.Fatalf("SL/TP 被冲掉: sl=%v tp=%v", rec.SL, rec.TP)
	}

	// 幂等: 再清一次 / 空符号 不得报错或改动
	e.ClearTrailArmed(sym)
	e.ClearTrailArmed("")
	if e.loadPosStopsLocked()[sym].TrailBest != 0.05256 {
		t.Fatal("重复清除改动了记录")
	}
}
