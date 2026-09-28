package signal

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"strings"
	"sync"
	"time"
)


// MLEngine 多分类推理引擎: CoinState特征 → [LONG_prob, SHORT_prob, HOLD_prob]
type MLEngine struct {
	mu           sync.RWMutex
	trees        [][]LightGBMTree // [classIdx] → 该类的树列表
	numClass     int
	featLen      int
	version      string                 // 模型版本标识
	treeCount    int                    // 树数量
	desc         string                 // 描述
	params       map[string]interface{} // 训练参数
	isBinary     bool                   // true=LightGBM binary格式(num_class=1, 所有树输出一个score, shortProb=sigmoid(score))
	isRegression bool                   // true=LightGBM回归格式(num_class=1, 所有树输出一个raw return值, 正=做多/负=做空)
	// [2026-09-11 防方向反转] 模型类别的语义顺序. classOrder[0]=LONG的模型类索引, [1]=SHORT, [2]=HOLD
	// 不同模型导出时类别编号可能不同(回归=0L/1S/2H, 趋势=0S/1H/2L), 由模型json的 class_order 字段声明
	// 默认 {0,1,2} 保持历史行为; Predict() 返回前按此重排为规范顺序 [long, short, hold]
	classOrder [3]int
	thresholds struct {
		Long  float64
		Short float64
		Hold  float64
	}
	perCoinThresholds map[string]struct{ Long, Short float64 } // v6 per-coin自适应阈值
	_dimWarnCount     int                                      // [SG-P0-3] 维度不足告警计数(节流用)
	_dimWarnAt        time.Time                                // [SG-P0-3] 上次维度告警时间(每5分钟节流)
	plattA            []float64                                // Platt校准A参数(每class)
	plattB            []float64                                // Platt校准B参数(每class)
	fundingRate       float64                                  // 当前资金费率(特征之一)
	// [2026-08-24] 前端监控页用: 累计ML发出的有效信号数 + 最近决策
	muStats     sync.Mutex
	signalCount int64 // 累计 buy/sell 信号数
	holdCount   int64 // 累计 HOLD(被模型否决)数
	lastDir     string
	lastConf    float64
}

// Version 返回模型版本
func (e *MLEngine) Version() string {
	return e.version
}

// [2026-09-11] 预检用访问器
func (e *MLEngine) FeatureLen() int { return e.featLen }
func (e *MLEngine) TreeCount() int  { return e.treeCount }

// ClassMapping 返回 LONG/SHORT/HOLD 各自对应的模型类别索引
func (e *MLEngine) ClassMapping() (long, short, hold int) {
	return e.classOrder[0], e.classOrder[1], e.classOrder[2]
}

// Thresholds 返回 [long, short, hold] 决策阈值
func (e *MLEngine) Thresholds() [3]float64 {
	return [3]float64{e.thresholds.Long, e.thresholds.Short, e.thresholds.Hold}
}
func (e *MLEngine) IncSignal(dir string, conf float64) {
	e.muStats.Lock()
	e.signalCount++
	e.lastDir = dir
	e.lastConf = conf
	e.muStats.Unlock()
}

// IncHold 记录一次被模型否决(HOLD)
func (e *MLEngine) IncHold() {
	e.muStats.Lock()
	e.holdCount++
	e.muStats.Unlock()
}

// NumClass 返回模型类别数
func (e *MLEngine) NumClass() int {
	return e.numClass
}

// IsRegression 检查是否是回归模型
func (e *MLEngine) IsRegression() bool {
	return e.isRegression
}

// GetThresholds 返回当前实际参与开仓决策的全局阈值(来自thresholds_go.json)
// 注意: per-coin币种的阈值在 getThreshold() 内优先使用, 这里返回的是兜底全局值
func (e *MLEngine) GetThresholds() (long, short float64) {
	return e.thresholds.Long, e.thresholds.Short
}

// Stats 返回前端监控页所需的ML统计
func (e *MLEngine) Stats() map[string]interface{} {
	e.muStats.Lock()
	defer e.muStats.Unlock()
	total := e.signalCount + e.holdCount
	passRate := 0.0
	if total > 0 {
		passRate = float64(e.signalCount) / float64(total) * 100
	}
	return map[string]interface{}{
		"model":           e.version,
		"desc":            e.desc,
		"feature_count":   e.featLen,
		"num_class":       e.numClass,
		"tree_count":      e.treeCount,
		"threshold_long":  e.thresholds.Long,
		"threshold_short": e.thresholds.Short,
		"threshold_hold":  e.thresholds.Hold,
		"platt_A":         e.plattA,
		"signal_count":    e.signalCount,
		"hold_count":      e.holdCount,
		"pass_rate":       passRate,
		"last_dir":        e.lastDir,
		"last_conf":       e.lastConf,
		"ml_enabled":      true,
		"params_str":      fmt.Sprintf("%.0f树 lr=%.03f depth=%d leaves=%d", float64(e.treeCount), e.params["learning_rate"], e.params["max_depth"], e.params["num_leaves"]),
	}
}

// LightGBMTree 单棵LightGBM树
type LightGBMTree struct {
	Root GBMNode
}

// GBMNode 决策树节点
type GBMNode struct {
	SplitFeature int      `json:"split_feature"`
	Threshold    float64  `json:"threshold"`
	DecisionType string   `json:"decision_type"`
	DefaultLeft  bool     `json:"default_left"`
	LeftChild    *GBMNode `json:"left_child,omitempty"`
	RightChild   *GBMNode `json:"right_child,omitempty"`
	LeafValue    *float64 `json:"leaf_value,omitempty"`
}

// rawModel 与model_v3.json对齐
type rawModel struct {
	Version      string    `json:"version"`
	Description  string    `json:"description"`
	NumClass     int       `json:"num_class"`
	FeatureCount int       `json:"feature_count"`
	TreeCount    int       `json:"tree_count"`
	PlattA       []float64 `json:"platt_A"`
	PlattB       []float64 `json:"platt_B"`
	// [2026-09-11] 类别语义顺序, 如 ["long","short","hold"] 或 ["short","hold","long"]
	// 缺失时按历史默认 0=LONG/1=SHORT/2=HOLD
	ClassOrder []string `json:"class_order"`
	Trees      []struct {
		TreeStruct GBMNode `json:"tree_structure"`
	} `json:"trees"`
	Thresholds struct {
		Long  float64 `json:"long"`
		Short float64 `json:"short"`
		Hold  float64 `json:"hold"`
	} `json:"best_thresholds"`
}

// LoadMLEngine 从JSON加载模型 (支持3分类和2分类binary格式)
func LoadMLEngine(path string) (*MLEngine, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var raw rawModel
	if err := json.NewDecoder(f).Decode(&raw); err != nil {
		return nil, err
	}

	engine := &MLEngine{
		featLen:           raw.FeatureCount,
		version:           raw.Version,
		treeCount:         len(raw.Trees),
		desc:              raw.Description,
		perCoinThresholds: make(map[string]struct{ Long, Short float64 }),
	}
	engine.thresholds.Long = raw.Thresholds.Long
	engine.thresholds.Short = raw.Thresholds.Short
	engine.thresholds.Hold = raw.Thresholds.Hold

	// [2026-09-11 防方向反转] 按模型声明的类别顺序建立映射
	engine.classOrder = [3]int{0, 1, 2}
	if len(raw.ClassOrder) == 3 {
		want := map[string]int{"long": 0, "short": 1, "hold": 2}
		var co [3]int
		var seen [3]bool
		okAll := true
		for i, name := range raw.ClassOrder {
			ci, ok := want[strings.ToLower(strings.TrimSpace(name))]
			if !ok || seen[ci] {
				okAll = false
				break
			}
			co[ci] = i
			seen[ci] = true
		}
		if okAll {
			engine.classOrder = co
			log.Printf("[ML] %s 类别顺序声明: %v -> LONG=class%d SHORT=class%d HOLD=class%d",
				raw.Version, raw.ClassOrder, co[0], co[1], co[2])
		} else {
			logInfo("ml_engine", "[ML][警告] %s 的 class_order 非法 %v, 回退默认 0=LONG/1=SHORT/2=HOLD", raw.Version, raw.ClassOrder)
		}
	} else {
		logInfo("ml_engine", "[ML] %s 未声明 class_order, 用默认 0=LONG/1=SHORT/2=HOLD", raw.Version)
	}

	// Platt校准参数
	if len(raw.PlattA) == raw.NumClass && len(raw.PlattB) == raw.NumClass {
		engine.plattA = raw.PlattA
		engine.plattB = raw.PlattB
	} else {
		// 默认: 无校准 (单位变换)
		engine.plattA = make([]float64, raw.NumClass)
		engine.plattB = make([]float64, raw.NumClass)
		for i := range engine.plattA {
			engine.plattA[i] = 1.0
			engine.plattB[i] = 0.0
		}
	}

	if raw.NumClass <= 1 {
		// LightGBM binary格式: num_class=1, 所有树输出一个raw score
		// shortProb = sigmoid(score), longProb = 1 - shortProb
		engine.numClass = 2
		engine.trees = make([][]LightGBMTree, 1)
		engine.trees[0] = make([]LightGBMTree, 0, raw.TreeCount)
		for i := 0; i < raw.TreeCount && i < len(raw.Trees); i++ {
			engine.trees[0] = append(engine.trees[0], LightGBMTree{Root: raw.Trees[i].TreeStruct})
		}
		engine.isBinary = true
	} else {
		// 标准multiclass格式: LightGBM 按 iteration 交织导出树
		// position k 的树属于 class (k % num_class), 即 iter j 的 class i 树在位置 j*num_class + i
		// 必须用 INTERLEAVED 顺序读取, 否则每个class的树集合被打散成三类混合 -> softmax概率全错
		engine.numClass = raw.NumClass
		treesPerClass := raw.TreeCount / raw.NumClass
		engine.trees = make([][]LightGBMTree, raw.NumClass)
		for i := 0; i < raw.NumClass; i++ {
			engine.trees[i] = make([]LightGBMTree, 0, treesPerClass)
			for j := 0; j < treesPerClass; j++ {
				idx := j*raw.NumClass + i // [2026-08-31 修复] INTERLEAVED: class i 的第j棵树在位置 j*numClass+i (原BLOCKED: i*treesPerClass+j 是错的)
				if idx < len(raw.Trees) {
					engine.trees[i] = append(engine.trees[i], LightGBMTree{Root: raw.Trees[idx].TreeStruct})
				}
			}
		}
		engine.isBinary = false
	}

	return engine, nil
}

// LoadPerCoinThresholds 从 thresholds_go.json 加载 per-coin 自适应阈值
func (e *MLEngine) LoadPerCoinThresholds(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var raw struct {
		Global  struct{ Long, Short, Hold float64 }      `json:"global"`
		PerCoin map[string]struct{ Long, Short float64 } `json:"per_coin"`
	}
	if err := json.NewDecoder(f).Decode(&raw); err != nil {
		return err
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.thresholds.Long = raw.Global.Long
	e.thresholds.Short = raw.Global.Short
	// [2026-08-26 修复] Hold阈值缺失导致0信号: e.thresholds.Hold默认0, holdProb(0.33)>0恒成立->全HOLD
	// 回测用 hold>0.9 观望, 故默认0.9; 若json提供则用json值
	e.thresholds.Hold = raw.Global.Hold
	if e.thresholds.Hold <= 0 {
		e.thresholds.Hold = 0.9
	}
	e.perCoinThresholds = raw.PerCoin
	return nil
}

// getThreshold 获取指定币种的阈值(优先 per-coin, 否则用全局)
func (e *MLEngine) getThreshold(symbol string) (longThr, shortThr float64) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if t, ok := e.perCoinThresholds[symbol]; ok {
		return t.Long, t.Short
	}
	return e.thresholds.Long, e.thresholds.Short
}

// ShouldTradeWithSymbol 带币种感知的阈值决策
func (e *MLEngine) ShouldTradeWithSymbol(symbol string, features []float64, atrPct float64) (direction string, confidence float64) {
	probs := e.Predict(features)
	longProb := probs[0]
	shortProb := probs[1]
	holdProb := probs[2]
	RecordScanProb(longProb, shortProb) // [2026-09-13] 扫描摘要统计(见 scanstats.go)

	// [2026-09-12 P1修复] 原此处提前 return(不带 IncHold), 使下方带计数的同条件分支永不可达
	//   -> IncHold() 从不执行 -> Stats().pass_rate 恒为 100% -> "0信号"类故障在监控页不可见。
	// 删掉这次提前 return, 保留下方带计数的分支(行为一致: 都是 hold 时不交易)。
	longThr, shortThr := e.getThreshold(symbol)
	if atrPct > 1.5 {
		longThr += 0.05
		shortThr += 0.05
	}

	// [2026-08-30 修复] 原逻辑要求 long>short 且 short>long，在单边市里会完全压制一方
	// 改为：先判 hold 观望，再独立判 long/short，取概率更大的一方
	if holdProb > e.thresholds.Hold {
		e.IncHold()
		return "", holdProb
	}

	longPass := longProb > longThr && longProb > holdProb
	shortPass := shortProb > shortThr && shortProb > holdProb

	// [2026-09-06 v1.63.2] 近阈值信号可视化: 概率摸到阈值-0.07以内但未过, 打一条
	// 让用户能看到"模型离开仓差多少"(如凌晨死水时段 max prob 通常 0.40~0.50).
	if !longPass && !shortPass && (longProb > longThr-0.07 || shortProb > shortThr-0.07) {
		// [2026-09-07 诊断] 附带打印 atrPct[12] 与 CS[26..28]/CTX[29..31]。
		// 目的: 验证实盘截面/上下文特征是否恒为退化值(CS=50, CTX=0)——即 csTabs 未就绪
		// 或 universe 与训练端不一致, 这是 conf 上尾被削平(0.742→0.523)的头号嫌疑。
		if len(features) >= 32 && GateLogVerbose { // [2026-09-08] 默认静默(每20秒刷屏), GATE_LOG=1 时输出
			logInfo("ml_engine", "[信号边缘] %s lp=%.3f sp=%.3f hp=%.3f (long阈值%.2f) atr=%.3f CS=[%.1f,%.1f,%.1f] CTX=[%.3f,%.3f,%.1f]",
				symbol, longProb, shortProb, holdProb, longThr, atrPct,
				features[26], features[27], features[28], features[29], features[30], features[31])
		} else {
			if GateLogVerbose {
				logInfo("ml_engine", "[信号边缘] %s lp=%.3f sp=%.3f hp=%.3f (long阈值%.2f) atr=%.3f feat=%d",
					symbol, longProb, shortProb, holdProb, longThr, atrPct, len(features))
			}
		}
	}

	if longPass && (!shortPass || longProb >= shortProb) {
		e.IncSignal("buy", longProb)
		// [2026-09-14 审计] 方向决策留痕: 事故复盘时"当时模型给的是 buy 还是 sell"是最关键
		//   的信息。此前只有 [信号] 行(过了全部门之后), 无法区分"模型没给 sell"与"给了被门拦"。
		//   这条只在模型出方向时打(≈13笔/天量级), 不刷屏; GATE_AUDIT=0 可关。
		if GateLogAudit {
			logInfo("ml_engine", "[ML方向] %s buy lp=%.4f sp=%.4f hp=%.4f (阈值 L%.2f/S%.2f) atr=%.3f",
				symbol, longProb, shortProb, holdProb, longThr, shortThr, atrPct)
		}
		return "buy", longProb
	}
	if shortPass && (!longPass || shortProb > longProb) {
		e.IncSignal("sell", shortProb)
		if GateLogAudit {
			logInfo("ml_engine", "[ML方向] %s sell lp=%.4f sp=%.4f hp=%.4f (阈值 L%.2f/S%.2f) atr=%.3f",
				symbol, longProb, shortProb, holdProb, longThr, shortThr, atrPct)
		}
		return "sell", shortProb
	}

	e.IncHold()
	return "", 0
}

// predictTree 递归预测
func predictTree(node *GBMNode, features []float64) float64 {
	if node == nil {
		return 0
	}
	if node.LeafValue != nil {
		return *node.LeafValue
	}
	if node.SplitFeature >= len(features) {
		// 特征越界, 走默认方向
		if node.DefaultLeft {
			return predictTree(node.LeftChild, features)
		}
		return predictTree(node.RightChild, features)
	}

	val := features[node.SplitFeature]
	goLeft := false
	if node.DecisionType == "<=" {
		goLeft = val <= node.Threshold
	} else { // ">"
		goLeft = val > node.Threshold
	}

	if goLeft {
		return predictTree(node.LeftChild, features)
	}
	return predictTree(node.RightChild, features)
}

// Predict 推理: 返回各类别概率 [LONG, SHORT, HOLD] 或回归值
func (e *MLEngine) Predict(features []float64) [3]float64 {
	e.mu.RLock()
	defer e.mu.RUnlock()

	// [2026-09-04] 提取维度可能 > 模型维度(46维提取, 41维模型未上线动量维): 截断尾部(动量维 f[41..45])。
	// 截断后 Go 提取维度 == 模型 feature_count, 生产照常运行; mom46 上线后 featLen=46 自动用满。
	// 提取维度 < 模型维度: 致命(特征缺失), 返回中性。
	if len(features) != e.featLen {
		if len(features) > e.featLen {
			features = features[:e.featLen]
		} else {
			// [2026-09-11 SG-P0-3修复] 原来静默返回中性=全HOLD停机且无任何日志(62维趋势模型无路由会触发)
			// [2026-09-12 加强] 只打一次 -> 节流持续告警(每5分钟): 一次性日志在刷屏日志里会被淹没,
			//   而"维度不足=永不开仓"是最难发现的故障(引擎看起来在跑), 必须让它持续可见
			e._dimWarnCount++
			if e._dimWarnCount == 1 || time.Since(e._dimWarnAt) > 5*time.Minute {
				e._dimWarnAt = time.Now()
				logInfo("ml_engine", "[ML严重][第%d次] 特征维度不足: 提取%d < 模型%d -> 全部返回中性0.33(等效停机)! 请检查模型维度与特征路由", e._dimWarnCount, len(features), e.featLen)
			}
			return [3]float64{0.33, 0.33, 0.34}
		}
	}

	if e.isRegression {
		// 回归模型: 所有树输出一个raw return值
		sum := 0.0
		for i := range e.trees[0] {
			sum += predictTree(&e.trees[0][i].Root, features)
		}
		// sum 是预测的 future_return (百分比)
		// 正=做多, 负=做空, 绝对值=置信度
		return [3]float64{sum, -sum, 0.0}
	}

	if e.isBinary {
		// LightGBM binary格式: 所有树输出一个raw score
		// shortProb = sigmoid(score), longProb = 1 - shortProb, hold = 0
		sum := 0.0
		for i := range e.trees[0] {
			sum += predictTree(&e.trees[0][i].Root, features)
		}
		// Sigmoid
		shortProb := 1.0 / (1.0 + math.Exp(-sum))
		if shortProb < 0 {
			shortProb = 0
		} else if shortProb > 1 {
			shortProb = 1
		}
		return [3]float64{1.0 - shortProb, shortProb, 0.0}
	}

	// 标准multiclass格式: Softmax
	rawScores := make([]float64, e.numClass)
	for classIdx := 0; classIdx < e.numClass; classIdx++ {
		sum := 0.0
		for i := range e.trees[classIdx] {
			sum += predictTree(&e.trees[classIdx][i].Root, features)
		}
		rawScores[classIdx] = sum
	}

	maxScore := rawScores[0]
	for _, s := range rawScores {
		if s > maxScore {
			maxScore = s
		}
	}
	expSum := 0.0
	exps := make([]float64, e.numClass)
	for i, s := range rawScores {
		exps[i] = math.Exp(s - maxScore)
		expSum += exps[i]
	}

	var probs [3]float64
	for i, e := range exps {
		probs[i] = e / expSum
	}

	// === Step 5c: Platt 校准 ===
	for i := range probs {
		if i < len(e.plattA) && i < len(e.plattB) {
			A := e.plattA[i]
			B := e.plattB[i]
			p := probs[i]
			if p > 0 && p < 1 {
				logit := math.Log(p / (1 - p + 1e-10))
				calibrated := 1.0 / (1.0 + math.Exp(-(A*logit + B)))
				probs[i] = calibrated
			}
		}
	}

	// 归一化: Platt 校准后概率和可能不等于1
	sum := probs[0] + probs[1] + probs[2]
	if sum > 0 {
		probs[0] /= sum
		probs[1] /= sum
		probs[2] /= sum
	}

	// [2026-09-11 防方向反转] 重排为规范顺序 [long, short, hold]
	// 趋势模型 class_order=["short","hold","long"] 时, classOrder={2,0,1}
	if e.classOrder != [3]int{0, 1, 2} {
		probs = [3]float64{probs[e.classOrder[0]], probs[e.classOrder[1]], probs[e.classOrder[2]]}
	}

	return probs
}

// ShouldTrade 根据概率+阈值决定是否交易, 返回方向("buy"/"sell/"")和置信度
func (e *MLEngine) ShouldTrade(features []float64, atrPct float64) (direction string, confidence float64) {
	probs := e.Predict(features)
	longProb := probs[0]
	shortProb := probs[1]
	holdProb := probs[2]

	// HOLD概率高 → 观望
	if holdProb > e.thresholds.Hold {
		return "", holdProb
	}

	longThr := e.thresholds.Long
	shortThr := e.thresholds.Short
	if atrPct > 1.5 {
		longThr += 0.05
		shortThr += 0.05
	}

	// [2026-08-30 修复] 同 ShouldTradeWithSymbol：去掉 >对立方向 强制条件
	longPass := longProb > longThr && longProb > holdProb
	shortPass := shortProb > shortThr && shortProb > holdProb

	if longPass && (!shortPass || longProb >= shortProb) {
		return "buy", longProb
	}
	if shortPass && (!longPass || shortProb > longProb) {
		return "sell", shortProb
	}
	return "", 0
}

// FeatureCount 返回特征维度
func (e *MLEngine) FeatureCount() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.featLen
}

// UpdateModel 热更新模型
func (e *MLEngine) UpdateModel(path string) error {
	engine, err := LoadMLEngine(path)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.trees = engine.trees
	e.numClass = engine.numClass
	e.featLen = engine.featLen
	e.thresholds = engine.thresholds
	// [2026-09-11 SG-P0-2修复] 原来只拷4字段, 漏: classOrder(不更新->热更换反序模型会多空反转)
	//   plattA/B(校准失效), isBinary, perCoinThresholds
	e.classOrder = engine.classOrder
	e.plattA = engine.plattA
	e.plattB = engine.plattB
	e.isBinary = engine.isBinary
	e.perCoinThresholds = engine.perCoinThresholds
	log.Printf("[ML] UpdateModel: 树=%d 维=%d classOrder=%v 阈值=L%.2f/S%.2f/H%.2f perCoin=%d",
		e.treeCount, e.featLen, e.classOrder, e.thresholds.Long, e.thresholds.Short, e.thresholds.Hold, len(e.perCoinThresholds))
	return nil
}
