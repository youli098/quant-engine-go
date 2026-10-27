package trade

import (
	"encoding/json"
	"testing"
)

// TestShadowTrailStateJSONRoundTrip 影子仓追踪止损状态必须能跨重启续跑。
//
// 背景: 影子账本落盘 shadow_state.<acct>.json 是为了重启后持仓/账本不丢
// (2026-10-27 修复过"重启即放飞自己的仓")。若 TrailBest/TrailArmed 不进 JSON,
// 重启后已启动的追踪止损会退回未 armed, 影子出场行为立刻与实盘漂移,
// 影子账本就失去"验证实盘"的意义。
func TestShadowTrailStateJSONRoundTrip(t *testing.T) {
	src := shadowPosJSON{
		Symbol: "DOGE-USDT-SWAP", Side: "sell", Entry: 0.1234, Size: 10, CtVal: 100,
		SL: 0.14, TP: 0.10, Margin: 5, FilledAt: 1761000000, HoldMin: 360, Lev: 10,
		TrailBest: 0.1180, TrailArmed: true,
	}
	b, err := json.Marshal(src)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got shadowPosJSON
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.TrailBest != src.TrailBest {
		t.Fatalf("TrailBest 丢失: got %v want %v (json=%s)", got.TrailBest, src.TrailBest, b)
	}
	if !got.TrailArmed {
		t.Fatalf("TrailArmed 丢失: json=%s", b)
	}
	// 其余字段不得被新字段挤掉
	if got.Entry != src.Entry || got.SL != src.SL || got.TP != src.TP ||
		got.Size != src.Size || got.HoldMin != src.HoldMin || got.Lev != src.Lev {
		t.Fatalf("既有字段被破坏: %+v", got)
	}
}

// TestShadowTrailStateBackwardCompat 旧版落盘文件(无 trailBest/trailArmed 键)必须能正常读,
// 读出后为 0/false —— 即"未 armed", 由 trailStep 首个 tick 以 EntryPrice 重新起算。
func TestShadowTrailStateBackwardCompat(t *testing.T) {
	old := `{"symbol":"ETH-USDT-SWAP","side":"sell","entry":2000,"size":1,"sl":2200,"tp":1800,"margin":5,"filledAt":1761000000,"holdMin":360,"lev":10}`
	var got shadowPosJSON
	if err := json.Unmarshal([]byte(old), &got); err != nil {
		t.Fatalf("旧格式解析失败: %v", err)
	}
	if got.TrailBest != 0 || got.TrailArmed {
		t.Fatalf("旧格式应得未初始化状态, got best=%v armed=%v", got.TrailBest, got.TrailArmed)
	}
	if got.Symbol != "ETH-USDT-SWAP" || got.Entry != 2000 {
		t.Fatalf("旧格式字段丢失: %+v", got)
	}
}