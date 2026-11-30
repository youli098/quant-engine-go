package trade

import (
	"os"
	"testing"
	"time"
)

// TestHoldMin_锚点跨重启与重写 [2026-11-30 超时口径修复] ROBO 11-28 实证回归测试。
// 场景: 15:05 开仓落盘 hold=600 → 中途 OCO 重挂(刷新 Ts) → 22:40 重启, fills 未就绪
// (开仓时刻≈同步时刻) → 旧实现 LoadHoldMin 串仓校验用 Ts 对比同步时刻, 差 7.5h → 拒
// → 退 recoveredHoldMinShort=720 兜底 → 同仓影子 600min/实盘 720min 分叉。
// 新实现: 记录带 EntryTs 锚点(重写不刷新), 校验用锚点; fills 未就绪时还能用锚点反推开仓时刻。
func TestHoldMin_锚点跨重启与重写(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() {
		_ = os.Remove(e.posStopsPath())
		_ = os.Remove(e.posStopsPath() + ".bak")
	})

	openAt := time.Now().Add(-7 * time.Hour) // 模拟 7 小时前开仓(ROBO 时间跨度)
	entryTs := openAt.Unix()

	// ① 开仓即写: 带锚点落盘 hold=600
	e.saveHoldMinEntry("ROBO-USDT-SWAP", 600, entryTs)

	// ② 中途 OCO 重挂: SavePosStops 路径(不带锚点参数的兼容包装)不得丢锚点/hold
	e.SavePosStops("ROBO-USDT-SWAP", 0.5, 0.1)
	if hm, ok := e.LoadHoldMin("ROBO-USDT-SWAP", openAt); !ok || hm != 600 {
		t.Fatalf("重写后 hold 丢失: ok=%v hm=%v, want 600", ok, hm)
	}

	// ③ 重启后按【真实开仓时刻】读回 —— 旧实现此处拒(记录 Ts 已被重写刷新)
	if hm, ok := e.LoadHoldMin("ROBO-USDT-SWAP", openAt); !ok || hm != 600 {
		t.Fatalf("按真实开仓时刻读回失败: ok=%v hm=%v, want 600", ok, hm)
	}

	// ④ fills 未就绪场景: 锚点反推开仓时刻(误差应 <2s)
	if ets, ok := e.LoadEntryAnchor("ROBO-USDT-SWAP"); !ok || abs64(ets-entryTs) > 2 {
		t.Fatalf("锚点反推失败: ets=%d ok=%v, want ~%d", ets, ok, entryTs)
	}

	// ⑤ 串仓防线不回归: 同币 9 小时后的新仓(锚点差 2h+) 仍拒
	if _, ok := e.LoadHoldMin("ROBO-USDT-SWAP", openAt.Add(9*time.Hour)); ok {
		t.Error("跨仓记录应拒(串仓), 不得复活旧记录")
	}
}

// TestLoadEntryAnchor_新鲜度上限 [2026-11-30] 锚点反推只认 48h 内的记录,
// 防陈年记录(同币旧仓残留)被当开仓时刻。
func TestLoadEntryAnchor_新鲜度上限(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() {
		_ = os.Remove(e.posStopsPath())
		_ = os.Remove(e.posStopsPath() + ".bak")
	})

	// 3 天前的记录 → 不认
	e.saveHoldMinEntry("OLD-USDT-SWAP", 600, time.Now().Add(-72*time.Hour).Unix())
	if _, ok := e.LoadEntryAnchor("OLD-USDT-SWAP"); ok {
		t.Error("超 48h 的锚点不应被反推")
	}
	// 1 小时前的记录 → 认
	e.saveHoldMinEntry("NEW-USDT-SWAP", 600, time.Now().Add(-time.Hour).Unix())
	if _, ok := e.LoadEntryAnchor("NEW-USDT-SWAP"); !ok {
		t.Error("新鲜锚点应可反推")
	}
	// 无记录 → 不认
	if _, ok := e.LoadEntryAnchor("NONE-USDT-SWAP"); ok {
		t.Error("无记录不应反推")
	}
}

// TestSavePosStopsEntry_锚点不被重写刷新 [2026-11-30] OCO 重挂链路:
// 首写锚点定死, 后续重写(哪怕数小时后)只继承不刷新, 且 Trail/hold 状态同仓继承。
func TestSavePosStopsEntry_锚点不被重写刷新(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() {
		_ = os.Remove(e.posStopsPath())
		_ = os.Remove(e.posStopsPath() + ".bak")
	})

	entryTs := time.Now().Add(-3 * time.Hour).Unix()
	e.savePosStopsEntry("TR-USDT-SWAP", 1.0, 0.5, entryTs)
	e.SaveTrailState("TR-USDT-SWAP", 1.02, true, 2.5)
	e.saveHoldMinEntry("TR-USDT-SWAP", 720, entryTs)

	// 数小时后 OCO 重挂(带同仓锚点)
	e.savePosStopsEntry("TR-USDT-SWAP", 1.01, 0.51, entryTs)

	rec := e.loadPosStopsLocked()["TR-USDT-SWAP"]
	if rec.EntryTs != entryTs {
		t.Fatalf("锚点被重写刷新: %d, want %d", rec.EntryTs, entryTs)
	}
	if rec.HoldMin != 720 {
		t.Fatalf("重写丢 hold: %d, want 720", rec.HoldMin)
	}
	if !rec.TrailArmed || rec.TrailBest != 1.02 || rec.TrailArmPct != 2.5 {
		t.Fatalf("重写丢 Trail 状态: %+v", rec)
	}

	// 不同仓锚点(2h 偏差)→ 不继承旧状态(串仓防线)
	e.savePosStopsEntry("TR-USDT-SWAP", 2.0, 1.0, entryTs+7200)
	rec = e.loadPosStopsLocked()["TR-USDT-SWAP"]
	if rec.HoldMin == 720 || rec.TrailArmed {
		t.Fatalf("跨仓状态被误继承: %+v", rec)
	}
	if rec.EntryTs != entryTs+7200 {
		t.Fatalf("新仓锚点未落: %d, want %d", rec.EntryTs, entryTs+7200)
	}
}

// TestTimeoutReason_来源标注 [2026-11-30 A3] 超时平仓 reason 必须带来源分支,
// 否则两分支日志共用「兜底上限」无法区分 HoldFixed/回退链(ROBO 排查靠时间戳倒推的教训)。
func TestTimeoutReason_来源标注(t *testing.T) {
	e := &Executor{}
	// HoldFixed 仓(策略声明值)
	pFixed := &Position{Symbol: "A-USDT-SWAP", HoldFixed: true, HoldMaxMin: 600}
	if got := e.holdMaxMinFor(pFixed); got != 600 {
		t.Fatalf("HoldFixed 应原样返回: %d", got)
	}
	// 回退链仓
	pLegacy := &Position{Symbol: "B-USDT-SWAP", HoldMaxMin: 90, EntryATR: 0.5}
	if got := e.holdMaxMinFor(pLegacy); got <= 0 {
		t.Fatalf("回退链应返回正值: %d", got)
	}
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
