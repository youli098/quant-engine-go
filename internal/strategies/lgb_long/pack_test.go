package lgb_long

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func writePack(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pack.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const minimalPackJSON = `{
  "version": "t",
  "feature_count": 34,
  "tree_count": 1,
  "best_thresholds": {"long": 0.5, "short": 0.0},
  "execution": {"sl_atr": 8, "sl_cap_pct": 8, "tp_atr": 24, "max_hold_min": 240, "stake": 0.1, "max_pos": 5},
  "trees": [{"tree_structure": {"leaf_value": 0.0}}]
}`

func leaf(v float64) *LightGBMTreeJSON {
	return &LightGBMTreeJSON{LeafValue: &v}
}

func splitNode(fi int, thr float64, defLeft bool, l, r *LightGBMTreeJSON) *LightGBMTreeJSON {
	return &LightGBMTreeJSON{
		SplitFeature: &fi, Threshold: &thr, DefaultLeft: defLeft,
		LeftChild: l, RightChild: r,
	}
}

// #29 FeatCount≤0 不得静默默认 34
func TestLoadFeatCountMissingFails(t *testing.T) {
	p := writePack(t, `{
	  "feature_count": 0,
	  "tree_count": 1,
	  "best_thresholds": {"long": 0.5},
	  "trees": [{"tree_structure": {"leaf_value": 0.0}}]
	}`)
	if _, err := LoadLGBLongPack(p); err == nil {
		t.Fatal("FeatCount<=0 must error, not silent default 34")
	}
}

// #32 TreeCount 与 len(Trees) 必须一致
func TestLoadTreeCountMismatchFails(t *testing.T) {
	p := writePack(t, `{
	  "feature_count": 34,
	  "tree_count": 2,
	  "best_thresholds": {"long": 0.5},
	  "trees": [{"tree_structure": {"leaf_value": 0.0}}]
	}`)
	if _, err := LoadLGBLongPack(p); err == nil {
		t.Fatal("tree_count != len(trees) must error")
	}
	p2 := writePack(t, `{
	  "feature_count": 34,
	  "tree_count": 0,
	  "best_thresholds": {"long": 0.5},
	  "trees": [{"tree_structure": {"leaf_value": 0.0}}]
	}`)
	if _, err := LoadLGBLongPack(p2); err == nil {
		t.Fatal("tree_count<=0 must error")
	}
}

func TestLoadMinimalPackOK(t *testing.T) {
	p, err := LoadLGBLongPack(writePack(t, minimalPackJSON))
	if err != nil {
		t.Fatal(err)
	}
	if p.FeatureCount() != 34 {
		t.Fatalf("feat=%d", p.FeatureCount())
	}
}

// #30 坏树节点不得 fail-open 返回 0
func TestPredictBadNodeNotFailOpen(t *testing.T) {
	bad := &LightGBMTreeJSON{} // 无 leaf 无子节点
	p := &LGBLongPack{FeatCount: 34, Trees: []struct {
		TreeStruct LightGBMTreeJSON `json:"tree_structure"`
	}{{TreeStruct: *bad}}}
	if _, ok := p.PredictLong(make([]float64, 34)); ok {
		t.Fatal("bad tree node must not fail-open with 0")
	}

	// 分裂节点缺 threshold
	var thr *float64
	badSplit := &LightGBMTreeJSON{SplitFeature: new(int), Threshold: thr, LeftChild: leaf(1), RightChild: leaf(-1)}
	p2 := &LGBLongPack{FeatCount: 34, Trees: []struct {
		TreeStruct LightGBMTreeJSON `json:"tree_structure"`
	}{{TreeStruct: *badSplit}}}
	if _, ok := p2.PredictLong(make([]float64, 34)); ok {
		t.Fatal("split node without threshold must not fail-open with 0")
	}
}

// #31 NaN 特征走 default_left
func TestPredictNaNUsesDefaultLeft(t *testing.T) {
	// fi=0 thr=0.5 default_left=true; 左叶 +1 右叶 -1
	tree := splitNode(0, 0.5, true, leaf(1), leaf(-1))
	p := &LGBLongPack{FeatCount: 34, Trees: []struct {
		TreeStruct LightGBMTreeJSON `json:"tree_structure"`
	}{{TreeStruct: *tree}}}
	feats := make([]float64, 34)
	feats[0] = math.NaN()
	got, ok := p.PredictLong(feats)
	if !ok {
		t.Fatal("NaN route must still predict")
	}
	want := 1.0 / (1.0 + math.Exp(-1)) // sigmoid(+1) = default_left
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("NaN must follow default_left: got=%.6f want=%.6f", got, want)
	}

	// default_left=false → 右叶 -1
	tree2 := splitNode(0, 0.5, false, leaf(1), leaf(-1))
	p2 := &LGBLongPack{FeatCount: 34, Trees: []struct {
		TreeStruct LightGBMTreeJSON `json:"tree_structure"`
	}{{TreeStruct: *tree2}}}
	got2, ok2 := p2.PredictLong(feats)
	if !ok2 {
		t.Fatal("predict must succeed")
	}
	want2 := 1.0 / (1.0 + math.Exp(1)) // sigmoid(-1)
	if math.Abs(got2-want2) > 1e-9 {
		t.Fatalf("NaN default_left=false must go right: got=%.6f want=%.6f", got2, want2)
	}
}
