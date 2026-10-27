package engine

import (
	"math"
	"testing"
)

// TestTrailDecide_Short 空头追踪止损逐项钉口径。
// 参数固定 ARM=1.5% GAP=0.2%, 入场 100。
func TestTrailDecide_Short(t *testing.T) {
	const (
		entry = 100.0
		arm   = 1.5
		gap   = 0.2
	)
	cases := []struct {
		name      string
		best      float64
		armed     bool
		price     float64
		wantBest  float64
		wantArmed bool
		wantLvl   float64
		wantHit   bool
		why       string
	}{
		{"首tick不armed", 0, false, 98.0, 98.0, false, 98.196, false,
			"best<=0 时以 entry 充当 prev(对齐回测第0根 prev=e), 100/100-1=0 < 1.5"},
		{"跌1.5%后次tick启动", 98.0, false, 98.0, 98.0, true, 98.196, false,
			"armed 用旧best: 100/98-1=2.04% >= 1.5; price 等于best, 未达lvl"},
		{"反弹到lvl触发", 98.0, true, 98.5, 98.0, true, 98.196, true,
			"98.5 >= 98*(1.002)=98.196"},
		{"反弹差一点不触发", 98.0, true, 98.1, 98.0, true, 98.196, false,
			"98.1 < 98.196"},
		{"创新低不触发(线同步下移)", 98.0, true, 97.5, 97.5, true, 97.695, false,
			"newBest=97.5, lvl=97.5*1.002=97.695; price=97.5 低于lvl, 不可自触发"},
		{"新低后反弹触发", 97.5, true, 97.8, 97.5, true, 97.695, true,
			"97.8 >= 97.695"},
		{"armed后即使未达ARM也保持", 97.0, true, 97.0, 97.0, true, 97.194, false,
			"armed=true 不再重算, 只等反弹到 lvl"},
		{"未armed时价格等于entry", 0, false, 100.0, 100.0, false, 100.2, false,
			"原地不动"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			best, armed, lvl, hit := trailDecide("sell", entry, c.best, c.armed, c.price, arm, gap)
			if math.Abs(best-c.wantBest) > 1e-9 {
				t.Fatalf("best=%v want %v (%s)", best, c.wantBest, c.why)
			}
			if armed != c.wantArmed {
				t.Fatalf("armed=%v want %v (%s)", armed, c.wantArmed, c.why)
			}
			if math.Abs(lvl-c.wantLvl) > 1e-9 {
				t.Fatalf("lvl=%v want %v (%s)", lvl, c.wantLvl, c.why)
			}
			if hit != c.wantHit {
				t.Fatalf("hit=%v want %v (%s)", hit, c.wantHit, c.why)
			}
		})
	}
}

// TestTrailDecide_Long 多头镜像。
func TestTrailDecide_Long(t *testing.T) {
	const (
		entry = 100.0
		arm   = 1.5
		gap   = 0.2
	)
	cases := []struct {
		name      string
		best      float64
		armed     bool
		price     float64
		wantBest  float64
		wantArmed bool
		wantLvl   float64
		wantHit   bool
	}{
		{"首tick不armed", 0, false, 102.0, 102.0, false, 101.796, false},
		{"涨1.5%后次tick启动", 102.0, false, 102.0, 102.0, true, 101.796, false},
		{"回落触发", 102.0, true, 101.7, 102.0, true, 101.796, true},
		{"回落差一点", 102.0, true, 101.85, 102.0, true, 101.796, false},
		{"创新高不触发", 102.0, true, 103.0, 103.0, true, 102.794, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			best, armed, lvl, hit := trailDecide("buy", entry, c.best, c.armed, c.price, arm, gap)
			if math.Abs(best-c.wantBest) > 1e-9 || armed != c.wantArmed ||
				math.Abs(lvl-c.wantLvl) > 1e-9 || hit != c.wantHit {
				t.Fatalf("got best=%v armed=%v lvl=%v hit=%v; want best=%v armed=%v lvl=%v hit=%v",
					best, armed, lvl, hit, c.wantBest, c.wantArmed, c.wantLvl, c.wantHit)
			}
		})
	}
}

// TestTrailDecide_Disabled 参数为 0 必须是完全无副作用(现役行为不变)。
func TestTrailDecide_Disabled(t *testing.T) {
	for _, tc := range []struct{ arm, gap, entry float64 }{
		{0, 0.2, 100}, {1.5, 0, 100}, {0, 0, 100}, {1.5, 0.2, 0}, {1.5, 0.2, -1},
	} {
		best, armed, lvl, hit := trailDecide("sell", tc.entry, 0, false, 90, tc.arm, tc.gap)
		if hit || armed || lvl != 0 || best != 0 {
			t.Fatalf("arm=%v gap=%v entry=%v 应完全关闭, got best=%v armed=%v lvl=%v hit=%v",
				tc.arm, tc.gap, tc.entry, best, armed, lvl, hit)
		}
	}
}

// TestTrailDecide_NoSelfTrigger 止损线不可能被当 tick 自身触发:
// 空头创新低时 price==newBest, lvl>newBest, 必然 price<lvl。
// 这条钉住"lvl 用更新后的 best 也不会自触发"这一数学性质, 防未来改动引入自触发。
func TestTrailDecide_NoSelfTrigger(t *testing.T) {
	entry := 100.0
	for i := 1; i <= 299; i++ {
		best := entry * float64(300-i) / 300.0 // 一路下跌 (i<=299 保证 best>0; best<=0 是"未初始化"哨兵)
		_, _, lvl, hit := trailDecide("sell", entry, best, true, best, 1.5, 0.2)
		if hit {
			t.Fatalf("创新低 best=%v 不应自触发 (lvl=%v)", best, lvl)
		}
		if !(lvl > best) {
			t.Fatalf("空头 lvl(%v) 必须高于 best(%v)", lvl, best)
		}
	}
	for i := 1; i <= 300; i++ {
		best := entry * (1 + float64(i)/300.0)
		_, _, lvl, hit := trailDecide("buy", entry, best, true, best, 1.5, 0.2)
		if hit {
			t.Fatalf("创新高 best=%v 不应自触发 (lvl=%v)", best, lvl)
		}
		if !(lvl < best) {
			t.Fatalf("多头 lvl(%v) 必须低于 best(%v)", lvl, best)
		}
	}
}

// TestTrailCfg_EnvRead 参数从环境变量读, 缺省为 0 (关闭)。
func TestTrailCfg_EnvRead(t *testing.T) {
	// 注意: trailCfg 用 sync.Once, 同进程只读一次。此测试只验证缺省值语义:
	// 若测试环境未设置变量, 必须得到 (0,0) —— 即默认关闭。
	arm, gap := trailCfg()
	if arm != 0 || gap != 0 {
		t.Fatalf("未设置环境变量时应为 (0,0), got (%v,%v)", arm, gap)
	}
}