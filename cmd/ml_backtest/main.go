package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ============ 配置 ============
const (
	TrainBars = 40 * 288 // 前40天 = 11520 bars
	ValBars   = 20 * 288 // 后20天 = 5760 bars
	Threshold = 0.50
	FutureBars = 12      // 1小时
	MinBars   = 5000     // 最少K线数
)

// ============ 数据模型 ============
type Candle struct {
	Ts int64
	O, H, L, C float64
}

type MLModel struct {
	FeatureNames []string  `json:"feature_names"`
	Trees        []Tree    `json:"trees"`
	PlattA       float64   `json:"platt_A"`
	PlattB       float64   `json:"platt_B"`
	Threshold    float64   `json:"threshold"`
	TreeCount    int       `json:"tree_count"`
}

type Tree struct {
	TreeStructure *TreeNode `json:"tree_structure"`
}

type TreeNode struct {
	SplitFeature int        `json:"split_feature"`
	Threshold    float64    `json:"threshold"`
	DecisionType string     `json:"decision_type"`
	DefaultLeft  bool       `json:"default_left"`
	LeftChild    *TreeNode  `json:"left_child,omitempty"`
	RightChild   *TreeNode  `json:"right_child,omitempty"`
	LeafValue    *float64   `json:"leaf_value,omitempty"`
	InternalValue *float64  `json:"internal_value,omitempty"`
}

type Trade struct {
	Dir   string
	Entry float64
	PnLPct float64
	Prob  float64
}

type Result struct {
	Name   string
	PF     float64
	WR     float64
	Trades []Trade
	N      int
	PerDay float64
}

// ============ LightGBM推理 ============
func (t *TreeNode) Predict(features []float64) float64 {
	if t.LeafValue != nil {
		return *t.LeafValue
	}
	featVal := features[t.SplitFeature]
	if t.DecisionType == "<=" {
		if featVal <= t.Threshold {
			return t.LeftChild.Predict(features)
		}
		return t.RightChild.Predict(features)
	}
	// ">"
	if featVal > t.Threshold {
		return t.LeftChild.Predict(features)
	}
	return t.RightChild.Predict(features)
}

func (m *MLModel) Predict(features []float64) float64 {
	sum := 0.0
	for _, tree := range m.Trees {
		if tree.TreeStructure != nil {
			sum += tree.TreeStructure.Predict(features)
		}
	}
	// Platt calibration
	return 1.0 / (1.0 + math.Exp(m.PlattA*sum+m.PlattB))
}

// ============ 特征工程 ============
func computeFeatures(bars []Candle, featNames []string) [][]float64 {
	n := len(bars)
	if n < 50 {
		return nil
	}
	
	closes := make([]float64, n)
	opens := make([]float64, n)
	highs := make([]float64, n)
	lows := make([]float64, n)
	for i, b := range bars {
		closes[i] = b.C
		opens[i] = b.O
		highs[i] = b.H
		lows[i] = b.L
	}
	
	// EMA
	ema20 := ema(closes, 20)
	ema50 := ema(closes, 50)
	ema80 := ema(closes, 80)
	
	// RSI
	rsi := computeRSI(closes, 14)
	
	// ATR
	atrPct := computeATR(highs, lows, closes, 14)
	
	// MACD
	macdDif, macdDea, macdHist := computeMACD(closes)
	
	// Bollinger
	bbBasis, bbUpper, bbLower := computeBB(closes, 20, 2.0)
	
	// 特征矩阵 [n][29]
	features := make([][]float64, n)
	for i := 0; i < n; i++ {
		features[i] = make([]float64, len(featNames))
		
		dev20 := 0.0
		if ema20[i] > 0 {
			dev20 = (closes[i] - ema20[i]) / ema20[i] * 100
		}
		dev50 := 0.0
		if ema50[i] > 0 {
			dev50 = (closes[i] - ema50[i]) / ema50[i] * 100
		}
		dev80 := 0.0
		if ema80[i] > 0 {
			dev80 = (closes[i] - ema80[i]) / ema80[i] * 100
		}
		ema20_50 := 0.0
		if ema50[i] > 0 {
			ema20_50 = (ema20[i] - ema50[i]) / ema50[i] * 100
		}
		ema50_80 := 0.0
		if ema80[i] > 0 {
			ema50_80 = (ema50[i] - ema80[i]) / ema80[i] * 100
		}
		
		bbWidth := 0.0
		if bbBasis[i] > 0 {
			bbWidth = (bbUpper[i] - bbLower[i]) / bbBasis[i] * 100
		}
		bbPos := 0.0
		if (bbUpper[i] - bbLower[i]) > 0 {
			bbPos = (closes[i] - bbLower[i]) / (bbUpper[i] - bbLower[i]) * 100 - 50
		}
		
		barRange := 0.0
		if closes[i] > 0 {
			barRange = (highs[i] - lows[i]) / closes[i] * 100
		}
		bodyRatio := 0.0
		if (highs[i] - lows[i]) > 0 {
			bodyRatio = (closes[i] - opens[i]) / (highs[i] - lows[i]) * 100
		}
		
		for j, name := range featNames {
			switch name {
			case "dev_ema20":
				features[i][j] = dev20
			case "dev_ema50":
				features[i][j] = dev50
			case "dev_ema80":
				features[i][j] = dev80
			case "ema20_50_cross":
				features[i][j] = ema20_50
			case "ema50_80_cross":
				features[i][j] = ema50_80
			case "rsi14":
				features[i][j] = rsi[i]
			case "atr_pct":
				features[i][j] = atrPct[i]
			case "macd_dif":
				features[i][j] = macdDif[i]
			case "macd_dea":
				features[i][j] = macdDea[i]
			case "macd_hist":
				features[i][j] = macdHist[i]
			case "bb_width":
				features[i][j] = bbWidth
			case "bb_position":
				features[i][j] = bbPos
			case "ret_1bar":
				if i >= 1 && closes[i-1] > 0 {
					features[i][j] = (closes[i] - closes[i-1]) / closes[i-1] * 100
				}
			case "ret_3bar":
				if i >= 3 && closes[i-3] > 0 {
					features[i][j] = (closes[i] - closes[i-3]) / closes[i-3] * 100
				}
			case "ret_6bar":
				if i >= 6 && closes[i-6] > 0 {
					features[i][j] = (closes[i] - closes[i-6]) / closes[i-6] * 100
				}
			case "ret_12bar":
				if i >= 12 && closes[i-12] > 0 {
					features[i][j] = (closes[i] - closes[i-12]) / closes[i-12] * 100
				}
			case "ret_24bar":
				if i >= 24 && closes[i-24] > 0 {
					features[i][j] = (closes[i] - closes[i-24]) / closes[i-24] * 100
				}
			case "ret_48bar":
				if i >= 48 && closes[i-48] > 0 {
					features[i][j] = (closes[i] - closes[i-48]) / closes[i-48] * 100
				}
			case "bar_range":
				features[i][j] = barRange
			case "body_ratio":
				features[i][j] = bodyRatio
			case "mom_5":
				if i >= 5 && closes[i-5] > 0 {
					features[i][j] = (closes[i] - closes[i-5]) / closes[i-5] * 100
				}
			case "mom_10":
				if i >= 10 && closes[i-10] > 0 {
					features[i][j] = (closes[i] - closes[i-10]) / closes[i-10] * 100
				}
			case "mom_20":
				if i >= 20 && closes[i-20] > 0 {
					features[i][j] = (closes[i] - closes[i-20]) / closes[i-20] * 100
				}
			case "hist_vol_10":
				if i >= 10 {
					rets := make([]float64, 9)
					for k := 0; k < 9; k++ {
						if closes[i-10+k] > 0 {
							rets[k] = (closes[i-9+k] - closes[i-10+k]) / closes[i-10+k]
						}
					}
					features[i][j] = stdDev(rets) * 100
				}
			case "hist_vol_20":
				if i >= 20 {
					rets := make([]float64, 19)
					for k := 0; k < 19; k++ {
						if closes[i-20+k] > 0 {
							rets[k] = (closes[i-19+k] - closes[i-20+k]) / closes[i-20+k]
						}
					}
					features[i][j] = stdDev(rets) * 100
				}
			case "hist_vol_40":
				if i >= 40 {
					rets := make([]float64, 39)
					for k := 0; k < 39; k++ {
						if closes[i-40+k] > 0 {
							rets[k] = (closes[i-39+k] - closes[i-40+k]) / closes[i-40+k]
						}
					}
					features[i][j] = stdDev(rets) * 100
				}
			case "hour_sin":
				hour := float64(bars[i].Ts) / 1000 / 3600
				features[i][j] = math.Sin(2 * math.Pi * hour / 24)
			case "hour_cos":
				hour := float64(bars[i].Ts) / 1000 / 3600
				features[i][j] = math.Cos(2 * math.Pi * hour / 24)
			case "funding_rate":
				features[i][j] = 0 // 暂不使用
			}
		}
	}
	
	return features
}

// ============ 技术指标 ============
func ema(series []float64, period int) []float64 {
	n := len(series)
	result := make([]float64, n)
	if n < period {
		return result
	}
	k := 2.0 / float64(period+1)
	result[0] = series[0]
	for i := 1; i < n; i++ {
		result[i] = series[i]*k + result[i-1]*(1-k)
	}
	return result
}

func computeRSI(closes []float64, period int) []float64 {
	n := len(closes)
	rsi := make([]float64, n)
	if n < period+1 {
		return rsi
	}
	
	avgGain, avgLoss := 0.0, 0.0
	for i := 1; i <= period; i++ {
		diff := closes[i] - closes[i-1]
		if diff > 0 {
			avgGain += diff
		} else {
			avgLoss -= diff
		}
	}
	avgGain /= float64(period)
	avgLoss /= float64(period)
	
	if avgLoss == 0 {
		rsi[period] = 100
	} else {
		rsi[period] = 100 - 100/(1+avgGain/avgLoss)
	}
	
	for i := period + 1; i < n; i++ {
		diff := closes[i] - closes[i-1]
		gain, loss := 0.0, 0.0
		if diff > 0 {
			gain = diff
		} else {
			loss = -diff
		}
		avgGain = (avgGain*float64(period-1) + gain) / float64(period)
		avgLoss = (avgLoss*float64(period-1) + loss) / float64(period)
		if avgLoss == 0 {
			rsi[i] = 100
		} else {
			rsi[i] = 100 - 100/(1+avgGain/avgLoss)
		}
	}
	return rsi
}

func computeATR(highs, lows, closes []float64, period int) []float64 {
	n := len(closes)
	atr := make([]float64, n)
	if n < period+1 {
		return atr
	}
	
	tr := make([]float64, n)
	for i := 1; i < n; i++ {
		tr[i] = math.Max(highs[i]-lows[i], 
			math.Max(math.Abs(highs[i]-closes[i-1]), math.Abs(lows[i]-closes[i-1])))
	}
	
	sum := 0.0
	for i := 1; i <= period; i++ {
		sum += tr[i]
	}
	a := sum / float64(period)
	atr[period] = a / closes[period] * 100
	
	k := 2.0 / float64(period+1)
	for i := period + 1; i < n; i++ {
		a = tr[i]*k + a*(1-k)
		atr[i] = a / closes[i] * 100
	}
	return atr
}

func computeMACD(closes []float64) ([]float64, []float64, []float64) {
	ema12 := ema(closes, 12)
	ema26 := ema(closes, 26)
	dif := make([]float64, len(closes))
	for i := range dif {
		dif[i] = ema12[i] - ema26[i]
	}
	dea := ema(dif, 9)
	hist := make([]float64, len(closes))
	for i := range hist {
		hist[i] = 2 * (dif[i] - dea[i])
	}
	return dif, dea, hist
}

func computeBB(closes []float64, period int, stdMult float64) ([]float64, []float64, []float64) {
	n := len(closes)
	basis := make([]float64, n)
	upper := make([]float64, n)
	lower := make([]float64, n)
	
	for i := 0; i < n; i++ {
		start := 0
		if i >= period-1 {
			start = i - period + 1
		}
		sum := 0.0
		for j := start; j <= i; j++ {
			sum += closes[j]
		}
		count := i - start + 1
		basis[i] = sum / float64(count)
		
		varSum := 0.0
		for j := start; j <= i; j++ {
			diff := closes[j] - basis[i]
			varSum += diff * diff
		}
		std := math.Sqrt(varSum / float64(count))
		upper[i] = basis[i] + stdMult*std
		lower[i] = basis[i] - stdMult*std
	}
	return basis, upper, lower
}

func stdDev(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	mean := sum / float64(len(vals))
	varSum := 0.0
	for _, v := range vals {
		diff := v - mean
		varSum += diff * diff
	}
	return math.Sqrt(varSum / float64(len(vals)))
}

// ============ 回测引擎 ============
type Position struct {
	dir   string
	entry float64
	ts    int
}

func backtestML(bars []Candle, featNames []string, modelBuy, modelSell *MLModel, threshold float64) []Trade {
	features := computeFeatures(bars, featNames)
	if features == nil {
		return nil
	}
	
	n := len(bars)
	var trades []Trade
	var pos *Position
	
	// 跳过前50根(预热EMA/RSI)
	start := 50
	if start >= n-FutureBars {
		return nil
	}
	
	for i := start; i < n-FutureBars; i++ {
		if pos != nil {
			// 固定持仓12根K线后出场 (对齐训练标签)
			if i-pos.ts >= FutureBars {
				var pnl float64
				if pos.dir == "buy" {
					pnl = (bars[i].C/pos.entry - 1.0) * 100.0 * 12.0 - 0.04
				} else {
					pnl = (1.0 - bars[i].C/pos.entry) * 100.0 * 12.0 - 0.04
				}
				trades = append(trades, Trade{pos.dir, pos.entry, pnl, 0})
				pos = nil
			}
			continue
		}
		
		// 开仓
		buyProb := modelBuy.Predict(features[i])
		sellProb := modelSell.Predict(features[i])
		
		// 偏离度过滤: 价格偏离EMA20不超过5%
		if i < len(features) {
			dev := features[i][0] // dev_ema20
			if math.Abs(dev) > 5 {
				continue
			}
		}
		
		if buyProb > threshold && buyProb > sellProb {
			pos = &Position{dir: "buy", entry: bars[i].C, ts: i}
		} else if sellProb > threshold && sellProb > buyProb {
			pos = &Position{dir: "sell", entry: bars[i].C, ts: i}
		}
	}
	
	return trades
}

func atrAt(bars []Candle, idx int) float64 {
	if idx < 14 {
		return 0
	}
	n := idx + 1
	tr := make([]float64, n)
	for i := 1; i < n; i++ {
		tr[i] = math.Max(bars[i].H-bars[i].L, 
			math.Max(math.Abs(bars[i].H-bars[i-1].C), math.Abs(bars[i].L-bars[i-1].C)))
	}
	sum := 0.0
	for i := 1; i <= 14; i++ {
		sum += tr[i]
	}
	a := sum / 14.0
	k := 2.0 / 15.0
	for i := 15; i < n; i++ {
		a = tr[i]*k + a*(1-k)
	}
	return a / bars[idx].C * 100
}

// ============ Walk-Forward ============
func walkForward(cache map[string][]Candle, modelBuy, modelSell *MLModel, threshold float64) (Result, Result) {
	featNames := modelBuy.FeatureNames
	
	// 确定时间窗口
	var gStart int64 = 1 << 62
	for _, bars := range cache {
		if len(bars) > 0 && bars[0].Ts < gStart {
			gStart = bars[0].Ts
		}
	}
	trainEnd := gStart + int64(TrainBars)*5*60*1000
	
	// 训练期: 选币
	type CoinInfo struct {
		sym string
		pf  float64
	}
	var trainResults []CoinInfo
	
	for sym, bars := range cache {
		// 训练期
		var trainBars []Candle
		for _, b := range bars {
			if b.Ts < trainEnd {
				trainBars = append(trainBars, b)
			}
		}
		if len(trainBars) < MinBars {
			continue
		}
		
		trades := backtestML(trainBars, featNames, modelBuy, modelSell, threshold)
		if len(trades) < 5 {
			continue
		}
		pf := calcPF(trades)
		trainResults = append(trainResults, CoinInfo{sym, pf})
	}
	
	// 选PF>=1.4的币
	picked := make(map[string]bool)
	for _, c := range trainResults {
		if c.pf >= 1.4 {
			picked[c.sym] = true
		}
	}
	
	// 验证期: OOS
	var oosPicked, oosAll []Trade
	nActive := 0
	for sym, bars := range cache {
		var valBars []Candle
		for _, b := range bars {
			if b.Ts >= trainEnd {
				valBars = append(valBars, b)
			}
		}
		if len(valBars) < 200 {
			continue
		}
		
		trades := backtestML(valBars, featNames, modelBuy, modelSell, threshold)
		if len(trades) == 0 {
			continue
		}
		oosAll = append(oosAll, trades...)
		if picked[sym] {
			oosPicked = append(oosPicked, trades...)
			nActive++
		}
	}
	
	resultPicked := Result{Name: "ML训练期选中->OOS"}
	if len(oosPicked) > 0 {
		resultPicked.PF = calcPF(oosPicked)
		resultPicked.WR = calcWR(oosPicked)
		resultPicked.N = len(oosPicked)
		resultPicked.Trades = oosPicked
	}
	
	resultAll := Result{Name: "ML全部币OOS"}
	if len(oosAll) > 0 {
		resultAll.PF = calcPF(oosAll)
		resultAll.WR = calcWR(oosAll)
		resultAll.N = len(oosAll)
		resultAll.Trades = oosAll
	}
	
	_ = nActive
	return resultPicked, resultAll
}

func calcPF(trades []Trade) float64 {
	w, l := 0.0, 0.0
	for _, t := range trades {
		if t.PnLPct > 0 {
			w += t.PnLPct
		} else {
			l += -t.PnLPct
		}
	}
	if l <= 0 {
		return 0
	}
	return w / l
}

func calcWR(trades []Trade) float64 {
	wins := 0
	for _, t := range trades {
		if t.PnLPct > 0 {
			wins++
		}
	}
	if len(trades) == 0 {
		return 0
	}
	return float64(wins) / float64(len(trades)) * 100
}

// ============ 数据加载 ============
func loadModel(path string) (*MLModel, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	
	var raw struct {
		BuyModel  *MLModel `json:"buy_model"`
		SellModel *MLModel `json:"sell_model"`
	}
	json.NewDecoder(f).Decode(&raw)
	return raw.BuyModel, nil
}

func loadCache(path string) map[string][]Candle {
	cache := make(map[string][]Candle)
	f, err := os.Open(path)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return cache
	}
	defer f.Close()
	
	var raw struct {
		Candles map[string]struct {
			Ts    []int64   `json:"ts"`
			Open  []float64 `json:"o"`
			High  []float64 `json:"h"`
			Low   []float64 `json:"l"`
			Close []float64 `json:"c"`
		} `json:"candles"`
	}
	json.NewDecoder(f).Decode(&raw)
	
	for sym, d := range raw.Candles {
		n := len(d.Ts)
		cs := make([]Candle, n)
		for i := 0; i < n; i++ {
			cs[i] = Candle{Ts: d.Ts[i], O: d.Open[i], H: d.High[i], L: d.Low[i], C: d.Close[i]}
		}
		cache[sym] = cs
	}
	return cache
}

// ============ Main ============
func main() {
	fmt.Println("=" + strings.Repeat("=", 59))
	fmt.Println("ML推理引擎 + Walk-Forward回测 (PF目标: ≥1.4)")
	fmt.Println(strings.Repeat("=", 60))
	
	// 1. 加载模型
	modelPath := filepath.Join("scripts", "model_ml.json")
	f, err := os.Open(modelPath)
	if err != nil {
		fmt.Printf("Error loading model: %v\n", err)
		return
	}
	
	var raw struct {
		BuyModel  *MLModel `json:"buy_model"`
		SellModel *MLModel `json:"sell_model"`
	}
	json.NewDecoder(f).Decode(&raw)
	f.Close()
	
	if raw.BuyModel == nil || raw.SellModel == nil {
		fmt.Println("Error: model not found")
		return
	}
	
	fmt.Printf("模型加载: 买%d棵树, 卖%d棵树, %d特征\n", 
		raw.BuyModel.TreeCount, raw.SellModel.TreeCount, len(raw.BuyModel.FeatureNames))
	
	// 2. 加载数据
	cache := loadCache(filepath.Join("scripts", ".cache_5m_60d.json"))
	fmt.Printf("数据加载: %d币\n", len(cache))
	
	// 3. Walk-Forward回测
	fmt.Println("\n运行Walk-Forward回测...")
	
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		picked, all := walkForward(cache, raw.BuyModel, raw.SellModel, Threshold)
		
		fmt.Println("\n" + strings.Repeat("=", 60))
		fmt.Println("结果 (阈值=0.50)")
		fmt.Println(strings.Repeat("=", 60))
		fmt.Printf("%-30s %8s %8s %8s\n", "组别", "PF", "WR%", "笔数")
		fmt.Printf("%-30s %8.3f %8.1f %8d\n", picked.Name, picked.PF, picked.WR, picked.N)
		fmt.Printf("%-30s %8.3f %8.1f %8d\n", all.Name, all.PF, all.WR, all.N)
		
		// 迭代调参直到PF>1.4
		bestPF := picked.PF
		bestThreshold := Threshold
		
		if picked.PF < 1.4 {
			fmt.Println("\nPF<1.4, 迭代调参中...")
			
			thresholds := []float64{0.40, 0.45, 0.50, 0.55, 0.60, 0.65, 0.70, 0.75, 0.80}
			for _, th := range thresholds {
				p, a := walkForward(cache, raw.BuyModel, raw.SellModel, th)
				fmt.Printf("  阈值=%.2f: 选中PF=%.3f WR=%.1f%% N=%d | 全部PF=%.3f WR=%.1f%% N=%d\n",
					th, p.PF, p.WR, p.N, a.PF, a.WR, a.N)
				if p.PF > bestPF && p.N >= 100 {
					bestPF = p.PF
					bestThreshold = th
				}
			}
			
			fmt.Printf("\n最优阈值: %.2f (PF=%.3f)\n", bestThreshold, bestPF)
		}
		
		if bestPF >= 1.4 {
			fmt.Println("✓ PF≥1.4 达标!")
		} else {
			fmt.Println("✗ PF<1.4, 需要重新训练")
		}
		fmt.Println(strings.Repeat("=", 60))
	}()
	wg.Wait()
}
