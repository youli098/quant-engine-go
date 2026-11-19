package trade

import (
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"
)

// ============================================================================
// [2026-11-20 实盘仓 TRAIL 跨重启持久化]
//
// 事故背景: 实盘 Position.TrailBest/TrailArmed 只存在内存, 重启后归零。
//   11-19 首日实盘重启 10 次, 日志三个仓全报「最高0.00%」—— 影子仓同一组字段
//   早在 shadow.go 里持久化了, 实盘这边一直漏着。
//   后果: 一个已浮盈 2%、TRAIL 已启动的仓重启后 TrailArmed=false + TrailBest=0,
//   TRAIL 从开仓价重算, 期间价格回落不平仓 —— 该锁的利润直接飞掉。
// ============================================================================

func TestTrailState_实盘仓跨重启持久化(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })
	now := time.Now()

	// 1) 没有 SL/TP 基础记录时不新建 —— 防 ClearPosStops 之后的残留被复活
	e.SaveTrailState("GHOST-USDT-SWAP", 0.98, true, 1.25)
	if _, _, _, ok := e.LoadTrailState("GHOST-USDT-SWAP", now); ok {
		t.Fatal("无基础记录时不应新建 TRAIL 状态")
	}

	// 2) 正常仓: OCO 落盘 → TRAIL 武装落盘 → 读回逐值一致
	e.SavePosStops("X-USDT-SWAP", 1.12, 0.48)
	e.SaveTrailState("X-USDT-SWAP", 0.98, true, 2.5)
	best, armed, armPct, ok := e.LoadTrailState("X-USDT-SWAP", now)
	if !ok || !armed || math.Abs(best-0.98) > 1e-9 || math.Abs(armPct-2.5) > 1e-9 {
		t.Fatalf("往返失败 ok=%v armed=%v best=%v armPct=%v", ok, armed, best, armPct)
	}

	// 3) armed=false 不落盘(未武装重启后从 EntryPrice 重算即可)
	e.SavePosStops("Y-USDT-SWAP", 1.12, 0.48)
	e.SaveTrailState("Y-USDT-SWAP", 0.98, false, 1.25)
	if _, _, _, ok := e.LoadTrailState("Y-USDT-SWAP", now); ok {
		t.Fatal("未武装不应落盘")
	}

	// 4) OCO 补挂重走 SavePosStops, 不许把已武装的 TRAIL 状态冲成零
	e.SavePosStops("X-USDT-SWAP", 1.15, 0.45)
	if sl, _, ok := e.LoadPosStopsAt("X-USDT-SWAP", now); !ok || math.Abs(sl-1.15) > 1e-9 {
		t.Fatalf("SL 覆盖写失败 sl=%v", sl)
	}
	if best, armed, _, ok := e.LoadTrailState("X-USDT-SWAP", now); !ok || !armed || math.Abs(best-0.98) > 1e-9 {
		t.Fatalf("SavePosStops 覆盖冲掉了 TRAIL 状态: ok=%v armed=%v best=%v", ok, armed, best)
	}

	// 5) 串仓防线与 LoadPosStopsAt 同口径: 开仓时刻差 >30min 不认
	if _, _, _, ok := e.LoadTrailState("X-USDT-SWAP", now.Add(2*time.Hour)); ok {
		t.Fatal("超30min偏差应拒绝(串仓)")
	}
	if _, _, _, ok := e.LoadTrailState("X-USDT-SWAP", now.Add(-20*time.Minute)); !ok {
		t.Fatal("20min 偏差应认(与 SL/TP 同口径)")
	}

	// 6) ClearPosStops 一并清掉 TRAIL 状态
	e.ClearPosStops("X-USDT-SWAP")
	if _, _, _, ok := e.LoadTrailState("X-USDT-SWAP", now); ok {
		t.Fatal("清除后不应读到 TRAIL 状态")
	}
}

// TestTrailState_旧文件向后兼容 —— 线上存量 pos_stops 文件只有 sl/tp/ts,
// 反序列化不得报错, TRAIL 读回 ok=false, SL/TP 行为逐位不变。
func TestTrailState_旧文件向后兼容(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })
	now := time.Now()

	old := map[string]any{"stops": map[string]any{
		"OLD-USDT-SWAP": map[string]any{"sl": 1.12, "tp": 0.48, "ts": now.Unix()},
	}}
	b, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.posStopsPath(), b, 0o600); err != nil {
		t.Fatal(err)
	}

	sl, tp, ok := e.LoadPosStopsAt("OLD-USDT-SWAP", now)
	if !ok || math.Abs(sl-1.12) > 1e-9 || math.Abs(tp-0.48) > 1e-9 {
		t.Fatalf("旧文件 SL/TP 读回失败: ok=%v sl=%v tp=%v", ok, sl, tp)
	}
	if _, _, _, ok := e.LoadTrailState("OLD-USDT-SWAP", now); ok {
		t.Fatal("旧文件无 TRAIL 字段应返回 ok=false(向后兼容)")
	}
}
