package lr_short

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// TestV4BlendArithmetic 集成算术 parity: Go 的 0.5*(sigmoidA+sigmoidV4) 必须与 Python 一致。
// 系数取自真实包(SOL-USDT-SWAP)。期望值由 Python 用同一组 feats7/f4 算出:
//
//	pA=0.505895890710 pV4=0.497570153879 → blend=0.501733022294
func TestV4BlendArithmetic(t *testing.T) {
	f7 := [7]float64{0.31, -0.72, 55.4, 0.87, 0.004, -0.011, 0.002}
	f4 := [7]float64{1.42, -0.88, 0.35, -0.61, 0.77, 1.05, -0.42}
	wA := []float64{-0.035461, -0.014364, 0.004722, 0.008725, -0.011569, 0.01748, -0.006254}
	bA := -0.244703
	wV := []float64{-0.029264, -0.031226, 0.003733, -0.166901, -0.016206, 0.013801, -0.004523,
		0.028036, 0.061019, -0.000329, 0.006871, -0.00984, -0.016083, 0.038319}
	bV := -0.025759

	zA := bA
	for i := 0; i < 7; i++ {
		zA += wA[i] * f7[i]
	}
	pA := sigmoidStable(zA)
	zV := bV
	for i := 0; i < 7; i++ {
		zV += wV[i] * f7[i]
		zV += wV[7+i] * f4[i]
	}
	pV := sigmoidStable(zV)
	got := 0.5 * (pA + pV)
	want := 0.501733022294
	if math.Abs(got-want) > 1e-11 {
		t.Fatalf("blend 算术不匹配: got=%.12f want=%.12f (pA=%.12f pV=%.12f)", got, want, pA, pV)
	}
	if math.Abs(pA-0.505895890710) > 1e-11 {
		t.Fatalf("pA 不匹配: %.12f", pA)
	}
	if math.Abs(pV-0.497570153879) > 1e-11 {
		t.Fatalf("pV4 不匹配: %.12f", pV)
	}
}

// TestV4PackRejectsWrongDim 非 14 维的包必须被拒绝(曾静默用 12 维算出垃圾分)
func TestV4PackRejectsWrongDim(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bad.json")
	body := map[string]interface{}{
		"extra": "v4",
		"models": map[string]interface{}{
			"X-USDT-SWAP": map[string]interface{}{"w": make([]float64, 12), "b": 0.0},
		},
	}
	b, _ := json.Marshal(body)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadV4Pack(p); err == nil {
		t.Fatal("12 维包应被拒绝加载, 实际成功了")
	}
}

// TestV4PackGood 14 维包应加载成功且能预测
func TestV4PackGood(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ok.json")
	body := map[string]interface{}{
		"extra": "v4",
		"models": map[string]interface{}{
			"X-USDT-SWAP": map[string]interface{}{"w": make([]float64, 14), "b": 0.0},
		},
	}
	b, _ := json.Marshal(body)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	pk, err := LoadV4Pack(p)
	if err != nil {
		t.Fatalf("14 维包应能加载: %v", err)
	}
	if pk.Count() != 1 {
		t.Fatalf("Count=%d", pk.Count())
	}
	got, ok := pk.Predict("X-USDT-SWAP", [7]float64{}, [7]float64{})
	if !ok || math.Abs(got-0.5) > 1e-12 {
		t.Fatalf("全零系数应得 0.5, got=%.12f ok=%v", got, ok)
	}
}