package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ============================================================================
// 2026-11-19 出场价源分离 (TRAIL/止盈用 last, 止损判定与浮盈展示用 markPx)
//
// 事故背景: 实盘首日 19:35 UVXY 同一秒
//   定时轮(markPx=20.46) 算出浮盈 0.81% → 远低于 TRAIL 1.25% 启动线
//   WS tick(last≈20.36)  算出浮盈 1.25% → 启动并平仓, 落袋 +3.94%
// 两条路径混用同一份 trailStep 状态: 30秒轮喂 markPx 会把 TrailBest 往"公允价"方向拽,
// WS 每秒多次喂 last。薄盘美股代币实测两价差 0.3-0.5%, 足以决定启动/不启动。
//
// 契约(改这处必读):
//   止损判定 + 浮盈展示  → px       = markPx (对齐 OKX OCO slTriggerPxType="mark")
//   TRAIL 判定           → trailPx  = WS last(对齐市价平仓成交价 + 影子仓口径)
//   止盈判定             → tpPx     = WS last(对齐 OKX OCO tpTriggerPxType="last")
// ============================================================================

// TestTrailDecide_价源不同则裁定不同 —— 证明价源不是可选优化, 是会翻转结论的变量。
func TestTrailDecide_价源不同则裁定不同(t *testing.T) {
	const entry, arm, gap = 100.0, 1.25, 0.1
	// 注意 armed 必须用【更新前】的 best(防同 tick 因果), 所以武装至少要两个 tick:
	// 第一 tick 只把 best 打到新低, 第二 tick 才按 prevBest 判是否过线。

	// ---- A) last 路径: 做空, 价格回落到 98.6(浮盈 1.42%) ----
	bestA, armed1, _, _ := trailDecide("sell", entry, 0, false, 98.6, arm, gap)
	if armed1 {
		t.Fatal("第一 tick 不该武装(armed 用的是更新前 best=entry)")
	}
	_, armedA, lvlA, hitA := trailDecide("sell", entry, bestA, armed1, 99.0, arm, gap)
	if !armedA {
		t.Fatalf("last 路径必须武装: best=98.6 → 浮盈 1.42%% ≥ 1.25%% (对应 11-19 UVXY +3.94%%)")
	}
	if !hitA || lvlA <= 0 {
		t.Fatalf("last 路径武装后 price=99.0 应越过 lvl=%.4f 触发平仓", lvlA)
	}

	// ---- B) mark 路径: 同一仓, 标记价只回到 100.5(浮盈 0.50%) ----
	bestB, armedB1, _, _ := trailDecide("sell", entry, 0, false, 100.5, arm, gap)
	if armedB1 {
		t.Fatal("mark 路径浮盈 0.50%% 不该武装")
	}
	_, armedB2, _, hitB := trailDecide("sell", entry, bestB, armedB1, 100.5, arm, gap)
	if armedB2 || hitB {
		t.Fatalf("mark 路径永远够不到 1.25%% 启动线(实际最高 0.50%%), 不该武装/触发")
	}
}

// TestCheckPositionPriceEx_三价签名与接线 —— 源码结构断言(本项目 deploy_check 同款风格)。
// 防回退: 有人把 TRAIL 改回 px(markPx) 或删掉 trailPx 参数, 这里直接红。
func TestCheckPositionPriceEx_三价签名与接线(t *testing.T) {
	root := filepath.Dir(mustWd(t))
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("读 %s 失败: %v", rel, err)
		}
		return string(b)
	}

	mon := read("engine/engine_monitor.go")
	prc := read("engine/engine_price.go")

	// 1) 三价入口必须存在
	if !strings.Contains(mon, "func (e *Engine) checkPositionPriceEx(pos *trade.Position, px, trailPx, tpPx float64)") {
		t.Fatal("checkPositionPriceEx 三价签名丢失 —— 价源分离被回退")
	}
	// 2) 实盘 TRAIL 必须吃 trailPx, 不许吃 px
	if !strings.Contains(mon, "e.trailStep(pos, trailPx)") {
		t.Fatal("实盘 TRAIL 未使用 trailPx —— 又回到 markPx 口径")
	}
	if strings.Contains(mon, "e.trailStep(pos, px)") {
		t.Fatal("发现 e.trailStep(pos, px): TRAIL 被改回标记价口径")
	}
	// 3) 止盈必须吃 tpPx
	if !strings.Contains(mon, `pos.Side == "buy" && tpPx >= pos.TakeProfit`) ||
		!strings.Contains(mon, `pos.Side == "sell" && tpPx <= pos.TakeProfit`) {
		t.Fatal("L1止盈未使用 tpPx —— 与 OCO tpTriggerPxType=last 不一致")
	}
	// 4) 止损判定 + 浮盈展示必须仍吃 px(markPx), 不许被一起改掉
	if !strings.Contains(mon, `pos.Side == "buy" && px <= pos.StopLoss`) ||
		!strings.Contains(mon, `pos.Side == "sell" && px >= pos.StopLoss`) {
		t.Fatal("插针保护的止损穿越判定必须用 px(markPx), 对齐 OCO slTriggerPxType=mark")
	}
	// 5) 定时轮接线: 止损传 md.Price(markPx), TRAIL/止盈传 trailPx(last)
	if !strings.Contains(prc, "e.checkPositionPriceEx(&posCopy, md.Price, trailPx, trailPx)") {
		t.Fatal("checkL1Stops 未按三价接线(md.Price + trailPx)")
	}
	if !strings.Contains(prc, "if ws := e.freshPrice(sym); ws != nil && ws.Price > 0 {") {
		t.Fatal("checkL1Stops 取 WS last 的兜底缺失")
	}
}

func mustWd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}
