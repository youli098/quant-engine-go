package engine

import (
	"math"
	"testing"
)

// TestTrailDecideRel_空单 盈利回撤核心口径: 空单平仓线 = 开仓价 × (1 − 峰值×(1−rel)/100)
//
//	峰值 = (entry − best)/entry×100    （分母是开仓价）
//	入场 100、峰值 2% → 保留 1.4% → 平仓线 98.60（价格回到 98.60 以上即平）
func TestTrailDecideRel_空单(t *testing.T) {
	const e = 100.0
	cases := []struct {
		name  string
		best  float64
		armed bool
		price float64
		want  bool
		wantL float64
	}{
		{"峰值2%_回吐1.45%_未破线", 98.0, true, 98.55, false, 98.60},
		{"峰值2%_回吐1.35%_破线", 98.0, true, 98.65, true, 98.60},
		{"峰值3%_回吐2.2%_未破线", 97.0, true, 97.80, false, 97.90},
		{"峰值3%_回吐2.05%_破线", 97.0, true, 97.95, true, 97.90},
		{"未武装_再深也不平", 98.0, false, 99.90, false, 0},
		{"峰值0(best=entry)_保护生效", 100.0, true, 100.0, false, 0},
	}
	for _, c := range cases {
		lvl, hit := trailDecideRel("sell", e, c.best, c.armed, c.price, 1.25, 0.30)
		if hit != c.want {
			t.Fatalf("%s: hit=%v want %v (lvl=%.4f)", c.name, hit, c.want, lvl)
		}
		if c.wantL > 0 && math.Abs(lvl-c.wantL) > 1e-9 {
			t.Fatalf("%s: lvl=%.6f want %.6f", c.name, lvl, c.wantL)
		}
	}
}

// TestTrailDecideRel_多单 多单平仓线 = 入场 × (1 + 峰值×0.7)
func TestTrailDecideRel_多单(t *testing.T) {
	lvl, hit := trailDecideRel("buy", 100, 102, true, 101.5, 1.25, 0.30)
	if hit {
		t.Fatalf("多单峰值2%% 回吐到1.5%% 不该平 (lvl=%.4f)", lvl)
	}
	if math.Abs(lvl-101.4) > 1e-9 {
		t.Fatalf("多单 lvl=%.6f want 101.4", lvl)
	}
	if _, hit2 := trailDecideRel("buy", 100, 102, true, 101.35, 1.25, 0.30); !hit2 {
		t.Fatal("多单跌破 101.4 应触发")
	}
}

// TestTrailDecideRel_峰值不足武装线 历史遗留 armed=true 但峰值不足时必须不动作,
// 否则"峰值0 → 底线0 → 保本秒平"会把刚开的仓瞬间打掉。
func TestTrailDecideRel_峰值不足武装线(t *testing.T) {
	if _, hit := trailDecideRel("sell", 100, 99.0, true, 99.9, 1.25, 0.30); hit {
		t.Fatal("峰值 1.0% < 武装线 1.25% 却触发了")
	}
	if _, hit := trailDecideRel("sell", 100, 98.8, true, 99.95, 1.25, 0.30); hit {
		t.Fatal("峰值 1.2% 仍不足武装线 1.25%, 不该触发")
	}
}

// TestTrailDecideRel_强单2.5 强单 arm=2.5: 峰值 2.4% 不动作, 2.6% 才武装
func TestTrailDecideRel_强单(t *testing.T) {
	if _, hit := trailDecideRel("sell", 100, 97.6, true, 97.7, 2.5, 0.30); hit {
		t.Fatal("强单峰值 2.4% 未到 2.5 不该动作")
	}
	lvl, hit := trailDecideRel("sell", 100, 97.4, true, 98.2, 2.5, 0.30)
	if !hit {
		t.Fatalf("强单峰值 2.6%% 回到 98.2 (线 98.18) 应触发, lvl=%.4f", lvl)
	}
	if math.Abs(lvl-98.18) > 1e-9 {
		t.Fatalf("强单 lvl=%.6f want 98.18", lvl)
	}
}

// TestTrailDecide_abs兼容 确认改 rel 没有动到原来的 abs 语义(回归防线)
func TestTrailDecide_abs兼容(t *testing.T) {
	_, armed, lvl, hit := trailDecide("sell", 100, 98.0, false, 98.05, 1.25, 0.10)
	if !armed {
		t.Fatal("峰值 2% 应武装")
	}
	if math.Abs(lvl-98.098) > 1e-9 || hit {
		t.Fatalf("abs 线=%.4f hit=%v want 98.098/false", lvl, hit)
	}
}