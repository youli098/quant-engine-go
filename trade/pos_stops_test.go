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

// TestPosStops_filledAt零值不旁路串仓防线 [P2-①]
// 旧实现 filledAt.IsZero() 时跳过偏差校验 → 任意陈旧同币记录套到新仓头上,
// 30min 串仓防线整体旁路。新行为: 零值降级保守校验 —— 仅认落盘距今 ≤30min 的
// 记录, 超期拒绝走默认值(且 logWarn 留痕)。
func TestPosStops_filledAt零值不旁路串仓防线(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })

	// 记录1: 新鲜落盘(≈刚挂OCO) → filledAt 零值下保守校验放行
	e.SavePosStops("TIA-USDT-SWAP", 0.6428, 0.3533)
	if sl, tp, ok := e.LoadPosStopsAt("TIA-USDT-SWAP", time.Time{}); !ok || sl != 0.6428 || tp != 0.3533 {
		t.Fatalf("新鲜记录+filledAt零值应通过保守校验(落盘距今≤30min): ok=%v sl=%v tp=%v", ok, sl, tp)
	}

	// 记录2: 同币陈旧记录(落盘 2 小时前) → filledAt 零值必须拒绝(防串仓),
	// 旧实现在这里放行 = 串仓防线旁路。
	posStopsMu.Lock()
	m := e.loadPosStopsLocked()
	m["TIA-USDT-SWAP"] = stopsRec{SL: 0.11, TP: 0.99, Ts: time.Now().Add(-2 * time.Hour).Unix()}
	e.savePosStopsLocked(m)
	posStopsMu.Unlock()

	if _, _, ok := e.LoadPosStopsAt("TIA-USDT-SWAP", time.Time{}); ok {
		t.Fatal("陈旧记录+filledAt零值必须拒绝(保守校验: 落盘距今>30min → 按串仓走默认值)")
	}
	// 同一陈旧记录在 filledAt 对得上时仍认(2h 前开的仓, 记录也是 2h 前落的盘)
	if sl, _, ok := e.LoadPosStopsAt("TIA-USDT-SWAP", time.Now().Add(-2*time.Hour)); !ok || sl != 0.11 {
		t.Fatalf("filledAt 与记录同时刻(差<30min)应认: ok=%v sl=%v", ok, sl)
	}
}
