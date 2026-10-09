package lr_short

// lr_pack.go — mtf7b LR 模型包加载与推理 (exp171 model_pack_mtf7b.json)
// [2026-09-21] 新架构移植第一块: 419 币各一组 7 系数 LR, sigmoid 推理.
// 与 quant-v2 exp077_pool 训练端严格对齐: p = sigmoid(w·x + b), p<0.30 → 做空候选.
// 特征顺序 (parity 校验基准, 对齐 features/exp007_zrev.py + mtf_prep2.py):
//   0: z24       收盘价过去 24 根 5m bar(含当前) 的 Z 分数(均值/总体标准差 ddof=0)
//   1: z96       同上, 96 根(8h)
//   2: rsi14     自定义 RSI: 前 14 根用简单均值预热, 之后 Wilder 平滑
//   3: atr_ratio = atr_pct(14) / atr_pct(56)   (两个 Wilder ATR% 的比值, 非 ATR/价格)
//   4: mom4      4H 动量(1 根 4H bar)  − 全池中位
//   5: mom24     4H 动量(6 根)         − 全池中位
//   6: mom72     4H 动量(18 根)        − 全池中位

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"sync"
)

// LRCoinModel 单币 LR 系数
type LRCoinModel struct {
	W []float64 `json:"w"`
	B float64   `json:"b"`
}

// LRThresholds 开仓门槛 (exp171 导出; champion=exp176/177 联合网格)
type LRThresholds struct {
	LongP      float64 `json:"long_p"`       // p >= LongP → 做多 (champion 0.95)
	ShortPLong float64 `json:"short_p_long"` // p < ShortPLong → 做空 (champion 0.30)
}

// LRExecution 出场/仓位参数 (口径已被 2026-10-07 终审 SL12/TP36 取代: 旧 "SL8/TP16/TP12/exp179" 表述全部作废; hold360min 不变)
type LRExecution struct {
	SLAtr     float64 `json:"sl_atr"`      // 止损 = SLAtr × ATR14(价格单位)
	SLCapPct  float64 `json:"sl_cap_pct"`  // 止损上限% (LEV10 强平距×0.8 = 8%)
	TPAtr     float64 `json:"tp_atr"`      // 止盈 = TPAtr × ATR14
	MaxHoldMin int    `json:"max_hold_min"` // 持仓上限分钟 (champion 360)
	Lev       float64 `json:"lev"`
	Stake     float64 `json:"stake"`
	MaxPos    int     `json:"max_pos"`
	CostBp    float64 `json:"cost_bp"`
}

// LRPack 419 币模型包
type LRPack struct {
	mu       sync.RWMutex
	Version  string                  `json:"version"`
	Features []struct {
		Idx  int    `json:"idx"`
		Name string `json:"name"`
		Desc string `json:"desc"`
	} `json:"features"`
	Thresholds LRThresholds `json:"thresholds"`
	Execution  LRExecution  `json:"execution"`
	Models map[string]LRCoinModel `json:"models"`

	seqMu    sync.RWMutex
	coinSeq  map[string]int // 币名 → 排序序号 (Phase-2 排序用: champion=币序)
	coinList []string       // 排序后的币名
}

// LoadLRPack 从 model_pack_mtf7b.json 加载
func LoadLRPack(path string) (*LRPack, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("LRPack 打开失败: %w", err)
	}
	defer f.Close()
	var pack LRPack
	if err := json.NewDecoder(f).Decode(&pack); err != nil {
		return nil, fmt.Errorf("LRPack 解析失败: %w", err)
	}
	if len(pack.Models) == 0 {
		return nil, fmt.Errorf("LRPack 空模型包")
	}
	for sym, m := range pack.Models {
		if len(m.W) != 7 {
			return nil, fmt.Errorf("LRPack %s 系数维度=%d, 期望 7", sym, len(m.W))
		}
	}
	// 币序索引: champion 排序模式 = 币序 (exp162: 最强优先/随机均分段翻转, 币序=现状最优)
	pack.coinSeq = make(map[string]int, len(pack.Models))
	pack.coinList = make([]string, 0, len(pack.Models))
	for sym := range pack.Models {
		pack.coinList = append(pack.coinList, sym)
	}
	sort.Strings(pack.coinList)
	for i, sym := range pack.coinList {
		pack.coinSeq[sym] = i
	}
	// long_p=0 合法 (short-only 包); short_p_long 必须 >0 才能出空单
	if pack.Thresholds.LongP < 0 {
		return nil, fmt.Errorf("LRPack thresholds invalid (long_p=%v)", pack.Thresholds.LongP)
	}
	if pack.Thresholds.ShortPLong <= 0 {
		return nil, fmt.Errorf("LRPack thresholds 缺失 (long_p=%v short_p_long=%v)",
			pack.Thresholds.LongP, pack.Thresholds.ShortPLong)
	}
	return &pack, nil
}

// HasCoin 该币是否有系数
func (p *LRPack) HasCoin(sym string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.Models[sym]
	return ok
}

// CoinCount 币数
func (p *LRPack) CoinCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.Models)
}

// CoinList 排序后的币名列表 (Phase-2 排序与币池初始化用)
func (p *LRPack) CoinList() []string {
	p.seqMu.RLock()
	defer p.seqMu.RUnlock()
	out := make([]string, len(p.coinList))
	copy(out, p.coinList)
	return out
}

// SeqOf 币在包内的排序序号; 无该币返回 -1
func (p *LRPack) SeqOf(sym string) int {
	p.seqMu.RLock()
	defer p.seqMu.RUnlock()
	if i, ok := p.coinSeq[sym]; ok {
		return i
	}
	return -1
}

// PredictLongLR 返回 P(涨) = sigmoid(w·x + b)
// feats 顺序必须与 Features[] 声明一致 (parity 校验覆盖)
func (p *LRPack) PredictLongLR(sym string, feats [7]float64) (float64, error) {
	p.mu.RLock()
	m, ok := p.Models[sym]
	p.mu.RUnlock()
	if !ok {
		return 0.5, fmt.Errorf("LRPack 无 %s 系数", sym)
	}
	z := m.B
	for i := 0; i < 7; i++ {
		z += m.W[i] * feats[i]
	}
	// 稳定 sigmoid: math.Exp 溢出时 sigmoid 趋 0/1, 与训练端一致
	// ★ [2026-09-21 parity 修正] 不可用泰勒近似 expNeg —— 12 项截断在 |z|>2 的
	//   饱和区误差 ~1e-5, 曾致 Meta parity 6/12 用例不逐位 (实测根因)。
	if z > 35 {
		return 1, nil
	} else if z < -35 {
		return 0, nil
	}
	return 1.0 / (1.0 + math.Exp(-z)), nil
}
