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
		{"强单(0.25<0.32)给强档", "LR_mtf7b", 0.25, 2.5},
		{"边界含等号(0.32)算强单", "LR_mtf7b", 0.32, 2.5},
		{"刚过线(0.321)不覆盖", "LR_mtf7b", 0.321, 0},
		{"弱单(0.35)不覆盖", "LR_mtf7b", 0.35, 0},
		{"极弱(0.9)不覆盖", "LR_mtf7b", 0.9, 0},
		{"非LR策略强分也不分层", "extreme_dip_long", 0.10, 0},
		{"手动/空策略不分层", "", 0.10, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := TrailArmForScore(c.strategy, c.score); got != c.want {
				t.Fatalf("TrailArmForScore(%q, %v)=%v want %v", c.strategy, c.score, got, c.want)
			}
		})
	}
}

func TestTrailArmForScore_未配置关闭(t *testing.T) {
	t.Setenv("TRAIL_P_SPLIT", "")
	t.Setenv("TRAIL_ARM_PCT_STRONG", "")
	if got := TrailArmForScore("LR_mtf7b", 0.10); got != 0 {
		t.Fatalf("未配置应关闭分层, got %v", got)
	}
	t.Setenv("TRAIL_P_SPLIT", "0.32")
	if got := TrailArmForScore("LR_mtf7b", 0.10); got != 0 {
		t.Fatalf("STRONG 未配置应关闭分层, got %v", got)
	}
	t.Setenv("TRAIL_P_SPLIT", "0")
	t.Setenv("TRAIL_ARM_PCT_STRONG", "2.5")
	if got := TrailArmForScore("LR_mtf7b", 0.10); got != 0 {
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
