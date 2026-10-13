package trade

import (
	"testing"
	"time"

	"quant-engine/signal"
)

// TestOpenOutcome_早退也带回意图值
//
// 早退路径（满仓/冷却/黑名单）也必须返回可用的 OpenOutcome，
// 否则调用方拿零值会把日志打成「0张 0x」。
func TestOpenOutcome_早退也带回意图值(t *testing.T) {
	sig := &signal.Signal{Symbol: "X-USDT-SWAP", Direction: "sell", SLPct: 4, TPPct: 3}

	cases := []struct {
		name  string
		setup func(e *Executor)
	}{
		{"满仓", func(e *Executor) {
			e.maxPos = 1
			e.positions["OCCUPY-USDT-SWAP"] = &Position{Symbol: "OCCUPY-USDT-SWAP", Filled: true}
		}},
		{"已有持仓", func(e *Executor) {
			e.positions[sig.Symbol] = &Position{Symbol: sig.Symbol, Filled: true}
		}},
		{"冷却中", func(e *Executor) {
			e.cooldowns[sig.Symbol] = time.Now().Add(10 * time.Minute)
		}},
		{"黑名单", func(e *Executor) {
			e.blacklist[sig.Symbol] = time.Now().Add(1 * time.Hour)
		}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := &Executor{
				positions: map[string]*Position{},
				cooldowns: map[string]time.Time{},
				blacklist: map[string]time.Time{},
				maxPos:    4,
			}
			c.setup(e)

			out, err := e.OpenPosition(sig, 14, 7.5, 4, 3, 100, 0)
			if err == nil {
				t.Fatalf("%s 应报错", c.name)
			}
			if out.Size != 7.5 || out.Leverage != 14 || out.SLPct != 4 {
				t.Fatalf("早退时应回填意图值 {7.5 14 4}，实际 %+v", out)
			}
		})
	}
}

// TestApplyOpenLeverageCap_ONE事故回归 [2026-10-13] 降杠杆不许白扔火力。
//
//	ONE 实测: 风险闸后 486 张(名义$80, 最坏亏$9.62=预算顶格), 10x→4x 封顶。
//	旧口径保证金恒定缩到 194 张(名义$32) → 风险预算只用 40%, 白扔六成火力。
//	新口径三场景:
//	  ① 风险闸砍过的尺寸, 预算放得下 → 名义不变(486 张, 保证金升到 $20)
//	  ② 预算派生尺寸(未经风险闸) → 砍到预算 = 与旧口径同值(59102 防护保留)
//	  ③ 预算未知 → 旧口径保证金恒定兜底
func TestApplyOpenLeverageCap_ONE事故回归(t *testing.T) {
	// 场景①: 风险闸尺寸 486 张, 预算 $32.65 可容 792 张@4x → 保持名义
	lev, sz, capped := applyOpenLeverageCap(10, 486, 8.0, 0.05, 32.65, 0.001648, 100)
	if !capped || lev != 4 {
		t.Fatalf("应 10x→4x 封顶: lev=%d capped=%v", lev, capped)
	}
	if sz > 486.5 || sz < 485.5 {
		t.Fatalf("场景① 预算放得下应保持 486 张(名义不变), got %v", sz)
	}
	// 场景②: 预算派生尺寸 1981 张@10x(保证金=$32.65), 封顶 4x → 砍到预算 792.5 张
	lev2, sz2, capped2 := applyOpenLeverageCap(10, 1981, 8.0, 0.05, 32.65, 0.001648, 100)
	if !capped2 || lev2 != 4 {
		t.Fatalf("应 10x→4x 封顶: lev=%d capped=%v", lev2, capped2)
	}
	if sz2 > 794 || sz2 < 790 {
		t.Fatalf("场景② 预算放不下应砍到预算 ≈792.5 张(与旧口径同值), got %v", sz2)
	}
	// 场景③: 预算未知 → 旧口径保证金恒定 486×4/10=194.4 张兜底
	_, sz3, _ := applyOpenLeverageCap(10, 486, 8.0, 0.05, 0, 0.001648, 100)
	if sz3 > 195.5 || sz3 < 193.5 {
		t.Fatalf("场景③ 预算未知应旧口径 ≈194.4 张兜底, got %v", sz3)
	}
	// 不变量: 任何场景返回尺寸 ≤ 传入尺寸(最坏亏损永不超过风险闸)
	if sz > 486 || sz2 > 1981 || sz3 > 486 {
		t.Fatalf("不变量破了: 返回尺寸不得超过风险闸尺寸")
	}
}
