package trade

import (
	"encoding/json"
	"strings"
	"testing"
)

// [2026-11-11 P1 实盘事故钉] ON-USDT-SWAP 22:21:05 以 −0.50% "TRAIL平仓"。
//
// 根因: shadowPosJSON 没带 TrailArmPct → 重启后强单(arm 2.5%)退化成全局 1.25% 档
//   → best=71.37 / entry=72.29 已有 1.29% 浮盈, 1.29 >= 1.25 被判"刚武装"
//   → 同一 tick 价格已回落到 72.65(在 lvl 71.4414 之上) → 立即触发 → 浮亏平仓。
//
// 本测试钉死: 档位必须跨重启保留; 0 值(弱单走全局)必须省略以兼容旧账本。
func TestShadowPosJSON_TrailArmPct持久化(t *testing.T) {
	in := shadowPosJSON{
		Symbol: "ON-USDT-SWAP", Side: "sell", Entry: 72.29,
		TrailBest: 71.37, TrailArmed: false, TrailArmPct: 2.5, HighestPnl: 1.27,
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out shadowPosJSON
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.TrailArmPct != 2.5 {
		t.Fatalf("TrailArmPct 未持久化: 得 %v (期望 2.5) — 重启后强单会退化成 1.25%% 档", out.TrailArmPct)
	}
	if out.HighestPnl != 1.27 {
		t.Fatalf("HighestPnl 未持久化: 得 %v (期望 1.27)", out.HighestPnl)
	}
	if out.TrailBest != 71.37 {
		t.Fatalf("TrailBest 被破坏: %v", out.TrailBest)
	}

	// 弱单(TrailArmPct=0)必须 omitempty 省略, 否则旧账本读入语义未变但文件膨胀
	b0, _ := json.Marshal(shadowPosJSON{Symbol: "X-USDT-SWAP", Side: "sell"})
	if strings.Contains(string(b0), "trailArmPct") {
		t.Fatalf("0 值不应写盘(omitempty): %s", string(b0))
	}
	// 旧账本(无该字段)读入应为 0 = 走全局档, 行为与修复前一致(向后兼容)
	var legacy shadowPosJSON
	if err := json.Unmarshal([]byte(`{"symbol":"A","side":"sell","entry":1,"trailBest":0.9}`), &legacy); err != nil {
		t.Fatalf("旧账本解析: %v", err)
	}
	if legacy.TrailArmPct != 0 {
		t.Fatalf("旧账本应得 0: %v", legacy.TrailArmPct)
	}
}