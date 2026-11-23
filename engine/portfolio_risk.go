package engine

import (
	"fmt"
	"log"
	"math"
	"quant-engine/okx"
	"quant-engine/trade"
	"sync"
)

// varExemptEquity 组合VaR缩仓的豁免门槛。权益低于此值时不做VaR缩仓——
// 见 CheckPortfolioRisk 第4步注释。
// v1.33.3: 从 50 提到 200。实测小账户($115)下 VaR 缩仓把第一仓外的所有仓
// 砍到 30%，造成"一个巨仓 + 一堆零头"的严重不均衡（LPT $27 vs 后续 $2~4）。
// 小账户每仓本身很小，VaR 缩仓无风控意义反而破坏均衡，故扩大豁免范围。
const varExemptEquity = 200.0

// corrStrongPDefault [2026-11-23 相关闸强信号豁免] LR 强空信号(p<=此值)不因相关性拒单。
// 回测 exp_corrsplit_1123.py(3年生产口径, CORR 0.85): 被拦 42 笔均 r+1.54%/胜率 95% =
// 好单被冤杀, 但"按关联仓盈利放行"不赚(床位置换), 只有"强信号放行"(m4)救回单质量最高
// (+2.58%/100% 胜)且总账不劣(7926 vs 硬拒 7904, 差在回撤刹车路径噪音带内)。
// env CORR_STRONG_P 可覆盖默认值(不改 config.json)。判定唯一出处 trade.StrongLRShort。
const corrStrongPDefault = 0.32

// PortfolioRiskManager 组合级风险管理器
type PortfolioRiskManager struct {
	mu                   sync.RWMutex
	MaxPortfolioDrawdown float64 // 最大组合回撤%（默认20%）
	MaxCorrelation       float64 // 最大相关系数阈值（默认0.85）// [2026-11-12] 0.70->0.85: 3年回放 0.70 近乎空转(被拒147候选65%同bar被顶替/每笔-0.001pp/MDD 0.0pp), 0.85 只拦真重复暴露(3年20-53笔); 0.70 会砍 LRCX-vs-SOXL 0.85 这类强单(被拒单均+0.572%=全样本1.55倍)
	VaRConfidence        float64 // VaR置信度（默认0.95）
	VaRHorizonDays       int     // VaR时间跨度（天，默认1）
	// 历史收益缓存: symbol -> log returns
	returnCache map[string][]float64
}

// NewPortfolioRiskManager 创建组合风险管理器
func NewPortfolioRiskManager() *PortfolioRiskManager {
	return &PortfolioRiskManager{
		MaxPortfolioDrawdown: 0.20, // 20%
		MaxCorrelation:       0.85,
		VaRConfidence:        0.95,
		VaRHorizonDays:       1,
		returnCache:          make(map[string][]float64),
	}
}

// UpdateReturnCache 更新某币种的历史收益序列（从K线缓存计算）
func (prm *PortfolioRiskManager) UpdateReturnCache(symbol string, candles []okx.Candle) {
	if len(candles) < 2 {
		return
	}
	returns := make([]float64, len(candles)-1)
	for i := 1; i < len(candles); i++ {
		if candles[i-1].Close > 0 {
			returns[i-1] = math.Log(candles[i].Close / candles[i-1].Close)
		}
	}
	// 只保留最近200个收益数据点
	if len(returns) > 200 {
		returns = returns[len(returns)-200:]
	}
	prm.mu.Lock()
	prm.returnCache[symbol] = returns
	prm.mu.Unlock()
}

// CheckPortfolioRisk 检查组合级风险
// 返回: allowed (是否允许开仓), reason (原因), suggestedSize (建议仓位大小，<0表示用原仓位)
func (prm *PortfolioRiskManager) CheckPortfolioRisk(
	newSymbol string,
	newDirection string,
	positions map[string]*trade.Position,
	warmupCache map[string][]okx.Candle,
	peakEquity float64,
	currentEquity float64,
	sigStrategy string,
	sigScore float64,
) (allowed bool, reason string, suggestedSize float64) {
	// 1. 组合回撤检查：用户2026-08-15明确要求彻底移除（"回撤刹车直接去掉不要"）。
	// 原逻辑在权益>=varExemptEquity(200)时硬禁开仓+接近上限缩仓，小账户运行时是no-op，
	// 但代码层面不再保留任何回撤触发的禁开仓/缩仓。账户级风险交由用户自负。
	// 保留下方相关性/VaR检查（它们是独立的风控维度，不属于"回撤刹车"）。

	// 2. 更新新币种的收益缓存
	if candles, ok := warmupCache[newSymbol]; ok && len(candles) >= 30 {
		prm.UpdateReturnCache(newSymbol, candles)
	}

	// 3. 检查与现有持仓的相关性
	prm.mu.RLock()
	newReturns := prm.returnCache[newSymbol]
	prm.mu.RUnlock()

	if len(newReturns) >= 20 {
		for sym, pos := range positions {
			if sym == newSymbol {
				continue
			}
			// 同方向才需要检查相关性（对冲仓位相关性不是问题）
			if pos.Side != newDirection {
				continue
			}
			// 更新该持仓币种的收益缓存
			if candles, ok := warmupCache[sym]; ok && len(candles) >= 30 {
				prm.UpdateReturnCache(sym, candles)
			}
			prm.mu.RLock()
			existingReturns := prm.returnCache[sym]
			prm.mu.RUnlock()

			if len(existingReturns) >= 20 {
				corr := CalcCorrelation(newReturns, existingReturns)
				if math.Abs(corr) > prm.MaxCorrelation {
					// [2026-11-23 强信号豁免] LR 强空(p<=CORR_STRONG_P)不因相关性拒单 ——
					// 3年回测被拦单均+1.54%/胜率95%(好单被冤杀), 强信号放行救回单+2.58%/100%胜、总账不劣。
					// 只豁免相关闸, VaR 缩放照常。判定唯一出处 trade.StrongLRShort(score=conf=1-p)。
					if trade.StrongLRShort(sigStrategy, sigScore, envFloat("CORR_STRONG_P", corrStrongPDefault)) {
						log.Printf("[组合风控] %s 强信号豁免相关闸: 与%s |corr|=%.2f > %.2f (p=%.3f)",
							newSymbol, sym, corr, prm.MaxCorrelation, 1.0-sigScore)
						continue
					}
					return false, fmt.Sprintf("与%s相关系数%.2f > %.2f上限，拒绝开仓",
						sym, corr, prm.MaxCorrelation), 0
				}
			}
		}
	}

	// 4. 组合VaR检查：已有持仓的组合VaR不能太大
	// 小账户豁免：VaR 上限是权益的 15%，但单个 $10 名义值仓位自身的日波动风险就有 $1.5 量级，
	// 权益低于 varExemptEquity 时这条必然触发（实测 $5.6 权益恒定缩到 34%），
	// 等于把每笔金额固定打三折而非按风险调节 —— 对小账户直接跳过。
	if len(positions) > 0 && currentEquity >= varExemptEquity {
		portfolioVaR := prm.calcPortfolioVaR(positions)
		// VaR超过总权益15%时发出警告并缩仓
		if currentEquity > 0 && portfolioVaR > currentEquity*0.15 {
			scale := currentEquity * 0.15 / portfolioVaR
			if scale < 0.3 {
				scale = 0.3
			}
			if suggestedSize == 0 || scale < suggestedSize {
				suggestedSize = scale
			}
			log.Printf("[组合风控] 组合VaR=$%.2f 占权益%.1f%% 仓位缩放%.0f%%",
				portfolioVaR, portfolioVaR/currentEquity*100, scale*100)
		}
	}

	if suggestedSize == 0 {
		suggestedSize = 1.0 // 默认不缩放
	}
	return true, "通过", suggestedSize
}

// calcPortfolioVaR 计算组合VaR（协方差矩阵法：用相关系数加权，不再假设不相关）
// [P2-6 Fix] 原实现用 sumSq(sqrt of sum of squares) 假设各持仓收益不相关，
// 但加密货币合约高度相关（BTC 带头），实际组合 VaR 被低估 → 缩仓不足。
// 改用协方差矩阵：portfolioVaR = sqrt(w' * Σ * w)，其中 w 为各资产 VaR，Σ 为相关系数矩阵。
func (prm *PortfolioRiskManager) calcPortfolioVaR(positions map[string]*trade.Position) float64 {
	prm.mu.RLock()
	defer prm.mu.RUnlock()

	// 收集有效的持仓及其 VaR、notional
	type vaR struct {
		sym  string
		v    float64
		w    float64
	}
	var vars []vaR
	for sym, pos := range positions {
		returns, ok := prm.returnCache[sym]
		if !ok || len(returns) < 10 {
			continue
		}
		// [P2复查] Size带符号(空单为负): 负名义会把VaR算成负值->风险低估
		notional := pos.EntryPrice * math.Abs(pos.Size)
		if pos.CtVal > 0 {
			notional *= pos.CtVal
		}
		v := CalcVaR(returns, prm.VaRConfidence, notional)
		w := notional
		if w <= 0 {
			w = 1.0
		}
		vars = append(vars, vaR{sym: sym, v: v, w: w})
	}

	if len(vars) == 0 {
		return 0
	}

	// 单资产直接返回（无协方差）
	if len(vars) == 1 {
		return vars[0].v
	}

	// 构建相关系数矩阵并计算加权组合 VaR
	totalW := 0.0
	for _, v := range vars {
		totalW += v.w
	}
	if totalW <= 0 {
		return 0
	}

	// portfolioVaR = sqrt( sum_i w̃_i²·VaR_i² + 2·sum_{i<j} w̃_i·w̃_j·corr(i,j)·VaR_i·VaR_j )
	// 其中 σ_ij = corr(i,j) * VaR_i/VaR_j 的协方差近似
	// [P2-② 2026-10-21 VaR 双计修复] 原实现遍历全矩阵(i,j 全序)对非对角项又 ×2 —— (i,j) 与 (j,i)
	//   各被记一次再翻倍 = 非对角项 4 倍计, 两完全相关资产的组合 VaR 被抬高 22%(sqrt(1.5)≈1.2247)。
	//   现改 j>i 半矩阵 + 非对角项 ×2(对称项一次算全), 校验: 两完全相关等名义资产 → 组合VaR == 单资产VaR(权重归一)。
	var portfolioVar float64
	for i, vi := range vars {
		wi := vi.w / totalW
		portfolioVar += wi * wi * vi.v * vi.v // 对角线: 方差项
		for j := i + 1; j < len(vars); j++ {
			vj := vars[j]
			wj := vj.w / totalW
			// 非对角线: 协方差 = corr * std_i * std_j，用 VaR 近似 std; ×2 = (i,j)+(j,i) 对称项
			corr := prm.cachedCorrelation(vi.sym, vj.sym)
			portfolioVar += 2 * wi * wj * corr * vi.v * vj.v
		}
	}
	if portfolioVar <= 0 {
		return 0
	}
	return math.Sqrt(portfolioVar)
}

// cachedCorrelation 取两个币种收益的相关系数（缓存避免重复计算）
func (prm *PortfolioRiskManager) cachedCorrelation(symA, symB string) float64 {
	if symA == symB {
		return 1.0
	}
	prm.mu.RLock()
	defer prm.mu.RUnlock()
	return CalcCorrelation(prm.returnCache[symA], prm.returnCache[symB])
}

// CalcVaR 计算VaR（参数法）
// 使用正态分布假设：VaR = μ - z * σ （负值表示损失）
// z为置信度对应的分位数，σ为收益标准差
// notional为名义价值，用于将相对VaR转换为绝对VaR
func CalcVaR(returns []float64, confidence float64, notional float64) float64 {
	if len(returns) < 2 || notional <= 0 {
		return 0
	}

	// 计算收益的均值和标准差
	mean := 0.0
	for _, r := range returns {
		mean += r
	}
	mean /= float64(len(returns))

	variance := 0.0
	for _, r := range returns {
		diff := r - mean
		variance += diff * diff
	}
	variance /= float64(len(returns) - 1) // 无偏估计
	std := math.Sqrt(variance)

	// 置信度对应的z分数（正态分布近似）
	// 95% -> 1.645, 99% -> 2.326
	z := normInv(confidence)

	// VaR = notional * (z * σ - μ)
	// 正值表示风险损失金额
	varAmount := notional * (z*std - mean)
	if varAmount < 0 {
		varAmount = 0
	}
	return varAmount
}

// CalcCorrelation 计算两个价格序列的Pearson相关系数
// 输入为收益率序列（log returns）
func CalcCorrelation(a, b []float64) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n < 2 {
		return 0
	}

	// 只用最近min(len(a), len(b))个数据点对齐
	aStart := len(a) - n
	bStart := len(b) - n

	// 计算均值
	meanA, meanB := 0.0, 0.0
	for i := 0; i < n; i++ {
		meanA += a[aStart+i]
		meanB += b[bStart+i]
	}
	meanA /= float64(n)
	meanB /= float64(n)

	// 计算协方差和方差
	covAB := 0.0
	varA := 0.0
	varB := 0.0
	for i := 0; i < n; i++ {
		da := a[aStart+i] - meanA
		db := b[bStart+i] - meanB
		covAB += da * db
		varA += da * da
		varB += db * db
	}

	denom := math.Sqrt(varA * varB)
	if denom < 1e-15 {
		return 0
	}
	return covAB / denom
}

// CalcKellySize 基于凯利准则计算建议仓位比例
// winRate: 胜率, avgWin: 平均盈利%, avgLoss: 平均亏损% (正值)
// 返回建议的仓位占比 (0~1)
func CalcKellySize(winRate, avgWin, avgLoss float64) float64 {
	if avgLoss <= 0 || winRate <= 0 || winRate >= 1 {
		return 0.25 // 默认25%
	}
	// Kelly公式: f* = (p*b - q) / b
	// p = winRate, q = 1-p, b = avgWin/avgLoss
	b := avgWin / avgLoss
	kelly := (winRate*b - (1 - winRate)) / b
	// 半凯利（更保守）和上限
	kelly = kelly * 0.5
	if kelly < 0.05 {
		kelly = 0.05 // 最小5%
	}
	if kelly > 0.25 {
		kelly = 0.25 // 最大25%
	}
	return kelly
}

// normInv 正态分布分位函数的近似（Abramowitz & Stegun近似）
// 精度约 4.5×10^-4，足够用于VaR计算
func normInv(p float64) float64 {
	if p <= 0 {
		return -4.0
	}
	if p >= 1 {
		return 4.0
	}
	// 对称性处理
	if p < 0.5 {
		return -normInv(1 - p)
	}

	// 常数
	const (
		a0 = 2.515517
		a1 = 0.802853
		a2 = 0.010328
		b1 = 1.432788
		b2 = 0.189269
		b3 = 0.001308
	)

	t := math.Sqrt(-2 * math.Log(1-p))
	return t - (a0+a1*t+a2*t*t)/(1+b1*t+b2*t*t+b3*t*t*t)
}
