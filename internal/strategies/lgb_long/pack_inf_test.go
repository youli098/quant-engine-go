package lgb_long

import (
	"math"
	"testing"
)

// ---------------------------------------------------------------------------
// 2-4 推理时 Inf 必须按 missing 处理
// ---------------------------------------------------------------------------
//
// LightGBM 对 missing(缺失) 的语义是走 default_left。NaN 已经在旧代码里按
// missing 处理，但 Inf 没有：+Inf 参与 "<=" 比较恒为假、-Inf 恒为真，
// 两边都能"正常"走下去，输出一个看起来合法的概率 —— 错得无声无息。

// TestPredictInf走missing分支
//
// 构造: split_feature=0, threshold=0, default_left=true,
//   左叶=+100(极端看多), 右叶=-100(极端看空)。
//   - feats[0]=NaN  → 走 default_left → 左叶 +100
//   - feats[0]=+Inf → 若按 missing 处理, 同样走左叶 +100
//     (若按数值比较, +Inf <= 0 为假 → 右叶 -100, 结论完全相反)
func TestPredictInf走missing分支(t *testing.T) {
	tree := splitNode(0, 0, true,
		leaf(100),  // 左叶
		leaf(-100), // 右叶
	)
	nanCase, _ := predictLGBNode(tree, []float64{math.NaN()})
	infCase, _ := predictLGBNode(tree, []float64{math.Inf(1)})
	ninfCase, _ := predictLGBNode(tree, []float64{math.Inf(-1)})

	if nanCase != 100 {
		t.Fatalf("NaN 应走 default_left 左叶(100)，实际 %v", nanCase)
	}
	if infCase != 100 {
		t.Fatalf("+Inf 必须与 NaN 同路径(走 missing→左叶100)，实际 %v", infCase)
	}
	if ninfCase != 100 {
		t.Fatalf("-Inf 必须与 NaN 同路径(走 missing→左叶100)，实际 %v", ninfCase)
	}
}

// TestPredict正常数值仍按阈值分流 防止把"所有值都当 missing"修过头
func TestPredict正常数值仍按阈值分流(t *testing.T) {
	tree := splitNode(0, 0, true, leaf(100), leaf(-100))
	above, _ := predictLGBNode(tree, []float64{1.0})  // 1 <= 0 为假 → 右叶
	below, _ := predictLGBNode(tree, []float64{-1.0}) // -1 <= 0 为真 → 左叶
	if above != -100 {
		t.Fatalf("1.0 应走右叶(-100)，实际 %v", above)
	}
	if below != 100 {
		t.Fatalf("-1.0 应走左叶(100)，实际 %v", below)
	}
}

// TestPredictDefaultRight时Inf走右 另一侧对称验证
func TestPredictDefaultRight时Inf走右(t *testing.T) {
	tree := splitNode(0, 0, false, leaf(100), leaf(-100))
	v, _ := predictLGBNode(tree, []float64{math.Inf(1)})
	if v != -100 {
		t.Fatalf("default_left=false 时 +Inf 应走右叶(-100)，实际 %v", v)
	}
}
