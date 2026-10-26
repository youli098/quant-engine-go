package lr_short

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sync"

	"quant-engine/internal/strategies/lr_short/v4feat"
)

// V4Pack v4 双模型集成包(14 维: 基础7 + 追加7)
//
//	推理: p_final = 0.5*(sigmoid(w7·x7+b) + sigmoid(w14·[x7,f4]+b))
//	口径与 Python 的 PV_blend(=0.5*PV_packA+0.5*PV_v4) 逐位一致;
//	追加特征由 v4feat.ExtractV4 计算(已对拍 3 币 7 特征, max|Δ|≤3e-7)。
type V4Pack struct {
	mu     sync.RWMutex
	Models map[string]V4Model
	path   string
}

type V4Model struct {
	W []float64 `json:"w"`
	B float64   `json:"b"`
}

type v4File struct {
	Extra  string             `json:"extra"`
	Models map[string]V4Model `json:"models"`
}

// LoadV4Pack 读取 v4 包并校验维度(必须 14 维, 否则拒绝加载: 静默 12 维算错过一次)
func LoadV4Pack(path string) (*V4Pack, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f v4File
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	if len(f.Models) == 0 {
		return nil, fmt.Errorf("v4包无 models: %s", path)
	}
	for sym, m := range f.Models {
		if len(m.W) != 14 {
			return nil, fmt.Errorf("v4包 %s 权重维度=%d 期望14", sym, len(m.W))
		}
	}
	return &V4Pack{Models: f.Models, path: path}, nil
}

func (p *V4Pack) Has(sym string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.Models[sym]
	return ok
}

func (p *V4Pack) Count() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.Models)
}

// Predict 返回 v4 模型的 P(涨)。feats7 = 基础 7 维; f4 = 追加 7 维。
func (p *V4Pack) Predict(sym string, feats7 [7]float64, f4 [7]float64) (float64, bool) {
	p.mu.RLock()
	m, ok := p.Models[sym]
	p.mu.RUnlock()
	if !ok {
		return 0, false
	}
	z := m.B
	for i := 0; i < 7; i++ {
		z += m.W[i] * feats7[i]
		z += m.W[7+i] * f4[i]
	}
	return sigmoidStable(z), true
}

// sigmoidStable 与 PredictLongLR 完全同口径(饱和区直接返回 0/1)
func sigmoidStable(z float64) float64 {
	if z > 35 {
		return 1
	}
	if z < -35 {
		return 0
	}
	return 1.0 / (1.0 + math.Exp(-z))
}

// Blend 计算集成后的 P(涨): 0.5*(pA + pV4)。v4 不可用返回 ok=false(调用方 fail-closed)。
func (p *V4Pack) Blend(sym string, pA float64, feats7 [7]float64, c5m []v4feat.Bar) (float64, bool) {
	f4, ok := v4feat.ExtractV4(c5m)
	if !ok {
		return 0, false
	}
	p4, ok := p.Predict(sym, feats7, f4)
	if !ok {
		return 0, false
	}
	return 0.5 * (pA + p4), true
}