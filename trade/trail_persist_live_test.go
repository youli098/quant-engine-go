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

	// 3) [P1-1 语义变更 2026-11-20] 档位必须跨重启(强单档 p<=P_SPLIT→2.5%),
	//    否则重启后降级全局 1.25 档(11-11 假 TRAIL 事故同型)。
	// 3') [P3-2 语义变更 2026-11-29] 未武装的 best 也要落盘。
	//    旧语义「未武装只落档位, 不动 best」实测造成真实状态丢失: 2026-11-29
	//    ARX/PROS/ROBO 三仓的 pos_stops 全缺 trail_best(只有 highest_pnl),
	//    重启后 TrailBest 退化成"重启后的最低价", 与已落盘的 highest_pnl 差 2.55pp,
	//    峰值交叉校验(engine/trail.go P3-2)每 tick 告警。
	//    armed 标志仍只在真武装时置 true —— ClearTrailArmed 契约不变。
	e.SavePosStops("Y-USDT-SWAP", 1.12, 0.48)
	e.SaveTrailState("Y-USDT-SWAP", 0.98, false, 2.5)
	bestY, armedY, armPctY, okY := e.LoadTrailState("Y-USDT-SWAP", now)
	if !okY {
		t.Fatal("未武装但有档位应返回 ok=true(档位跨重启)")
	}
	if armedY {
		t.Fatalf("未武装不许写 armed=true: armed=%v", armedY)
	}
	if math.Abs(bestY-0.98) > 1e-9 {
		t.Fatalf("未武装的 best 也必须落盘(P3-2): best=%v want 0.98", bestY)
	}
	if math.Abs(armPctY-2.5) > 1e-9 {
		t.Fatalf("强单档位应落盘: armPct=%v", armPctY)
	}

	// 3b) [P1-4 节流钉] 落盘节流基准=上次落盘值: 相对漂移 ≤0.01% 不写, >0.01% 写
	//     (旧实现调用侧拿内存单步增量当基准, 慢趋势永不落盘)。
	e.SavePosStops("T-USDT-SWAP", 1.12, 0.48)
	e.SaveTrailState("T-USDT-SWAP", 100.0, true, 1.25) // 首写必落
	e.SaveTrailState("T-USDT-SWAP", 100.005, true, 1.25) // +0.005% ≤0.01% 不写
	if b, _, _, _ := e.LoadTrailState("T-USDT-SWAP", now); math.Abs(b-100.0) > 1e-9 {
		t.Fatalf("微小漂移不该落盘: best=%v", b)
	}
	e.SaveTrailState("T-USDT-SWAP", 100.05, true, 1.25) // +0.05% >0.01% 写
	if b, _, _, ok := e.LoadTrailState("T-USDT-SWAP", now); !ok || math.Abs(b-100.05) > 1e-9 {
		t.Fatalf("慢趋势推进必须落盘(P1-4 核心): best=%v ok=%v", b, ok)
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

// TestHighestPnl_最高浮盈跨重启_单调且不干扰TRAIL状态 [2026-11-20]
// 监控行「最高X%」重启归零会让用户误判(11-19 三仓全报 0.00%), 且必须与 TRAIL 判定
// 同口径(last), 否则又会出现「最高0.86% 却 1.25% 启动 TRAIL」。
func TestHighestPnl_最高浮盈跨重启_单调且不干扰TRAIL状态(t *testing.T) {
	e := &Executor{}
	t.Cleanup(func() { _ = os.Remove(e.posStopsPath()) })
	now := time.Now()

	e.SavePosStops("Z-USDT-SWAP", 1.12, 0.48)

	// 单调: 只记创新高
	e.SaveHighestPnl("Z-USDT-SWAP", 0.5)
	if v, ok := e.LoadHighestPnl("Z-USDT-SWAP", now); !ok || math.Abs(v-0.5) > 1e-9 {
		t.Fatalf("首次落盘失败 v=%v ok=%v", v, ok)
	}
	e.SaveHighestPnl("Z-USDT-SWAP", 0.3) // 回撤值不许覆盖
	if v, _ := e.LoadHighestPnl("Z-USDT-SWAP", now); math.Abs(v-0.5) > 1e-9 {
		t.Fatalf("回撤值不该覆盖新高 v=%v", v)
	}
	e.SaveHighestPnl("Z-USDT-SWAP", 1.2) // 新高覆盖
	if v, _ := e.LoadHighestPnl("Z-USDT-SWAP", now); math.Abs(v-1.2) > 1e-9 {
		t.Fatalf("新高覆盖失败 v=%v", v)
	}

	// 与 TRAIL 字段互不干扰: 写 TRAIL 状态不许把 HighestPnl 冲掉, 反之亦然
	e.SaveTrailState("Z-USDT-SWAP", 0.98, true, 1.25)
	if v, _ := e.LoadHighestPnl("Z-USDT-SWAP", now); math.Abs(v-1.2) > 1e-9 {
		t.Fatalf("SaveTrailState 冲掉了 HighestPnl v=%v", v)
	}
	if b, a, _, ok := e.LoadTrailState("Z-USDT-SWAP", now); !ok || !a || math.Abs(b-0.98) > 1e-9 {
		t.Fatalf("TRAIL 状态被 HighestPnl 冲掉 b=%v a=%v ok=%v", b, a, ok)
	}

	// OCO 补挂覆盖时两者都要继承
	e.SavePosStops("Z-USDT-SWAP", 1.15, 0.45)
	if v, _ := e.LoadHighestPnl("Z-USDT-SWAP", now); math.Abs(v-1.2) > 1e-9 {
		t.Fatalf("SavePosStops 覆盖冲掉了 HighestPnl v=%v", v)
	}

	// 串仓防线同口径
	if _, ok := e.LoadHighestPnl("Z-USDT-SWAP", now.Add(2*time.Hour)); ok {
		t.Fatal("超30min偏差应拒绝(串仓)")
	}
	// 无基础记录不新建
	e.SaveHighestPnl("NOPE-USDT-SWAP", 1.0)
	if _, ok := e.LoadHighestPnl("NOPE-USDT-SWAP", now); ok {
		t.Fatal("无 SL/TP 记录时不应新建")
	}
	// 清除后不可读
	e.ClearPosStops("Z-USDT-SWAP")
	if _, ok := e.LoadHighestPnl("Z-USDT-SWAP", now); ok {
		t.Fatal("清除后不应读到 HighestPnl")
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
