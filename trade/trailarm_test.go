package trade

import (
	"encoding/json"
	"testing"
)

// [2026-11-07 p分层TRAIL] 分层逻辑钉口径: 边界/未配置/非LR策略/持久化。

func TestTrailArmForScore(t *testing.T) {
	t.Setenv("TRAIL_P_SPLIT", "0.32")
	t.Setenv("TRAIL_ARM_PCT_STRONG", "2.5")
	cases := []struct {
		name     string
		strategy string
		score    float64
		want     float64
	}{
		// ⚠️ score = conf = 1-p(引擎 NewSignal 传 conf)。p<=0.32 的强空 ⟺ conf>=0.68。
		{"强单 conf0.75(p=0.25≤0.32)给强档", "LR_mtf7b", 0.75, 2.5},
		{"边界含等号 conf0.68(p=0.32)算强单", "LR_mtf7b", 0.68, 2.5},
		{"实盘样本 BLEND conf0.6842(p=0.3158)强档", "LR_mtf7b", 0.6842, 2.5},
		{"刚过线 conf0.6799(p=0.3201)不覆盖", "LR_mtf7b", 0.6799, 0},
		{"门槛线弱单 conf0.64(p=0.36)不覆盖", "LR_mtf7b", 0.64, 0},
		{"弱单 conf0.55(p=0.45)不覆盖", "LR_mtf7b", 0.55, 0},
		{"非LR策略强conf也不分层", "extreme_dip_long", 0.90, 0},
		{"手动/空策略不分层", "", 0.90, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := TrailArmForScore(c.strategy, c.score); got != c.want {
				t.Fatalf("TrailArmForScore(%q, %v)=%v want %v", c.strategy, c.score, got, c.want)
			}
		})
	}
}

// TestStrongLRShort 强空判定唯一出处钉口径: p=1-score<=split 含边界, 仅LR, split<=0 关闭。
// [2026-11-23 相关闸豁免] 与 TrailArmForScore 共用本核心, 防止第二套 score/p 转换漂移(11-07 事故)。
func TestStrongLRShort(t *testing.T) {
	cases := []struct {
		name     string
		strategy string
		score    float64
		split    float64
		want     bool
	}{
		// score=conf=1-p; 强空 ⟺ p<=split。
		{"边界含等号 conf0.68(p=0.32)", "LR_mtf7b", 0.68, 0.32, true},
		{"刚过线 conf0.6799(p=0.3201)", "LR_mtf7b", 0.6799, 0.32, false},
		{"实盘 BLEND conf0.6842(p=0.3158)", "LR_mtf7b", 0.6842, 0.32, true},
		{"强 conf0.90(p=0.10)", "LR_mtf7b", 0.90, 0.32, true},
		{"弱 conf0.64(p=0.36)", "LR_mtf7b", 0.64, 0.32, false},
		{"非LR策略强conf不豁免", "extreme_dip_long", 0.90, 0.32, false},
		{"手动/空策略不豁免", "", 0.90, 0.32, false},
		{"split=0 关闭", "LR_mtf7b", 0.90, 0, false},
		{"split负 关闭", "LR_mtf7b", 0.90, -0.32, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := StrongLRShort(c.strategy, c.score, c.split); got != c.want {
				t.Fatalf("StrongLRShort(%q, %v, %v)=%v want %v", c.strategy, c.score, c.split, got, c.want)
			}
		})
	}
}

func TestTrailArmForScore_未配置关闭(t *testing.T) {
	t.Setenv("TRAIL_P_SPLIT", "")
	t.Setenv("TRAIL_ARM_PCT_STRONG", "")
	if got := TrailArmForScore("LR_mtf7b", 0.90); got != 0 {
		t.Fatalf("未配置应关闭分层, got %v", got)
	}
	t.Setenv("TRAIL_P_SPLIT", "0.32")
	if got := TrailArmForScore("LR_mtf7b", 0.90); got != 0 {
		t.Fatalf("STRONG 未配置应关闭分层, got %v", got)
	}
	t.Setenv("TRAIL_P_SPLIT", "0")
	t.Setenv("TRAIL_ARM_PCT_STRONG", "2.5")
	if got := TrailArmForScore("LR_mtf7b", 0.90); got != 0 {
		t.Fatalf("SPLIT=0 应关闭分层, got %v", got)
	}
}

// TestTrailArmPct_持久化 持仓落盘(shadow_state json)必须带走本仓档位,
// 重启恢复后强单不得退回全局档; 旧档缺字段=0=全局档(向后兼容)。
func TestTrailArmPct_持久化(t *testing.T) {
	p := Position{Symbol: "X-USDT-SWAP", Side: "sell", TrailArmPct: 2.5}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var q Position
	if err := json.Unmarshal(b, &q); err != nil {
		t.Fatal(err)
	}
	if q.TrailArmPct != 2.5 {
		t.Fatalf("TrailArmPct round-trip=%v want 2.5", q.TrailArmPct)
	}
	// 旧版 state 文件(无该字段)反序列化 → 0 → trailStep 回退全局档
	var old Position
	if err := json.Unmarshal([]byte(`{"Symbol":"Y","Side":"sell"}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.TrailArmPct != 0 {
		t.Fatalf("旧档缺字段应得 0, got %v", old.TrailArmPct)
	}
}
