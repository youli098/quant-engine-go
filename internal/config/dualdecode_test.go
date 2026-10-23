package config

// dualdecode_test.go — [2026-10-10 P1-D4 + P1-D2]
//   ① 双端解码一致性: 同一 json 分别解到 risk.Config 与 config.Gates, 逐字段必须相等
//      (json tag 错配 btc_up_pause_short/loss_cooldown/chase_short 曾致直接反序列化三门全灭)
//   ② 两结构体 json tag 集合严格一致
//   ③ 真源 configs/config.flex.json gates 直解 risk.Config 三门必须为开
//   ④ Config.Load 窗口串校验: 坏串打红字告警(闸侧 fail-closed 兜底)

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"quant-engine/internal/risk"
)

// tagVals 按 json tag 收集结构体字段值
func tagVals(t *testing.T, v any) map[string]any {
	t.Helper()
	m := map[string]any{}
	rv := reflect.ValueOf(v).Elem()
	rt := rv.Type()
	for i := 0; i < rt.NumField(); i++ {
		tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
		if tag == "" {
			t.Fatalf("字段 %s 缺 json tag", rt.Field(i).Name)
		}
		m[tag] = rv.Field(i).Interface()
	}
	return m
}

func TestRiskConfigGatesDualDecode(t *testing.T) {
	// 全字段取互不相同的值, 错配/漏配立刻暴露
	js := `{
		"side_lock": true,
		"conflict_drop": true,
		"session": true,
		"session_buy": "6-23",
		"session_sell": "23-6",
		"btc_up_pause_short_on": true,
		"btc_up_pause_pct": 2.5,
		"loss_cooldown_on": true,
		"loss_n": 3,
		"loss_bars": 144,
		"vol_gate_k": 1.5,
		"chase_short_on": true,
		"chase_short_pct": 20,
		"btc_day_long_on": true,
		"max_long_pos": 2,
		"us_open_block": "21:20-23:00",
		"night_mom24_hours": "23:00-06:00",
		"night_mom24_pct": 3,
		"us_open_stock_block": "00:00-24:00",
		"us_open_block_summer": "21:20-06:00",
		"us_open_block_winter": "22:20-06:00",
		"us_open_block_weekend": "23:00-06:00",
		"short_top_prox_pct": 0.013,
		"daily_loss_halt_pct": 10.5,
		"short_dyn_on": true,
		"short_dyn_cap": 2,
		"short_dyn_window": 10,
		"long_stock_block": true
	}`
	var rc risk.Config
	var g Gates
	if err := json.Unmarshal([]byte(js), &rc); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(js), &g); err != nil {
		t.Fatal(err)
	}
	rv, gv := tagVals(t, &rc), tagVals(t, &g)
	for tag, v := range rv {
		gv2, ok := gv[tag]
		if !ok {
			t.Fatalf("config.Gates 缺 json tag %q (双端不一致)", tag)
		}
		if !reflect.DeepEqual(v, gv2) {
			t.Fatalf("tag %q 双端解码不等: risk.Config=%v config.Gates=%v", tag, v, gv2)
		}
	}
	for tag := range gv {
		if _, ok := rv[tag]; !ok {
			t.Fatalf("risk.Config 缺 json tag %q (双端不一致)", tag)
		}
	}
}

// [P1-D4 回归] 真源 config.flex.json gates 直接反序列化到 risk.Config: 三门必须为开。
//	历史 bug: tag 错配(btc_up_pause_short/loss_cooldown/chase_short vs _on 族)→ 三门全灭。
func TestLiveGatesDirectDecodeOpensAllThree(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "configs", "config.flex.json"))
	if err != nil {
		t.Fatal(err)
	}
	var flex Flex
	if err := json.Unmarshal(b, &flex); err != nil {
		t.Fatal(err)
	}
	gatesJSON, err := json.Marshal(flex.Gates)
	if err != nil {
		t.Fatal(err)
	}
	var rc risk.Config
	if err := json.Unmarshal(gatesJSON, &rc); err != nil {
		t.Fatal(err)
	}
	// [10-24] 防呆语义从"必须为开"改为"配置值==解码值": 门可以有意关闭(包A落地关 btc),
	//   但 tag 错配会让解码值恒为 false 而与配置不符 —— 一致性断言仍能抓到 tag 错配回归。
	if rc.BtcUpPauseShort != flex.Gates.BtcUpPauseOn {
		t.Fatalf("btc_up_pause_short_on 直解与配置不符(配置=%v 解码=%v, tag错配回归)",
			flex.Gates.BtcUpPauseOn, rc.BtcUpPauseShort)
	}
	if rc.LossCooldown != flex.Gates.LossCooldownOn {
		t.Fatalf("loss_cooldown_on 直解与配置不符(配置=%v 解码=%v, tag错配回归)",
			flex.Gates.LossCooldownOn, rc.LossCooldown)
	}
	if rc.ChaseShort != flex.Gates.ChaseShortOn {
		t.Fatalf("chase_short_on 直解与配置不符(配置=%v 解码=%v, tag错配回归)",
			flex.Gates.ChaseShortOn, rc.ChaseShort)
	}
	// 双端: Flex.Risk() 与直解结果一致 (session 缺键走 Risk() 落回口径, 单独钉)
	rc2 := flex.Risk()
	gv1, gv2 := tagVals(t, &rc), tagVals(t, &rc2)
	for tag := range gv1 {
		if tag == "session_buy" || tag == "session_sell" {
			continue // Risk() 对缺键落回 "6-23"/"0-24" (已注释的口径)
		}
		if !reflect.DeepEqual(gv1[tag], gv2[tag]) {
			t.Fatalf("Flex.Risk() 与直解 gates 不一致 @%s: %v vs %v", tag, gv1[tag], gv2[tag])
		}
	}
}

// [P1-D2] Load 窗口串校验: 坏串打红字告警, 不吞。
func TestLoadWindowSpecValidationWarns(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.flex.json")
	js := `{"gates": {"us_open_block": "23：00-06:00", "night_mom24_hours": "23:00-06:00"}}`
	if err := os.WriteFile(p, []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	f, err := Load(p)
	if err != nil {
		t.Fatalf("Load 不应报错(fail-closed 在闸侧), got %v", err)
	}
	if f == nil {
		t.Fatal("Load 返回 nil")
	}
	out := buf.String()
	if !strings.Contains(out, "红字告警") || !strings.Contains(out, "gates.us_open_block") {
		t.Fatalf("坏窗口串必须打红字告警, got %q", out)
	}
	if strings.Contains(out, "gates.night_mom24_hours") {
		t.Fatalf("好串不应告警, got %q", out)
	}
	// 全好串零告警
	buf.Reset()
	p2 := filepath.Join(dir, "ok.json")
	if err := os.WriteFile(p2, []byte(`{"gates": {"us_open_block": "21:20-23:00", "us_open_stock_block": "00:00-24:00"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p2); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("好串不应有告警日志, got %q", buf.String())
	}
}
