package signal

// golden_parity_test.go — [P0-2 任务3] 推理层 golden parity 回归门禁。
//
// 背景: 历史上出过「特征层 parity 过、但推理层 skew」的事故 —— 特征向量逐位一致,
// 但 LoadLRPack 解析/系数取用/sigmoid 数值路径悄悄变了, 输出概率整体漂移, 信号翻转。
// 本测试把 Go 推理层(LoadLRPack + PredictLongLR)的输出概率固化进
// testdata/golden_lr.json, 后续任何推理层改动都必须逐值(误差<1e-9)对上 golden。
//
// 用法:
//	golden 校验:  go test ./signal/ -run TestGoldenLRParity
//	重录 golden:  go test ./signal/ -run TestGoldenLRParity -update
//	           (仅在有意更换模型包/推理公式时使用, 重录后须人工复核 diff)
//
// 说明: 任务描述写"覆盖 feat35 维", 但实际代码里 PredictLongLR 的输入是 [7]float64
// (mtf7b = z24/z96/rsi14/atr_ratio/mom4/mom24/mom72, 见 lr_pack.go 特征表);
// feat35/feat41 是 ML(LightGBM)特征层的维度(ml_feature.go), 与 LR 推理层无关。
// 以实际代码为准: golden 覆盖 LR 全部 7 维、5 组固定特征向量 × 3 币系数。
//
// 测试纯离线: 只读本地 model_pack_mtf7b.json + testdata/golden_lr.json, 零网络。

import (
	"encoding/json"
	"flag"
	"math"
	"os"
	"path/filepath"
	"testing"
)

var updateGolden = flag.Bool("update", false, "重录 testdata/golden_lr.json(仅在有意更换模型包/推理公式时使用)")

// goldenSymbols 覆盖大市值(ETH/BTC, 系数量级不同)+事故币 ONE, 全部必须在包内。
var goldenSymbols = []string{"BTC-USDT-SWAP", "ETH-USDT-SWAP", "ONE-USDT-SWAP"}

type goldenVec struct {
	Name  string
	Feats [7]float64
}

// goldenVectors 5 组固定特征向量, 覆盖 7 维特征的 0 值/典型值/正负极值/大数量级:
// sigmoid 在 |z| 大时走 z>35 / z<-35 截断分支的概率极低(系数都很小),
// 大数量级组用来盯住 w·x 累加顺序与浮点路径。
func goldenVectors() []goldenVec {
	return []goldenVec{
		{"all_zeros", [7]float64{0, 0, 0, 0, 0, 0, 0}},
		{"typical_mixed", [7]float64{1.2, -0.8, 55, 1.1, 0.3, -0.5, 0.2}},
		{"extreme_down", [7]float64{-2.5, -3.0, 20, 0.7, -1.2, -1.5, -0.9}},
		{"extreme_up", [7]float64{3.0, 2.2, 85, 1.6, 1.0, 1.4, 2.0}},
		{"large_magnitude", [7]float64{10, -10, 100, 10, -5, 5, -5}},
	}
}

type goldenCase struct {
	Name  string             `json:"name"`
	Feats [7]float64         `json:"feats"`
	Preds map[string]float64 `json:"preds"`
}

type goldenFile struct {
	Pack    string       `json:"pack"`
	Version string       `json:"pack_version"`
	Symbols []string     `json:"symbols"`
	Cases   []goldenCase `json:"cases"`
}

const goldenRelPath = "testdata/golden_lr.json"

// loadPackForGolden 定位模型包: go test 工作目录是 signal/, 包在仓库根(main.go 同款路径)。
func loadPackForGolden(t *testing.T) *LRPack {
	t.Helper()
	candidates := []string{
		filepath.Join("..", "model_pack_mtf7b.json"), // 仓库根, 与 main.go exeRelative 一致
		"model_pack_mtf7b.json",
		filepath.Join("..", "models", "model_pack_mtf7b.json"),
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		pack, err := LoadLRPack(p)
		if err != nil {
			t.Fatalf("LoadLRPack(%s): %v", p, err)
		}
		return pack
	}
	t.Fatalf("找不到 model_pack_mtf7b.json(试过 %v), golden parity 无法执行", candidates)
	return nil
}

func TestGoldenLRParity(t *testing.T) {
	pack := loadPackForGolden(t)
	for _, s := range goldenSymbols {
		if !pack.HasCoin(s) {
			t.Fatalf("golden 用币 %s 不在模型包内, 需重选 goldenSymbols", s)
		}
	}
	vecs := goldenVectors()
	gp := filepath.FromSlash(goldenRelPath)

	if *updateGolden {
		gf := goldenFile{
			Pack:    "model_pack_mtf7b.json",
			Version: pack.Version,
			Symbols: goldenSymbols,
			Cases:   make([]goldenCase, 0, len(vecs)),
		}
		for _, v := range vecs {
			gc := goldenCase{Name: v.Name, Feats: v.Feats, Preds: make(map[string]float64, len(goldenSymbols))}
			for _, s := range goldenSymbols {
				p, err := pack.PredictLongLR(s, v.Feats)
				if err != nil {
					t.Fatalf("PredictLongLR(%s, %s): %v", s, v.Name, err)
				}
				gc.Preds[s] = p
			}
			gf.Cases = append(gf.Cases, gc)
		}
		if err := os.MkdirAll(filepath.Dir(gp), 0o755); err != nil {
			t.Fatalf("建 testdata 目录: %v", err)
		}
		b, err := json.MarshalIndent(gf, "", "  ")
		if err != nil {
			t.Fatalf("序列化 golden: %v", err)
		}
		if err := os.WriteFile(gp, append(b, '\n'), 0o644); err != nil {
			t.Fatalf("写 %s: %v", gp, err)
		}
		t.Logf("golden 已重录: %s (pack_version=%s, %d组×%d币)", gp, pack.Version, len(gf.Cases), len(goldenSymbols))
		return
	}

	raw, err := os.ReadFile(gp)
	if err != nil {
		t.Fatalf("读 %s 失败(首次生成请跑: go test ./signal/ -run TestGoldenLRParity -update): %v", gp, err)
	}
	var gf goldenFile
	if err := json.Unmarshal(raw, &gf); err != nil {
		t.Fatalf("解析 %s: %v", gp, err)
	}
	if gf.Version != pack.Version {
		t.Fatalf("模型包版本漂移: golden=%s 当前=%s —— 若为有意换包, 请跑 -update 并人工复核 diff",
			gf.Version, pack.Version)
	}
	if len(gf.Cases) != len(vecs) {
		t.Fatalf("golden 用例数 %d != 代码内固定向量数 %d, 特征向量被改动过? 请跑 -update 重录并复核", len(gf.Cases), len(vecs))
	}

	const tol = 1e-9 // 推理层回归门禁: float64 同公式应逐位一致, 1e-9 是防抖余量
	for i, gc := range gf.Cases {
		v := vecs[i]
		if gc.Name != v.Name {
			t.Fatalf("第%d组名字不匹配: golden=%s code=%s", i, gc.Name, v.Name)
		}
		if gc.Feats != v.Feats {
			t.Fatalf("用例 %s 特征向量被改动: golden=%v code=%v —— 请跑 -update 重录并复核", gc.Name, gc.Feats, v.Feats)
		}
		for _, s := range goldenSymbols {
			want, ok := gc.Preds[s]
			if !ok {
				t.Fatalf("用例 %s 缺币 %s 的 golden 概率", gc.Name, s)
			}
			got, err := pack.PredictLongLR(s, v.Feats)
			if err != nil {
				t.Fatalf("PredictLongLR(%s, %s): %v", s, gc.Name, err)
			}
			if math.Abs(got-want) > tol {
				t.Errorf("[推理层skew] %s/%s: got=%.17g want=%.17g |diff|=%.3g > %g",
					s, gc.Name, got, want, math.Abs(got-want), tol)
			}
		}
	}
}
