package engine

import (
	"os"
	"strings"
	"testing"
)

// TestTrailStepWritesShadowTable [2026-11-24] trailStep 写状态必须按 pos.Shadow 分派目标表。
//
// 事故: 分表后 e.positions 只装实盘、影子在 e.shadowPos, 而 trailStep 用 UpdatePositionField
// (只查 e.positions) 写 TrailBest/TrailArmed → 影子仓永远写不进 → API 上四个仓全
// trailBest=0 / trailArmed=false, 峰值 +4.63% 却"待机", TRAIL 全程不工作, 只能靠 SL/超时出场。
// 同函数第 151 行的落盘分支早就判过 pos.Shadow(SaveShadowPosState), 只有内存写入漏了。
func TestTrailStepWritesShadowTable(t *testing.T) {
	b, err := os.ReadFile("trail.go")
	if err != nil {
		t.Fatalf("读 trail.go: %v", err)
	}
	src := string(b)
	i := strings.Index(src, "func (e *Engine) trailStep(")
	if i < 0 {
		t.Fatalf("找不到 trailStep")
	}
	seg := src[i:]
	if k := strings.Index(seg, "func (e *Engine) trailDecide"); k > 0 {
		seg = seg[:k]
	}
	if !strings.Contains(seg, "UpdateShadowPositionField") {
		t.Errorf("trailStep 未分派到 UpdateShadowPositionField —— 影子 TrailBest/TrailArmed 写不进 shadowPos")
	}
	if !strings.Contains(seg, "if pos.Shadow {") {
		t.Errorf("trailStep 缺少 pos.Shadow 分支")
	}
	// 影子落盘分支也必须保留(两处必须同时存在, 只做一半就是本次事故)
	if !strings.Contains(seg, "SaveShadowPosState()") {
		t.Errorf("trailStep 缺少影子状态落盘 SaveShadowPosState()")
	}
}
