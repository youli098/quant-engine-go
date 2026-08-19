package engine

import (
	"fmt"
	"math"
	"os"
	"quant-engine/okx"
	"sort"
	"strconv"
	"sync"
	"time"
)

// AdxMin regime趋势门槛: ADX>AdxMin判趋势(bull/bear), 否则range。回测可env覆盖。
var AdxMin = 25.0

func init() {
	if v := os.Getenv("ADX_MIN"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			AdxMin = f
		}
	}
}

// RegimeState 单个symbol的市场状态
type RegimeState struct {
	State      string  // bull/bear/range/volatile
	Trend      float64 // EMA20-EMA50 差值%
	Volatility float64 // 当前ATR% (ATR/价格)
	VolPct     float64 // 波动率分位数(0-100)
	Ema20      float64
	Ema50      float64
	UpdatedAt  time.Time
}

// Regime 市场状态描述（兼容旧代码）
type Regime = RegimeState

// RegimeEngine 市场状态识别引擎（支持多symbol）
type RegimeEngine struct {
	mu          sync.RWMutex
	states      map[string]*RegimeState // symbol -> state
	updateFreq  int                     // 更新频率(主循环cycle数)
	lastCycle   map[string]int         // [2026-08-17 修复] per-symbol 上次更新cycle（之前是全局，导致大量币种永远不更新）
	globalCycle int                     // 全局cycle计数（供ClassifyAll频率控制）
}

// NewRegimeEngine 创建市场状态引擎
// updateFreq: 每多少个主循环周期更新一次(12=1分钟, 120=10分钟)
func NewRegimeEngine(updateFreq int) *RegimeEngine {
	return &RegimeEngine{
		states:     make(map[string]*RegimeState),
		updateFreq: updateFreq,
		lastCycle:  make(map[string]int),
	}
}

// Update 更新指定symbol的市场状态(从K线缓存计算)
func (r *RegimeEngine) Update(symbol string, candles []okx.Candle, currentCycle int) {
	if len(candles) < 60 {
		return
	}
	// [2026-08-17 修复] per-symbol 频率控制（之前是全局 lastCycle，一币更新后所有币被跳过）
	if currentCycle-r.lastCycle[symbol] < r.updateFreq && r.lastCycle[symbol] > 0 {
		return
	}
	// [2026-08-17 修复] currentCycle=0 时不更新 lastCycle（供 ClassifyAll 一次性全量更新用）
	if currentCycle > 0 {
		r.lastCycle[symbol] = currentCycle
	}

	closes := make([]float64, len(candles))
	highs := make([]float64, len(candles))
	lows := make([]float64, len(candles))
	for i, c := range candles {
		closes[i] = c.Close
		highs[i] = c.High
		lows[i] = c.Low
	}

	ema20 := calcRegimeEMA(closes, 20)
	ema50 := calcRegimeEMA(closes, 50)
	if ema50 <= 0 {
		return
	}

	// 趋势: EMA20相对EMA50的偏离%
	trend := (ema20 - ema50) / ema50 * 100

	// ATR(14)
	atr := calcRegimeATR(highs, lows, closes, 14)
	currentPrice := closes[len(closes)-1]
	if currentPrice <= 0 {
		return
	}
	atrPct := atr / currentPrice * 100

	// 波动率分位数(最近50个ATR%值)
	atrHistory := make([]float64, 0)
	for i := maxInt(14, len(candles)-50); i < len(candles); i++ {
		a := calcRegimeATR(highs[:i+1], lows[:i+1], closes[:i+1], 14)
		if closes[i] > 0 {
			atrHistory = append(atrHistory, a/closes[i]*100)
		}
	}
	volPct := percentileRank(atrHistory, atrPct)

	// ADX趋势强度(Wilder平滑ADX)
	adx, pdi, mdi := calcRegimeADX(highs, lows, closes, 14)

	// 分类: ADX>AdxMin(默认25)=强趋势, ADX>20=弱趋势(依赖trend方向), 否则震荡
	state := "range"
	if adx > AdxMin { // 回测可env覆盖(ADX_MIN), 默认25
		if pdi > mdi {
			state = "bull"
		} else {
			state = "bear"
		}
	} else if adx > 20 { // 弱趋势区间：需trend方向确认，不可单独作为趋势判定
		if trend > 0 {
			state = "bull"
		} else {
			state = "bear"
		}
	}

	regime := &RegimeState{
		State:      state,
		Trend:      trend,
		Volatility: atrPct,
		VolPct:     volPct,
		Ema20:      ema20,
		Ema50:      ema50,
		UpdatedAt:  time.Now(),
	}

	r.mu.Lock()
	r.states[symbol] = regime
	r.mu.Unlock()
}

// GetRegimeFor 获取指定symbol的市场状态
func (r *RegimeEngine) GetRegimeFor(symbol string) RegimeState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if st, ok := r.states[symbol]; ok {
		return *st
	}
	return RegimeState{State: "range"}
}

// FormatLog 格式化日志输出
func (r *RegimeEngine) FormatLog(symbol string) string {
	st := r.GetRegimeFor(symbol)
	return fmt.Sprintf("[市场状态] %s regime=%s ema20=%.4f ema50=%.4f vol=%.1f%%",
		symbol, st.State, st.Ema20, st.Ema50, st.VolPct)
}

// ClassifyAll 对所有symbol分类市场状态（在refreshWarmupCache后调用）
func (e *Engine) ClassifyAll() {
	if e.regimeEngine == nil {
		return
	}

	// [2026-08-17] regime 数据源从 1H(cache1H) 改回 4H(warmupCache)。
	// 回测实证(REGIME_TF=1H vs 4H, 157币×60天): 4H regime 使做多PF 1.22→1.27、做空PF 1.23→1.37,
	// 且做空信号量反而+6%(571→608笔), 1H regime 在实盘硬编码反而用了更差的周期。
	// warmupCache 由 engine.refreshWarmupCache() 每10分钟刷新4H K线(300根≈62.5天), 数据现成。
	e._warmupCacheMu.RLock()
	snapshot := make(map[string][]okx.Candle, len(e.warmupCache))
	for sym, candles := range e.warmupCache {
		snapshot[sym] = candles
	}
	e._warmupCacheMu.RUnlock()

	for sym, candles := range snapshot {
		if len(candles) < 60 {
			continue
		}
		e.regimeEngine.Update(sym, candles, 0) // currentCycle=0 bypasses freq check
		// 只打印主要币种的状态
		if sym == "BTC-USDT-SWAP" || sym == "ETH-USDT-SWAP" {
			e.addLog(e.regimeEngine.FormatLog(sym))
		}
	}
}

// GetRegime 获取指定symbol的市场状态
func (e *Engine) GetRegime(symbol string) RegimeState {
	if e.regimeEngine == nil {
		return RegimeState{State: "range"}
	}
	return e.regimeEngine.GetRegimeFor(symbol)
}

// calcRegimeEMA 计算EMA（regime内部用）
func calcRegimeEMA(closes []float64, period int) float64 {
	if len(closes) < period {
		return 0
	}
	k := 2.0 / float64(period+1)
	ema := 0.0
	for i := 0; i < period; i++ {
		ema += closes[i]
	}
	ema /= float64(period)
	for i := period; i < len(closes); i++ {
		ema = closes[i]*k + ema*(1-k)
	}
	return ema
}

// calcRegimeATR 计算ATR(Average True Range)
func calcRegimeATR(highs, lows, closes []float64, period int) float64 {
	if len(closes) < period+1 {
		return 0
	}
	trs := make([]float64, 0, len(closes)-1)
	for i := 1; i < len(closes); i++ {
		tr := math.Max(highs[i]-lows[i],
			math.Max(math.Abs(highs[i]-closes[i-1]), math.Abs(lows[i]-closes[i-1])))
		trs = append(trs, tr)
	}
	if len(trs) < period {
		return 0
	}
	// EMA方式计算ATR
	atr := 0.0
	for i := 0; i < period; i++ {
		atr += trs[i]
	}
	atr /= float64(period)
	k := 2.0 / float64(period+1)
	for i := period; i < len(trs); i++ {
		atr = trs[i]*k + atr*(1-k)
	}
	return atr
}

// calcRegimeADX 计算ADX(Average Directional Index)
// 返回: ADX值(Wilder平滑后的DX序列), +DI, -DI
// [2026-08-18 修复] 原实现只返回单点DX，现收集完整DX序列做Wilder平滑得真正ADX
func calcRegimeADX(highs, lows, closes []float64, period int) (float64, float64, float64) {
	if len(closes) < period*2 {
		return 0, 0, 0
	}
	pdm := make([]float64, 0, len(closes)-1)
	mdm := make([]float64, 0, len(closes)-1)
	trs := make([]float64, 0, len(closes)-1)
	for i := 1; i < len(closes); i++ {
		hd := highs[i] - highs[i-1]
		ld := lows[i-1] - lows[i]
		if hd > ld && hd > 0 {
			pdm = append(pdm, hd)
		} else {
			pdm = append(pdm, 0)
		}
		if ld > hd && ld > 0 {
			mdm = append(mdm, ld)
		} else {
			mdm = append(mdm, 0)
		}
		tr := math.Max(highs[i]-lows[i],
			math.Max(math.Abs(highs[i]-closes[i-1]), math.Abs(lows[i]-closes[i-1])))
		trs = append(trs, tr)
	}
	if len(trs) < period {
		return 0, 0, 0
	}
	// EMA平滑
	k := 2.0 / float64(period+1)
	atr := 0.0
	pdiSmooth := 0.0
	mdiSmooth := 0.0
	for i := 0; i < period; i++ {
		atr += trs[i]
		pdiSmooth += pdm[i]
		mdiSmooth += mdm[i]
	}
	atr /= float64(period)
	pdiSmooth /= float64(period)
	mdiSmooth /= float64(period)

	// 收集DX序列
	dxHistory := make([]float64, 0)
	plusDI := 0.0
	minusDI := 0.0
	for i := period; i < len(trs); i++ {
		atr = trs[i]*k + atr*(1-k)
		pdiSmooth = pdm[i]*k + pdiSmooth*(1-k)
		mdiSmooth = mdm[i]*k + mdiSmooth*(1-k)
		if atr <= 0 {
			continue
		}
		plusDI = pdiSmooth / atr * 100
		minusDI = mdiSmooth / atr * 100
		diSum := plusDI + minusDI
		if diSum <= 0 {
			continue
		}
		dx := math.Abs(plusDI-minusDI) / diSum * 100
		dxHistory = append(dxHistory, dx)
	}

	// Wilder平滑DX序列得ADX: ADX = (前ADX*(period-1) + 当前DX) / period
	adx := 0.0
	if len(dxHistory) == 0 {
		return 0, plusDI, minusDI
	}
	// 初始ADX = 前min(period, len)个DX的均值
	initPeriod := period
	if len(dxHistory) < initPeriod {
		initPeriod = len(dxHistory)
	}
	for i := 0; i < initPeriod; i++ {
		adx += dxHistory[i]
	}
	adx /= float64(initPeriod)
	// Wilder平滑
	wilderK := 1.0 / float64(period)
	for i := initPeriod; i < len(dxHistory); i++ {
		adx = dxHistory[i]*wilderK + adx*(1-wilderK)
	}
	return adx, plusDI, minusDI
}

// percentileRank 计算value在history中的分位数(0-100)
func percentileRank(history []float64, value float64) float64 {
	if len(history) == 0 {
		return 50
	}
	sorted := make([]float64, len(history))
	copy(sorted, history)
	sort.Float64s(sorted)
	count := 0
	for _, v := range sorted {
		if v < value {
			count++
		} else {
			break
		}
	}
	return float64(count) / float64(len(sorted)) * 100
}

// maxInt 返回两个int中较大的
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// String 返回市场状态描述
func (r RegimeState) String() string {
	return fmt.Sprintf("regime=%s trend=%.2f%% atr=%.2f%% volPct=%.0f%%",
		r.State, r.Trend, r.Volatility, r.VolPct)
}
