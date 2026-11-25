package engine

import (
	"os"
	"strings"
	"testing"

	"quant-engine/trade"
)

// 回撤超阈值时，只有 applies=true 的账本才算「刹车生效」。
//
// 2026-11-25 用户报的 bug：切到影子视图仍显示实盘的「刹车生效中 · 峰值$476 ·
// 恢复线$438」，而影子权益是 $2500。根因是前端只读顶层 brake，且后端从没给过
// 影子自己那一份 —— 而并行影子开仓（shadowSizeFor）本来就不乘刹车。
func TestBrakeStatusOfApplies(t *testing.T) {
	const eq, peak = 413.0, 476.0 // 回撤 -13.2%，超过 8% 阈值
	live := brakeStatusOf(eq, peak, true)
	if live["on"] != true {
		t.Errorf("applies=true 且回撤超阈值应触发刹车，实际 on=%v", live["on"])
	}
	shadow := brakeStatusOf(eq, peak, false)
	if shadow["on"] != false {
		t.Error("applies=false 时绝不能显示刹车生效（并行影子不乘刹车）")
	}
	if shadow["applies"] != false {
		t.Error("applies 字段必须原样透给前端")
	}
	if d, _ := shadow["daysToRelease"].(float64); d != 0 {
		t.Errorf("applies=false 时 daysToRelease 应为 0，实际 %v", d)
	}
	// 两个账本算出来的回撤/恢复线是同一套公式，只是 on 不同
	if shadow["drawdownPct"] != live["drawdownPct"] {
		t.Error("applies 不该影响 drawdownPct 的计算")
	}
}

// 影子账本用自己的权益/峰值判定：权益 2500 > 峰值 2496 时不该触发。
func TestBrakeStatusOfShadowOwnEquity(t *testing.T) {
	st := brakeStatusOf(2500.0, 2496.0, true)
	if st["on"] != false {
		t.Error("影子权益高于恢复线，不该触发")
	}
	if dd, _ := st["drawdownPct"].(float64); dd < 0 {
		t.Errorf("权益高于峰值时 drawdownPct 应为正，实际 %.4f", dd)
	}
	// 真正的影子回撤：权益 2000 / 峰值 2500 = -20%，8%/12% 两档阈值都超 → applies=true 必触发
	st2 := brakeStatusOf(2000.0, 2500.0, true)
	if st2["on"] != true {
		t.Errorf("影子自己回撤 20%% 且 applies=true 时应触发，实际 on=%v (threshold=%v)",
			st2["on"], st2["thresholdPct"])
	}
	// 边界：正好落在恢复线上（2500×0.92=2300）不算触发（严格小于）
	if st3 := brakeStatusOf(2300.0, 2500.0, true); st3["on"] != false {
		t.Error("正好等于恢复线不该触发（判定用严格小于）")
	}
}

// ShadowBrakeStatus 的 applies 必须与「影子开仓是否真乘刹车」一致：
// 实盘+并行影子 → false（shadowSizeFor 只有 posx/risk/cap）；
// 纯观察模式 → true（主扫描 ddBrakeScale 用的就是影子权益 + 影子峰值）。
func TestShadowBrakeStatusAppliesFollowsMode(t *testing.T) {
	defer trade.SetObserveOnly(false)

	e := &Engine{} // executor 为 nil：ShadowBrakeStatus 必须能安全返回

	trade.SetObserveOnly(false)
	st := e.ShadowBrakeStatus(2500)
	if st["applies"] != false {
		t.Error("实盘+并行影子：applies 必须 false")
	}
	if st["on"] != false {
		t.Error("applies=false 时 on 必须 false，否则前端会显示「刹车生效中」")
	}
	if st["note"] != "影子账户" {
		t.Errorf("影子 brake 需要带 note 标识，实际 %v", st["note"])
	}

	trade.SetObserveOnly(true)
	st2 := e.ShadowBrakeStatus(2500)
	if st2["applies"] != true {
		t.Error("纯观察模式：applies 必须 true")
	}
	trade.SetObserveOnly(false)
}

// 源码契约：API 的 shadow 块必须带 brake，否则前端影子视图又会退回去读顶层 brake。
func TestAPIShadowBlockCarriesBrake(t *testing.T) {
	src, err := os.ReadFile("engine_api.go")
	if err != nil {
		t.Fatalf("读 engine_api.go 失败: %v", err)
	}
	s := string(src)
	if !strings.Contains(s, `"brake": e.ShadowBrakeStatus(`) {
		t.Error("engine_api.go 的 shadow 块缺少 brake 字段 —— 影子视图会退回显示实盘刹车")
	}
	if !strings.Contains(s, `out["brake"] = e.BrakeStatus(`) {
		t.Error("顶层 brake 丢了（实盘视图要用）")
	}
}