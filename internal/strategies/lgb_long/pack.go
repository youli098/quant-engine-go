package lgb_long

// lgb_long_pack.go — LGB30/34 多头专用模型包（只做多）
// 导出: scripts/export_lgb_long_pack.py (lgb30_fold4.pkl → model_pack_lgb_long.json)
// 推理: p_long = sigmoid(sum leaf); 禁止用本包出空单.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sync"
)

// LGBLongThresholds 多头门槛；short 通道在本包禁用
type LGBLongThresholds struct {
	LongP      float64 `json:"long"`
	ShortPLong float64 `json:"short"`
}

// LGBLongExec 多头出场/仓位（与多头回测一致）
type LGBLongExec struct {
	SLAtr      float64 `json:"sl_atr"`
	SLCapPct   float64 `json:"sl_cap_pct"`
	TPAtr      float64 `json:"tp_atr"`
	MaxHoldMin int     `json:"max_hold_min"`
	Lev        float64 `json:"lev"`
	Stake      float64 `json:"stake"`
	MaxPos     int     `json:"max_pos"`
	CostBp     float64 `json:"cost_bp"`
}

// LGBLongPack 模型包（全币共享一份 LGB；pool 训练）
type LGBLongPack struct {
	mu         sync.RWMutex
	Version    string           `json:"version"`
	FeatCount  int              `json:"feature_count"`
	TreeCount  int              `json:"tree_count"`
	Thresholds LGBLongThresholds `json:"best_thresholds"`
	Execution  LGBLongExec      `json:"execution"`
	SidePolicy struct {
		AllowLong  bool `json:"allow_long"`
		AllowShort bool `json:"allow_short"`
	} `json:"side_policy"`
	Trees []struct {
		TreeStruct LightGBMTreeJSON `json:"tree_structure"`
	} `json:"trees"`
}

// LightGBMTreeJSON 与 ml_engine rawModel 树节点同构
type LightGBMTreeJSON struct {
	SplitFeature *int             `json:"split_feature"`
	Threshold    *float64         `json:"threshold"`
	DecisionType string           `json:"decision_type"`
	DefaultLeft  bool             `json:"default_left"`
	LeftChild    *LightGBMTreeJSON `json:"left_child"`
	RightChild   *LightGBMTreeJSON `json:"right_child"`
	LeafValue    *float64         `json:"leaf_value"`
}

// LoadLGBLongPack 加载 model_pack_lgb_long.json
func LoadLGBLongPack(path string) (*LGBLongPack, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("LGBLongPack open: %w", err)
	}
	defer f.Close()
	var p LGBLongPack
	if err := json.NewDecoder(f).Decode(&p); err != nil {
		return nil, fmt.Errorf("LGBLongPack parse: %w", err)
	}
	if p.FeatCount <= 0 {
		return nil, fmt.Errorf("LGBLongPack missing feature_count (got %d)", p.FeatCount)
	}
	if p.Thresholds.LongP <= 0 {
		return nil, fmt.Errorf("LGBLongPack missing long_p")
	}
	if len(p.Trees) == 0 {
		return nil, fmt.Errorf("LGBLongPack empty trees")
	}
	if p.TreeCount <= 0 {
		return nil, fmt.Errorf("LGBLongPack missing tree_count (got %d)", p.TreeCount)
	}
	if p.TreeCount != len(p.Trees) {
		return nil, fmt.Errorf("LGBLongPack tree_count=%d != len(trees)=%d", p.TreeCount, len(p.Trees))
	}
	// 铁律: 本包禁止做空
	p.SidePolicy.AllowLong = true
	p.SidePolicy.AllowShort = false
	return &p, nil
}

// VersionStr 包版本
func (p *LGBLongPack) VersionStr() string { return p.Version }

// FeatureCount 特征维
func (p *LGBLongPack) FeatureCount() int { return p.FeatCount }

// LongP 多头门槛
func (p *LGBLongPack) LongP() float64 { return p.Thresholds.LongP }

// Exec 出场参数
func (p *LGBLongPack) Exec() LGBLongExec { return p.Execution }

// predictLGBNode 递归求叶值。坏节点 → (0,false) 记错误, 不 fail-open 静默 0.
func predictLGBNode(n *LightGBMTreeJSON, feats []float64) (float64, bool) {
	if n == nil {
		return 0, false
	}
	if n.LeafValue != nil {
		return *n.LeafValue, true
	}
	if n.LeftChild == nil || n.RightChild == nil {
		return 0, false
	}
	if n.SplitFeature == nil || n.Threshold == nil {
		return 0, false
	}
	fi := *n.SplitFeature
	// 特征越界 / NaN: 按 LightGBM missing 走 default_left
	if fi < 0 || fi >= len(feats) {
		if n.DefaultLeft {
			return predictLGBNode(n.LeftChild, feats)
		}
		return predictLGBNode(n.RightChild, feats)
	}
	v := feats[fi]
	// [2026-09-25 2-4] NaN 与 Inf 都按 LightGBM 的 missing 处理(走 default_left)。
	//   原代码只拦 NaN：Inf 会正常参与 <= 比较(+Inf 恒走右、-Inf 恒走左),
	//   不会报错也不报 false —— 模型拿着一个"看起来合法"的极值往下走,
	//   输出一个正常的概率值, 事后完全无法从日志判断这一笔是坏数据。
	//   特征出口已在 ExtractLGBLongFeatures 做了 NaN/Inf 兜底, 这里是第二道。
	if math.IsNaN(v) || math.IsInf(v, 0) {
		if n.DefaultLeft {
			return predictLGBNode(n.LeftChild, feats)
		}
		return predictLGBNode(n.RightChild, feats)
	}
	// LightGBM numeric: decision_type "<=" 或 ">"
	goLeft := v <= *n.Threshold
	if n.DecisionType == ">" {
		goLeft = v > *n.Threshold
	}
	if goLeft {
		return predictLGBNode(n.LeftChild, feats)
	}
	return predictLGBNode(n.RightChild, feats)
}

// PredictLong p_long = sigmoid(Σ leaf)。len(feats)!=FeatCount → (0,false) fail-closed.
// 任一坏树节点 → (0,false), 不静默按 0 叶计入.
func (p *LGBLongPack) PredictLong(feats []float64) (float64, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(feats) != p.FeatCount {
		return 0, false
	}
	sum := 0.0
	for i := range p.Trees {
		v, ok := predictLGBNode(&p.Trees[i].TreeStruct, feats)
		if !ok {
			return 0, false
		}
		sum += v
	}
	ph := 1.0 / (1.0 + math.Exp(-sum))
	if ph < 0 {
		ph = 0
	} else if ph > 1 {
		ph = 1
	}
	return ph, true
}
