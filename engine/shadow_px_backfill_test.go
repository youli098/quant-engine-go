package engine

import (
	"os"
	"strings"
	"testing"
)

// TestShadowPriceBackfilledIntoSnapshotMap [2026-11-24] 影子币的价格必须回填进 ShadowSnapshot 的 px 表。
//
// 实测事故: 用户报"影子持仓价格在浮动, 但影子总账没有变"。查: /api/positions 的
// shadow.equity 是已实现, unrealized 恒 0 — 因为 px 表只按实盘 symbol 构建(GetPositions),
// 影子币查不到价 → ShadowSnapshot 里 `if pr, ok := px[s]; ok` 永远 false → Unrealized 不加。
// 逐笔 pnlPct 正常(posView 单独取价兜底) 掩盖了这个 bug。
func TestShadowPriceBackfilledIntoSnapshotMap(t *testing.T) {
	b, err := os.ReadFile("engine_api.go")
	if err != nil {
		t.Fatalf("读 engine_api.go: %v", err)
	}
	src := string(b)

	iShadow := strings.Index(src, "shadowAll := e.executor.GetShadowPositions()")
	iSnap := strings.LastIndex(src, "ShadowSnapshot(px)")
	if iShadow < 0 || iSnap < 0 {
		t.Fatalf("找不到锚点: shadowAll=%d ShadowSnapshot=%d", iShadow, iSnap)
	}
	// shadowAll 必须在最后一个 ShadowSnapshot(px) 之前(文件里有多个调用点)
	if iShadow > iSnap {
		t.Fatalf("shadowAll 在 ShadowSnapshot 之后 —— 价格来不及回填")
	}
	seg := src[iShadow:iSnap]
	if !strings.Contains(seg, "px[sym] = sp") {
		t.Errorf("影子币价格没有回填进 px 表 —— 影子 unrealized 会恒为 0(总账不随浮盈变)")
	}
}
