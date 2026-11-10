package signal

import (
	"fmt"
	"math"
	"os"
	"quant-engine/okx"
	"strconv"
	"strings"
	"sync"
	"time"
)


// Signal 交易信号
type Signal struct {
	Direction string  // "buy" / "sell"
	Score     float64 // 信号强度 0-1
	Reason    string
	Price     float64
	Symbol    string
	Deviation float64 // 偏离度%
	AtrPct    float64 // 当前ATR占价格百分比%（排序用：标准化异常度分母）
	Strength  float64 // 仓位调整系数 0.5-1.5 (RSI越极端越大)
	SLPct     float64 // 该信号的止损%（做多/做空不同）
	TPPct     float64 // 该信号的止盈%
	Strategy  string  // 回测标记: "TREND"(趋势跟随) / ""(MR均值回归), 出场逻辑据此区分
	Seq       int     // [2026-09-21 LR接线] LR 模式币序排序键 (pack 内序号; 其余路径不设置)
	RefPx     float64 // 最后已收盘 Close；0=未知。calcStops 用 max(Price,RefPx) 加宽保护距离
	HoldMin   int     // [2026-10-21 超时口径修复] 策略声明持仓上限分钟(lr_long=180/lr_short=360); 0=未声明走全局兜底链(分桶+HOLD_SCALE+MAX_HOLD_MIN env)
	// LossExtend [2026-11-03] 超时亏损续期资格。只有 lr_short 置 true:
	//   到 hold_max 时若浮盈 <+3% 则继续持有到 (1+LOSS_EXT_X)×hold_max, 期间回到 +3% 落袋。
	//   默认 false = 到点就平, 行为与改造前完全一致。
	LossExtend bool
}

// Engine 信号引擎（MR做空+MR做多RSI过滤）
// ⚠️ 注意: 以下字段中带"【已废弃-主路径不读】"标记的, 实际信号生成(EvaluateMTF)不使用,
// 仅旧 Evaluate()/EvaluateStrategy() 路径使用(主循环已不调用)。改这些字段不会影响实盘信号,
// 真正生效的是下方包级 var(DevATRMultLong/SlAtrMult/RsiLongBase 等)或 config 注入。
type Engine struct {
	DevThreshold     float64 // 【已废弃-主路径不读】旧 Evaluate 做空偏离阈值%; 实盘做空用 DevATRMultShort×ATR
	DevThresholdLong float64 // 【已废弃-主路径不读】旧 Evaluate 做多偏离阈值%(=5.0); 实盘做多用 DevATRMultLong×ATR
	BearDevThreshold float64 // bear市场做空偏离阈值%（回测最优1%）
	SLPct            float64 // 【已废弃-主路径不读】仅 atrPct<=0 兜底分支用; 实盘用 slATRMultLong×ATR
	TPPct            float64 // 【已废弃-主路径不读】仅 atrPct<=0 兜底分支用; 实盘用 tpATRMult×ATR
	Fee              float64 // 手续费%
	DropTh           float64 // 24h下跌阈值%（保留兼容）
	RiseTh           float64 // 24h上涨阈值%（保留兼容）
	RSIPeriod        int     // RSI周期
	RSIOverSold      float64 // 【已废弃-主路径不读】旧 Evaluate 做多RSI上限(=25); 实盘做多用包级 RsiLongBase(=15)
	RSIOverBought    float64 // RSI超买阈值（保留兼容）
	BBPeriod         int     // BB周期（保留兼容）
	BBStdMult        float64 // BB标准差倍数（保留兼容）
	// 峰值追踪: 做多用(防接飞刀), 做空不用(MR逆势不等回落)
	peakDev5mLow map[string]float64 // 做多: 追踪dev5m最低值(负数)
	peakDev5mMu  sync.RWMutex

	// [2026-08-13 B2] 实时订单簿 OBI 做多过滤: 技术信号已过的候选币才拉簿(天然限频)
	// 只在 client 非空且 LONG_OBI_MIN>0 时启用; 回测器 NewEngine 不注入 client -> 自动跳过。
	obiClient *okx.Client

	// [2026-08-13 测量期] OI/多空比因子(仅打日志不拦截, 待数据决定融合方式)
	// oiClient 与 obiClient 可同一实例(client 同时支持 GetOrderBook/GetOpenInterest/GetLongShortRatio)
	oiClient  *okx.Client
	oiCacheMu sync.RWMutex
	oiCache   map[string]oiSample // 最近一次拉到的 OI/多空比 + 时间戳(算 OI 较1h前增幅用)

	// [2026-08-18] 趋势跟随EMA参数
	emaFastInt       int
	emaSlowInt       int
	// [2026-08-21] 价格回溯过滤（分钟）：信号方向需与近N分钟价格变化方向一致
	dirLookback      int

	// [2026-08-24] SL/TP/RSI参数 (恢复被意外删除的字段)
	rsiLongBase      float64 // RSI做多基础阈值
	slAtrMult        float64 // SL ATR倍数(做空)
	tpAtrMultShort   float64 // TP ATR倍数(做空)
	slAtrMultLong    float64 // SL ATR倍数(做多)
	tpAtrMult        float64 // TP ATR倍数
	devAtrMultLong   float64 // 回撤ATR倍数(做多)
	devAtrMultShort  float64 // 回撤ATR倍数(做空)
	slFloorPct       float64 // SL下限百分比
}

// oiSample OI/多空比采样(用于测量期日志 + 后续融合)
type oiSample struct {
	OI     float64   // 持仓量(张)
	LSR    float64   // 多空持仓人数比(>1 多头多)
	Ts     int64     // 采样时间戳(ms)
	LastOI float64   // 上一次采样 OI(算相邻增幅)
	OIHist []float64 // 最近N次OI采样(环形, 算较窗口前增幅; 容量8)
}

// === [2026-08-13 B2] OBI(订单簿不平衡)实时因子 ===
// 包级令牌桶: 限频 50/s(远低于 OKX 公开 API 10 req/s 限制), 所有币共享, 防限流。
var obiLimiter = struct {
	mu       sync.Mutex
	tokens   float64
	last     time.Time
	capacity float64
	rate     float64
}{capacity: 50, tokens: 50, rate: 50, last: time.Now()}

func obiAllow() bool {
	now := time.Now()
	obiLimiter.mu.Lock()
	defer obiLimiter.mu.Unlock()
	elapsed := now.Sub(obiLimiter.last).Seconds()
	obiLimiter.tokens += elapsed * obiLimiter.rate
	if obiLimiter.tokens > obiLimiter.capacity {
		obiLimiter.tokens = obiLimiter.capacity
	}
	obiLimiter.last = now
	if obiLimiter.tokens >= 1 {
		obiLimiter.tokens -= 1
		return true
	}
	return false
}

// calcOBI 计算订单簿不平衡度: (买盘总量 - 卖盘总量) / 总量, 范围 [-1, +1]
// bids/asks 为 GetOrderBook 返回的纯 size 数组 [s0,s1,...]（client.go 提取时只取了数量，丢弃了价格）
func calcOBI(bids, asks []float64) float64 {
	var bidVol, askVol float64
	for _, b := range bids {
		bidVol += b
	}
	for _, a := range asks {
		askVol += a
	}
	total := bidVol + askVol
	if total <= 0 {
		return 0
	}
	return (bidVol - askVol) / total
}

// SetClient 注入 OKX client(实盘 main.go 调用); 回测器不调用 -> obiClient=nil -> OBI 跳过。
func (e *Engine) SetClient(c *okx.Client) {
	e.obiClient = c
}

// SetOIClient 注入 OKX client 供 OI/多空比因子使用(测量期仅打日志不拦截)。
// 可与 obiClient 同一实例。回测器不调用 -> oiClient=nil -> 跳过。
func (e *Engine) SetOIClient(c *okx.Client) {
	e.oiClient = c
	if e.oiCache == nil {
		e.oiCache = make(map[string]oiSample)
	}
}

// getOI 测量期: 拉取 OI + 多空比, 打日志, 存缓存(供后续算 OI 窗口增幅)。
// 不拦截、不改信号逻辑。oiClient 为空(回测)直接返回。
// dir: "buy"/"sell" —— 区分做多/做空触发, 日志前缀标 [OI-做多]/[OI-做空]。
// 复用 obiLimiter 令牌桶限频(与 OBI 共享, 防 OKX 公开 API 限流)。
func (e *Engine) getOI(symbol, dir string) {
	if e.oiClient == nil || !obiAllow() {
		return
	}
	oi, err := e.oiClient.GetOpenInterest(symbol)
	if err != nil {
		// [吞错清理] OI查询失败此前静默return, 补上下文(symbol/操作名), 测量逻辑不变
		logWarn("signal", "[OI] %s GetOpenInterest失败: %v", symbol, err)
		return
	}
	oiVal, oiErr := strconv.ParseFloat(oi.OI, 64)
	if oiErr != nil {
		// [吞错清理] OI值解析失败此前静默按0, 补上下文(symbol/原始值)
		logWarn("signal", "[OI] %s OI值解析失败(oi=%q): %v", symbol, oi.OI, oiErr)
	}
	lsr := 0.0
	if r, err2 := e.oiClient.GetLongShortRatio(symbol, "5m"); err2 == nil {
		lsr = r // 返回 float64 直接是比值
	} else {
		// [吞错清理] 多空比查询失败此前静默留0, 补上下文(symbol/操作名)
		logWarn("signal", "[OI] %s GetLongShortRatio(5m)失败: %v", symbol, err2)
	}
	// 缓存: 与上一次采样比相邻增幅 + 窗口前(8次前)增幅
	e.oiCacheMu.Lock()
	prev, had := e.oiCache[symbol]
	hist := append(prev.OIHist, oiVal)
	if len(hist) > 8 {
		hist = hist[len(hist)-8:]
	}
	sample := oiSample{OI: oiVal, LSR: lsr, Ts: time.Now().UnixMilli(), LastOI: prev.OI, OIHist: hist}
	e.oiCache[symbol] = sample
	e.oiCacheMu.Unlock()
	tag := "[OI-做空]"
	if dir == "buy" {
		tag = "[OI-做多]"
	}
	if had && prev.OI > 0 {
		delta := (oiVal/prev.OI - 1) * 100
		// 窗口前增幅(8次采样前, 约数分钟~数十分钟跨度, 取决于触发频率)
		var winDelta float64
		if len(hist) >= 8 && hist[0] > 0 {
			winDelta = (oiVal/hist[0] - 1) * 100
		}
		// 做空 alpha 标记: OI 暴增(多头拥挤追涨)时做空更易回归; 做多反之(OI 暴增追涨=不做多)
		shortAlpha := ""
		if winDelta >= 8 {
			shortAlpha = " <<做空OI暴增"
		}
		logInfo("signal", "%s %s oi=%.0f oiΔ相邻%+.2f%% oiΔ窗口%+.2f%% lsr=%.3f (测量期,不拦截)%s",
			tag, symbol, oiVal, delta, winDelta, lsr, shortAlpha)
	} else {
		logInfo("signal", "%s %s oi=%.0f lsr=%.3f (首采样,测量期)", tag, symbol, oiVal, lsr)
	}
}

// NewEngine 创建信号引擎（MR做空+MR做多RSI过滤）
func NewEngine(devThreshold, slPct, tpPct, fee float64, slAtrMult, slAtrMultLong, tpAtrMult, devAtrMult, devAtrMultShort, atrFloorLongArg, atrFloorShortArg, slFloorPctArg float64) *Engine {
	// 【P2 参数一致性】config为唯一权威源：用传入值覆盖包级var（env扫描已在函数开头覆盖var，此处config再覆盖var）
	// 优先级：env > config > const默认值
	if slAtrMult > 0 {
		slATRMult = slAtrMult
	}
	if slAtrMultLong > 0 {
		slATRMultLong = slAtrMultLong
	}
	if tpAtrMult > 0 {
		tpATRMult = tpAtrMult
	}
	if devAtrMult > 0 {
		devATRMult = devAtrMult
		DevATRMultLong = devAtrMult
	}
	if devAtrMultShort > 0 {
		devATRMultShort = devAtrMultShort
		DevATRMultShort = devAtrMultShort
	}
	if atrFloorLongArg > 0 {
		atrFloorLong = atrFloorLongArg
	}
	if atrFloorShortArg > 0 {
		atrFloorShort = atrFloorShortArg
	}
	if slFloorPctArg > 0 {
		slFloorPct = slFloorPctArg
	}
	// 回测扫描：env 覆盖可扫描参数（默认值=实盘值，不传env则行为不变）
	if v := os.Getenv("DEV_FLOOR_SHORT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			DevFloorPctShort = f
		}
	}
	if v := os.Getenv("ADX_MIN"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			AdxMin = f
		}
	}
	if v := os.Getenv("LONG_RSI_BEAR"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			LongRsiBear = f
		}
	}
	if v := os.Getenv("DEV_ATR_MULT_SHORT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			DevATRMultShort = f
		}
	}
	if v := os.Getenv("DEV_ATR_MULT_LONG"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			DevATRMultLong = f
		}
	}
	if v := os.Getenv("RSI_SHORT_FLOOR"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			RsiShortFloor = f
		}
	}
	if v := os.Getenv("SHORT_TREND_BAN"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			ShortTrendBan = f
		}
	}
	if v := os.Getenv("LONG_TREND_BAN"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			LongTrendBan = f
		}
	}
	if v := os.Getenv("TREND_BAN_LOOKBACK"); v != "" {
		if i, err := strconv.Atoi(v); err == nil && i >= 1 && i <= 200 {
			TrendBanLookback = i
		}
	}
	if v := os.Getenv("DROPGUARD"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			DropGuard = f
		}
	}
	if v := os.Getenv("LONG_RSI_MAX"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			RsiLongBase = f
		}
	}
	if v := os.Getenv("SL_ATR_MULT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			SlAtrMult = f
		}
	}
	if v := os.Getenv("TP_ATR_MULT_SHORT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			TpAtrMultShort = f
		}
	}
	if v := os.Getenv("LONG_DEV_MULT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			DevATRMultLong = f
		}
	}
	if v := os.Getenv("SL_FLOOR_PCT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			slFloorPct = f
		}
	}
	// 趋势跟随EMA参数（config.json 默认 EMAFast=6/EMASlow=12，回测器对齐实盘用 6/12）
	emaFast := 6.0
	if v := os.Getenv("EMA_FAST"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			emaFast = f
		}
	}
	emaSlow := 12.0
	if v := os.Getenv("EMA_SLOW"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			emaSlow = f
		}
	}
	dirLookback := 30
	if v := os.Getenv("DIR_LOOKBACK"); v != "" {
		if f, err := strconv.Atoi(v); err == nil {
			dirLookback = f
		}
	}
	return &Engine{
		DevThreshold:     devThreshold,
		DevThresholdLong: 5.0,
		BearDevThreshold: 1.0,
		SLPct:            slPct,
		TPPct:            tpPct,
		Fee:              fee,
		DropTh:           3.0,
		RiseTh:           2.0,
		RSIPeriod:        14,
		RSIOverSold:      25,
		RSIOverBought:    70,
		BBPeriod:         20,
		BBStdMult:        2.0,
		peakDev5mLow:     make(map[string]float64),
		// [2026-08-18] 趋势跟随EMA参数
		emaFastInt:       int(emaFast),
		emaSlowInt:       int(emaSlow),
		dirLookback:      dirLookback,
		// [2026-08-18 Fix] 复制包级 var 到 Engine 字段，消除 data race
		rsiLongBase:      RsiLongBase,
		slAtrMult:        SlAtrMult,
		tpAtrMultShort:   TpAtrMultShort,
		slAtrMultLong:    slATRMultLong,
		tpAtrMult:        tpATRMult,
		devAtrMultLong:   DevATRMultLong,
		devAtrMultShort:  DevATRMultShort,
		slFloorPct:       slFloorPct,
	}
}

// calcRSI 计算RSI指标
func calcRSI(closes []float64, period int) float64 {
	if len(closes) < period+1 {
		return 50
	}
	gains := make([]float64, 0, len(closes)-1)
	losses := make([]float64, 0, len(closes)-1)
	for i := 1; i < len(closes); i++ {
		diff := closes[i] - closes[i-1]
		if diff > 0 {
			gains = append(gains, diff)
			losses = append(losses, 0)
		} else {
			gains = append(gains, 0)
			losses = append(losses, -diff)
		}
	}
	avgGain := 0.0
	avgLoss := 0.0
	for i := 0; i < period; i++ {
		avgGain += gains[i]
		avgLoss += losses[i]
	}
	avgGain /= float64(period)
	avgLoss /= float64(period)
	for i := period; i < len(gains); i++ {
		avgGain = (avgGain*float64(period-1) + gains[i]) / float64(period)
		avgLoss = (avgLoss*float64(period-1) + losses[i]) / float64(period)
	}
	if avgLoss < 1e-10 {
		if avgGain < 1e-10 {
			return 50 // 价格不动,RSI=50
		}
		return 100
	}
	return 100 - 100/(1+avgGain/avgLoss)
}

// calcBB 计算布林带（保留兼容）
func calcBB(closes []float64, period int, stdMult float64) (float64, float64, float64) {
	if len(closes) < period {
		return 0, 0, 0
	}
	sum := 0.0
	for i := len(closes) - period; i < len(closes); i++ {
		sum += closes[i]
	}
	mid := sum / float64(period)
	variance := 0.0
	for i := len(closes) - period; i < len(closes); i++ {
		diff := closes[i] - mid
		variance += diff * diff
	}
	std := math.Sqrt(variance / float64(period))
	return mid - std*stdMult, mid, mid + std*stdMult
}

// calcEMA 计算EMA
// emaSeries 返回与 calcEMA 同算法的 EMA 序列（用于趋势斜率判断）
func emaSeries(closes []float64, period int) []float64 {
	n := len(closes)
	out := make([]float64, n)
	if n < period {
		return out
	}
	k := 2.0 / float64(period+1)
	sum := 0.0
	for i := 0; i < period; i++ {
		sum += closes[i]
	}
	ema := sum / float64(period)
	out[period-1] = ema
	for i := period; i < n; i++ {
		ema = closes[i]*k + ema*(1-k)
		out[i] = ema
	}
	return out
}

// 回测参数注入辅助(env 驱动, 不影响线上)
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return def
}
func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}
func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
func candlesHighs(cs []okx.Candle) []float64 {
	out := make([]float64, len(cs))
	for i, c := range cs {
		out[i] = c.High
	}
	return out
}
func candlesLows(cs []okx.Candle) []float64 {
	out := make([]float64, len(cs))
	for i, c := range cs {
		out[i] = c.Low
	}
	return out
}
func closesOf(cs []okx.Candle) []float64 {
	out := make([]float64, len(cs))
	for i, c := range cs {
		out[i] = c.Close
	}
	return out
}

// aggBars 把小周期bar聚合为大周期(signal包内用, 与cmd/backtest.agg同算法)
func aggBars(c []okx.Candle, f int) []okx.Candle {
	n := len(c) / f
	out := make([]okx.Candle, n)
	for k := 0; k < n; k++ {
		s := c[k*f : (k+1)*f]
		bar := okx.Candle{Ts: s[0].Ts, Open: s[0].Open, High: s[0].High, Low: s[0].Low, Close: s[len(s)-1].Close}
		for _, x := range s {
			bar.High = math.Max(bar.High, x.High)
			bar.Low = math.Min(bar.Low, x.Low)
			bar.Volume += x.Volume
		}
		out[k] = bar
	}
	return out
}

// adxSeries 标准 ADX(14), 用于趋势强度过滤
func adxSeries(h, l, c []float64, period int) []float64 {
	n := len(c)
	out := make([]float64, n)
	if n < period*2+2 {
		return out
	}
	tr := make([]float64, n-1)
	pdm := make([]float64, n-1)
	mdm := make([]float64, n-1)
	for i := 1; i < n; i++ {
		up := h[i] - h[i-1] // +DM = 当前高 - 前高
		dn := l[i-1] - l[i] // -DM = 前低 - 当前低 [修复2026-11-11: 原 h[i-1]-l[i](前高-当前低)是错的, 标准ADX下移运动=前低-当前低]
		if up > dn && up > 0 {
			pdm[i-1] = up
		}
		if dn > up && dn > 0 {
			mdm[i-1] = dn
		}
		tr[i-1] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
	}
	atr, apd, amd := 0.0, 0.0, 0.0
	for i := 0; i < period; i++ {
		atr += tr[i]
		apd += pdm[i]
		amd += mdm[i]
	}
	atr, apd, amd = atr/float64(period), apd/float64(period), amd/float64(period)
	var dxSeed []float64
	adx := 0.0
	for i := period; i < len(tr); i++ {
		atr = (atr*float64(period-1) + tr[i]) / float64(period)
		apd = (apd*float64(period-1) + pdm[i]) / float64(period)
		amd = (amd*float64(period-1) + mdm[i]) / float64(period)
		if atr > 0 {
			pdi := 100 * apd / atr
			mdi := 100 * amd / atr
			if pdi+mdi > 0 {
				dx := 100 * math.Abs(pdi-mdi) / (pdi + mdi)
				if len(dxSeed) < period {
					dxSeed = append(dxSeed, dx)
					if len(dxSeed) == period {
						for _, d := range dxSeed {
							adx += d
						}
						adx /= float64(period)
					}
				} else {
					adx = (adx*float64(period-1) + dx) / float64(period)
				}
			}
		}
		out[i+1] = adx
	}
	return out
}

// ---- [2026-08-13 开仓时机重做] 候选过滤器 helper ----
// 全部只读 candles，不依赖实时盘口，回测(cmd/backtest)与实盘共用。

// volRatioNow 近 N 根 5m 的成交量均值比：当前根量 / 前 N 根均值。
// >1 表示放量，<1 表示缩量。用于量价背离过滤。
func volRatioNow(c []okx.Candle, n int) float64 {
	if len(c) < n+1 {
		return 1.0
	}
	cur := c[len(c)-1].Volume
	var sum float64
	for k := len(c) - n; k < len(c)-1; k++ {
		sum += c[k].Volume
	}
	ma := sum / float64(n-1)
	if ma <= 0 {
		return 1.0
	}
	return cur / ma
}

// wickRatio 上影线比例：(High-Close)/(High-Low)。做空用：>阈值表示冲高回落（上影长）。
func upperWickRatio(c okx.Candle) float64 {
	rng := c.High - c.Low
	if rng <= 0 {
		return 0
	}
	return (c.High - c.Close) / rng
}

// lowerWickRatio 下影线比例：(Close-Low)/(High-Low)。做多用：>阈值表示探底回升（下影长）。
func lowerWickRatio(c okx.Candle) float64 {
	rng := c.High - c.Low
	if rng <= 0 {
		return 0
	}
	return (c.Close - c.Low) / rng
}

// nearHighRatio 当前价接近前 N 根最高价的程度：1 - (最高-当前)/(最高-最低)。
// 接近 1 = 在阻力位附近（做空甜点）；接近 0 = 远离前高。
func nearHighRatio(c []okx.Candle, n int) float64 {
	if len(c) < n+1 {
		return 0
	}
	win := c[len(c)-n:]
	hi, lo := win[0].High, win[0].Low
	for _, x := range win {
		if x.High > hi {
			hi = x.High
		}
		if x.Low < lo {
			lo = x.Low
		}
	}
	rng := hi - lo
	if rng <= 0 {
		return 0
	}
	px := c[len(c)-1].Close
	return 1 - (hi-px)/rng
}

// nearLowRatio 当前价接近前 N 根最低价的程度：1 - (当前-最低)/(最高-最低)。
func nearLowRatio(c []okx.Candle, n int) float64 {
	if len(c) < n+1 {
		return 0
	}
	win := c[len(c)-n:]
	hi, lo := win[0].High, win[0].Low
	for _, x := range win {
		if x.High > hi {
			hi = x.High
		}
		if x.Low < lo {
			lo = x.Low
		}
	}
	rng := hi - lo
	if rng <= 0 {
		return 0
	}
	px := c[len(c)-1].Close
	return 1 - (px-lo)/rng
}

func calcEMA(closes []float64, period int) float64 {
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

// getCloses 从K线切片提取收盘价序列
func getCloses(c []okx.Candle) []float64 {
	out := make([]float64, len(c))
	for i, x := range c {
		out[i] = x.Close
	}
	return out
}

// calcAccel 计算序列的加速度(趋势动力变化率)
// 加速度 = 近win根线性回归斜率 - 前win根斜率(均归一化到%)
func calcAccel(closes []float64, win int) float64 {
	n := len(closes)
	if n < 2*win || win < 2 {
		return 0
	}
	slope := func(a, b int) float64 {
		if b <= a {
			return 0
		}
		xs := closes[a:b]
		nn := len(xs)
		var sx, sy, sxx, sxy float64
		for i := 0; i < nn; i++ {
			sx += float64(i)
			sy += xs[i]
			sxx += float64(i) * float64(i)
			sxy += float64(i) * xs[i]
		}
		denom := sxx - sx*sx/float64(nn)
		if denom == 0 {
			return 0
		}
		return (sxy - sx*sy/float64(nn)) / denom / xs[0] * 100
	}
	s1 := slope(n-2*win, n-win)
	s2 := slope(n-win, n)
	return s2 - s1
}

// Evaluate MR均值回归策略
// 用前一根K线收盘价算偏离度(避免信号闪烁)
// 做空: 价格偏离EMA20上方超过阈值%
// 做多: 价格偏离EMA20下方超过阈值% 且 RSI<25
// 回测最优: SL10%/TP10%/24H t=7.32 WR58.9%
func (e *Engine) Evaluate(symbol string, candles []okx.Candle, currentPrice float64, dropLast bool, fundingRate ...float64) *Signal {
	// 【P2修复】dropLast=true 时丢弃最后一条未收盘 bar（OKX /candles 返回的 confirm=0 那根）。
	// 实盘传 true，回测/测试传 false（回测数据全是已收盘的）。
	// 门槛要求剔除后至少 30 根：dropLast=true 时输入需 >=31 根，false 时需 >=30 根。
	need := 30
	if dropLast {
		need = 31
	}
	if len(candles) < need {
		return nil
	}
	candlesClosed := candles
	if dropLast && len(candlesClosed) > 1 {
		candlesClosed = candlesClosed[:len(candlesClosed)-1]
	}

	// 提取收盘价
	closes := make([]float64, len(candlesClosed))
	for i, c := range candlesClosed {
		closes[i] = c.Close
	}

	// refPrice 用最后一根已收盘 bar 的收盘价
	refPrice := closes[len(closes)-1]

	var direction string
	var reason string
	strength := 1.0
	var deviation float64
	var slPct, tpPct float64

	// MR均值回归(由StrategyRouter根据市场状态决定是否调用)
	ema20 := calcEMA(closes, 20)
	if ema20 <= 0 {
		return nil
	}
	deviation = (refPrice - ema20) / ema20 * 100

	if deviation < -e.DevThresholdLong {
		// 做多: 偏离EMA下方 + RSI<25确认超卖
		rsi := calcRSI(closes, e.RSIPeriod)
		if rsi >= e.RSIOverSold {
			return nil
		}
		if len(closes) >= 6 {
			mom24h := (refPrice/closes[len(closes)-6] - 1) * 100
			if mom24h < -7.0 {
				return nil
			}
		}
		direction = "buy"
		reason = fmt.Sprintf("MR做多(偏离%.2f%%<-%.1f%% RSI=%.1f<%.0f EMA=%.4f)",
			deviation, e.DevThresholdLong, rsi, e.RSIOverSold, ema20)
		strength = 1.0 + (30.0-rsi)/30.0
		if strength > 1.5 {
			strength = 1.5
		}
		if strength < 0.5 {
			strength = 0.5
		}
		slPct = e.SLPct
		tpPct = e.TPPct
	} else if deviation > e.DevThreshold {
		// 做空: 偏离EMA上方
		direction = "sell"
		reason = fmt.Sprintf("MR做空(偏离%.2f%%>%.1f%% EMA=%.4f)", deviation, e.DevThreshold, ema20)
		strength = 1.0
		// ATR取不到时的固定兜底(主路径EvaluateMTF用ATR自适应, 此旧分支仅兜底)
		slPct = 6.0
		tpPct = 8.0
	}

	if direction == "" {
		return nil
	}

	// 信号评分: 固定0.8(RSI/ADX/成交量相关性<0.15无预测力)
	score := 0.8

	// 资金费率过滤
	if len(fundingRate) > 0 {
		fr := fundingRate[0]
		if direction == "buy" && fr > 0.0003 {
			return nil
		}
		if direction == "sell" && fr < -0.0003 {
			return nil
		}
	}

	return &Signal{
		Direction: direction,
		Score:     score,
		Reason:    reason,
		Price:     currentPrice, // 入场价用实时价(执行用)
		Symbol:    symbol,
		Deviation: deviation,
		Strength:  strength,
		SLPct:     slPct,
		TPPct:     tpPct,
	}
}

// ATR 自适应门槛与出场（v1.30.0）
//
// 起因：4H 时代「一分钟就满仓」，切到 5m 后「一小时开不出一仓」，而门槛数字
// (3%/4%) 一个字没改。根源是被比较的对象换了尺度：
//
//	4H 时代  实时价 vs 4H的EMA20(跨80小时)  → 3% ≈ 1.1 倍ATR，常态
//	5m 现在  5m收盘 vs 5m的EMA20(跨100分钟) → 3% ≈ 10.5 倍ATR，极端事件
//
// 实测 5m 一根 ATR 中位 0.285%、4H 是 2.801%，差 9.8 倍。当前截面 410 币里
// |偏离|>3% 的：0 个（99% 分位只有 1.407%）。
//
// 修法：门槛与 SL/TP 都按当时 ATR 缩放，同一份代码在任何周期都是同等难度。
//
// 档位选择（410币×60天，上升沿计数 = 引擎真能动手的次数，
// 不是按 bar 计数 —— 一个币连续几十根都满足只算一次机会）：
//
//	固定3%/4%(旧)  做空108.6 + 做多43.2 = 日均151.8
//	6×ATR         做空 72.0 + 做多49.5 = 日均121.5  ← 比旧的还少，否决
//	4×ATR         做空386.6 + 做多266.3 = 日均653.0 ← 本次
//	3×ATR         日均1443.7                        ← 门槛形同虚设
//
// 盈亏比（3段WF、maker往返0.08%、出场 SL14×/TP10×ATR）：
//
//	固定dev4% PF 1.31 / 4×ATR PF 1.13 / 6×ATR PF 1.11 / 8×ATR PF 0.76
//
// 取 4×ATR：4 仓 × 30 分钟 = 每天最多 192 笔，653 个机会经槽位竞争与冷却
// 过滤后刚好能持续满仓；PF 1.13 也高于 6×ATR。
//
// 保留意见：所有档位第 3 段 PF 都 < 1（0.67~0.81），42 个组合三段全 >1 的是 0 个。
// 本次只解决信号量与尺度错配，不解决近期退化。
var (
	atrPeriod       = 14
	devATRMult      = 2.5  // 做多入场门槛 = devATRMult × ATR%（默认值；NewEngine可用config覆盖）
	devATRMultShort = 2.5  // 做空偏离门槛；默认值，可由config覆盖
	slATRMult       = 8.0  // 做空止损 = slATRMult × ATR%（v1.34.92: 6→8, PF 1.37→1.42）
	slATRMultLong   = 12.0 // 做多止损 = slATRMultLong × ATR%（保持不变, 降杠杆已扩缓冲）
	tpATRMult       = 7.0  // 止盈 = tpATRMult × ATR%（v1.34.92: 8→7, 更快落袋）
	devFloorPct     = 0.3  // 做多门槛下限
	devCapPct       = 8.0  // 门槛上限
	slFloorPct      = 3.0  // 止损夹取下限(config可覆盖; 防低波动币SL过窄被秒止损; PIEVERSE式1分钟止损根治: 0.30%ATR币SL从1.8%托底到3.0%)
	slCapPct        = 12.0
	tpFloorPct      = 1.5 // 止盈夹取下限
	tpCapPct        = 8.0 // [2026-08-23] 12→8: MR参数寻优, cap8优于cap12 (60天129币PF1.478)
	atrFloorLong    = 0.35 // 2026-08-12 v1.34.40: 0.20→0.35 做多瘦身(过滤低波动垃圾信号), 回测日均108→64 PF1.23→1.24
	atrFloorShort   = 0.25 // 做空ATR准入下限(2026-08-06从0.15→0.25:回测120币30天,信号-42%但单笔收益翻倍0.33%→0.62%,过滤WCT类低波动垃圾信号)
)

// 回测扫描可覆盖参数（env）。默认值=当前线上实盘值。
var (
	DevFloorPctShort = 2.0             // 做空dev门槛下限%(A方案落地: 0.3→2.0; 回测证做空PF→1.245双达标, 砍76%做空信号)
	AdxMin           = 25.0            // regime趋势门槛: ADX>AdxMin判趋势(bull/bear), 否则range
	LongRsiBear      = 20.0            // bear市做多RSI上限(默认20=不限)
	DevATRMultShort  = devATRMultShort // 做空入场dev倍数
	DevATRMultLong   = devATRMult      // 做多入场dev倍数
	RsiShortFloor    = envFloat("MR_SHORT_RSI_FLOOR", 60.0) // 做空RSI下限(严格版) [2026-08-23] 55→60: 收紧做空抗过拟合, OOS净PF 1.283→1.370
	RsiLongBase      = envFloat("LONG_RSI_MAX", 25.0) // 做多RSI上限(严格版) [2026-08-23] 20→25: 略放松做多增信号
	SlAtrMult        = slATRMult       // 做空止损=SlAtrMult×ATR%
	TpAtrMultShort   = tpATRMult       // 做空止盈=TpAtrMultShort×ATR%
	ShortTrendBan    = 4.0             // 做空趋势禁令; 回退C方案(2026-08-14): 0→4.0, Go原生证做空PF 1.10→1.24
	LongTrendBan     = 6.0             // 做多趋势禁令; 回退C方案(2026-08-14): 0→6.0, Go原生证做多PF 1.11→1.75
	TrendBanLookback = 5               // band窗口(1H K线根数): 默认5=5小时跨度; 改1=只看最近1小时暴涨/暴跌; env TREND_BAN_LOOKBACK可调(1..200)
	DropGuard        = 0.0             // 做空急跌护栏: 近1h曾急跌(最低价→现价反弹>D%)的币禁空其反弹; 0=关闭; 回测扫描3/5/8
	// [2026-09-04] 4H动量 veto(逆势开仓硬过滤): 入场时4H动量% > 此值禁空, < -此值禁多. 0=关闭.
	// 依据: OOS(08-18~08-28, 628580笔) 双向veto PF 6.913→7.901(+14.3%) WR 82.0→83.7;
	// 同日实盘 v1.58.0 12笔中3笔大亏(DASH/GME/S)入场时4H动量 +5.17%/+2.53%/+1.14%,
	// veto 可避免 -1.4194(当日由 -1.28 转为 ≈+0.14), 且3笔盈利单(4H动量均<=+0.36%)全部放行.
	// 口径对齐回测 backtest_oos 的 h4mom / 特征 f44: mom=(c4[j]/c4[j-2]-1)*100, j=最后一根ts<=now的4H.
	// [2026-09-04 改默认开启] 三重验证后默认启用, 不再依赖手动设env(当日env漏设导致静默失效).
	// 显式关闭: 设 VETO_H4_MOM_PCT=0.
	VetoH4MomPct = envFloat("VETO_H4_MOM_PCT", 1.0)

	// [2026-09-06] 做空总开关 + 市场门控 (决策层规则, 不改ML模型).
	// 依据: 诚实重放三窗 OOS(z1a/z1b/z1c, 591笔, fee=0.02%) 元数据切片——
	//   只多  n=341 PF=1.43 EV=+0.183% WR=67.7% (三窗 PF 2.81/1.09/1.87 全>1, 盈利日 69%)
	//   只空  n=250 PF=0.88 EV=-0.102% WR=50.0% (三窗 PF 1.33/0.92/0.73, 后两窗为负)
	//   全部  n=591 PF=1.10 EV=+0.062%
	// 空头亏损集中在震荡日(等权指数震荡日空单 PF 0.77/被挡空单 PF 0.66), 跌市空单 PF 2.15.
	// 门控: 前2日(UTC+8) 410币等权累计跌超 ShortRegimePct 才放行空单 (见 market_index.go).
	// 组合回测(多全开+门控空): n=391 PF=1.55 EV=+0.247% > 纯只多 PF=1.43.
	// 已知风险: 门控空头利润高度集中于单次崩盘(+34中+25.6来自一日, n=50, 过拟合嫌疑).
	// 配置:
	//   ALLOW_SHORT=false            彻底禁空(纯只多)
	//   ALLOW_SHORT=true(默认) + SHORT_REGIME_PCT=-1.5(默认)  门控做空
	//   SHORT_REGIME_PCT=0           不门控(恢复v1.60双向全开)
	// [2026-09-12 01:45 开回] 六窗: 空单1112笔 EV+0.198%/笔(多单80%), 贡献总收益32% -> 非拖累
	//   9/11实盘空单PF0.344的71%来自单日两起事件脉冲, 已由 VOL_GATE_K=2.5 覆盖
	ShortEnabled = envBool("ALLOW_SHORT", true)
	ShortRegimePct = envFloat("SHORT_REGIME_PCT", -1.5)
	// [2026-09-09] 个股暴跌绕过大盘gate: 个股8h动量(4h bar口径)<=此值时, 无视等权指数放行空单
	// 双窗回测(现役zbt60, scan_short_gate.py): 空头138->511笔, 空头总收益+66.3->+121.3,
	// 多头仅-3.9%, 合计+245.3->+293.3; -1.5版本过松(D50 EV转负+多头被挤32%)故取-3.0
	// [2026-09-11 重新开启, 档位改 -6.0] 原"bypass冗余"结论是基于 -3.0 这个过松档位
	//   -3.0: 空头PF 1.26/0.94/1.21(窗2亏) -> 确实无效
	//   -5~-6: 空头PF 1.61/1.08/1.18 与 1.48/1.17/1.22 三窗全>1, 空头数增2-3倍
	//   三窗总收益 175.3 -> 247.3(+41%); 最差窗口空头PF 1.17(优于-5.0的1.08)
	// 机制: 只空"自己确实在暴跌"的币(顺个股4h跌势), 而非"大盘跌就什么都空"(追跌)
	// 注意: 直接全开大盘闸(SHORT_REGIME_PCT=0)是灾难——空头PF掉到0.98, 窗2转亏
	ShortCoinMom = envFloat("SHORT_COIN_MOM", -6.0)
	// [2026-09-10] BTC_BEAR暂停多: 大盘bear regime(4H ema20<ema50)暂停开新多单
	// TOPN=3回测微正无负; 起因9/10 BTC-2.12%阴跌日多头全灭(实盘系统纯亏日)
	BtcBearPause = envBool("BTC_BEAR_PAUSE", true)
	// [2026-09-10] 异常度门槛: 多头|dev|/ATR%低于此值不开仓(贴均线无保护垫信号)
	// TOPN=3口径双窗: 最新窗+13.4/08-19窗+4.8, 砍SAHARA(0.31)/STX(0.71)/H(0.52)类
	// [2026-09-11] 默认 0.5 -> 1.0: 六窗复测 合计+8.7%(641.4->696.9), PF 5/6窗改善, 笔数仅-4.1%
	//   0.8/1.0/1.2 形成高原(684/697/674), 1.0 为峰; 最弱窗③ PF 1.12->1.24
	MinDevAtr = envFloat("MIN_DEV_ATR", 1.0)

	// [2026-09-08] 多头gate: "暴涨后的回撤中不做多"(形式化用户直觉; ZEC/ACU/UP实盘教训)
	// 条件(AND): 近LONG_GATE_BARS根4H累计涨幅 > LONG_GATE_R24%
	//         且 收盘价距近30根(5日)最高点回撤 > LONG_GATE_DD%
	// 双窗回测(D50/D40, zbt60): PF 1.45→1.48 / 1.62→1.95, 合计总收益 +248→+251
	// 24h窗口(6根)合计更高(+257)但拦不住ZEC(涨幅在24h前); 默认取18根(72h)覆盖更全
	// 默认999=关闭(不启用), 需显式设 LONG_GATE_R24=5 LONG_GATE_DD=3 才生效
	// [2026-09-09 反转] 回测复现推翻9-8结论: 现役zbt60双窗(scan_gate_hour.py)显示gate净亏损
	//   有gate: D50 458笔PF1.43 +108.1 / D40 319笔PF1.83 +112.0 -> 合计+220.1
	//   无gate: D50 498笔PF1.36 +104.0 / D40 371笔PF1.92 +141.2 -> 合计+245.2
	//   gate在D50微正(+4.1)但D40大负(-29.2), 窗口依赖严重 -> 默认关闭
	// (时段6-23同期验证为明确正贡献: 去掉后合计+171.6 vs +220.1, 保留)
	// [2026-09-10 二次翻案·最终开启] TOPN=3修正口径复测推翻9-9的关闭决定:
	//   最新10天窗: gate关 391笔PF1.45/+81.3 vs gate开 355笔PF1.78/+108.6 (拦掉36笔净亏-27.3, 平均-0.76%/笔)
	//   08-19窗: PF持平1.22(仅少赚-5.7, 无亏损风险) => 两窗合计+21.6净正, PF不对称偏安全
	//   起因: SAHARA实盘单(72h+9.4%暴涨后62%位置追多, 完全命中gate条件, 用户直觉两次验证)
	// 旧口径(无TOPN)下测出"净亏-25.1"是标尺误差, 已作废
	// [2026-09-11 六窗复测钉死] 默认 5 -> 999(关闭)
	//   六窗(08-31/08-27/08-21/08-17/08-12/08-07) gate开 vs 关, 用新生产配置(HOLD_SCALE=0.75 + bypass-6.0):
	//     总收益 92.7/63.0/19.8/97.3/89.9/57.4 -> 94.3/79.7/40.8/106.7/111.9/81.8 (合计 420.1 -> 515.2, +22.6%)
	//     PF 均值 1.252 -> 1.287 (6窗中5窗改善, 唯一例外08-31仅-0.02)
	//   结论史: 09-08 双窗说"开更好" -> 09-09 双窗反转说"净亏" -> 09-11 六窗确认"关更好"
	//   前两次都是2窗, 窗口依赖严重; 六窗 6/6 一致, 采纳"关闭"
	LongGateR24 = envFloat("LONG_GATE_R24", 999)
	LongGateDD   = envFloat("LONG_GATE_DD", 3)
	LongGateBars = envFloat("LONG_GATE_BARS", 18)

	// [2026-09-08] 拦截日志开关: 默认静默(高频拦截会刷屏), 诊断时设 GATE_LOG=1
	GateLogVerbose = envBool("GATE_LOG", false)

	// [2026-09-14] 门控审计日志(独立于 GATE_LOG): 只记录"确实砍掉了候选方向"的门,
	//   默认开启。起因: 09-14 06:08 事故复盘时发现所有门的日志都被 GATE_LOG=false 静默,
	//   无法回答"当时是不是被某道门拦过" -> 只能靠外部拉 OKX 数据反推, 代价极大。
	//   本开关输出的量很小(只在该门真正拦截时打一条), 不会刷屏; 设 GATE_AUDIT=0 可关闭。
	GateLogAudit = envBool("GATE_AUDIT", true)

	// [2026-09-06] SL 绝对上限 (v1.63): 12→6.
	// 依据: 严格对齐线上出场链重放(aligned_rigid, 三窗30天, fee0.02%, 门控开)——
	//   90min持仓内 TP(=SL*1.5) 几乎触不到(TP出场0-3笔), 亏损尾部由宽SL决定;
	//   z1b 弱窗亏损75%来自高ATR币DOS(单笔SL吃满-12%);
	//   SLcap 12→6: 三窗总 +100.1→+107.7, z1b -10.3→-2.7, z1a 仅 -37.5→-34.5.
	// 回测脚本 SL_ABS_CAP=12 可还原旧行为.
	SLAbsCap = envFloat("SL_ABS_CAP", 6.0)
)

// ReloadRiskParams 重新读取上面 var 块里由 env 驱动的风险参数。
//
// [2026-09-14 修复] 必须在 main 调用 config.applyRiskConfig() **之后**调用。
//
// 问题: 上面的 var 块(856-957)里的 envFloat/envBool 在**包初始化阶段**执行,
// 而 main.go:96 的 applyRiskConfig() 才把 config.json 的 risk 段注入 os.Environ。
// 包初始化早于 main, 所以那 14 个参数**永远拿到默认值** ——
// config.json 的 risk 段对它们完全无效(只有 .bat 里真正的 env 能生效)。
//
// 为什么一直没被发现: 绝大多数参数的"默认值"恰好等于 config.json 里的值
//   (VETO_H4_MOM_PCT 1.0 / SHORT_REGIME_PCT -1.5 / MIN_DEV_ATR 1.0 /
//    LONG_GATE_R24 999 / LONG_GATE_DD 3 / LONG_GATE_BARS 18 / SL_ABS_CAP 6.0 /
//    ALLOW_SHORT true), 所以两边一致、看不出差异。
// 直到 2026-09-14 把 SHORT_COIN_MOM 从 -6 改成 -8 才暴露:
//   启动日志 "[启动] 生效参数: ... SHORT_COIN_MOM=-6.0" 而 risk 段生效行写着 =-8,
//   四个回测窗口支持的 -8 实际上没有上线。
//
// 注意 main.go:86 那行 dump 是在 applyRiskConfig 之前打印的, 且混用
// os.Getenv(env 类) 与 signal.X(包级 var 类) 两种取值方式, 不能用来判断配置是否生效。
func ReloadRiskParams() {
	RsiShortFloor = envFloat("MR_SHORT_RSI_FLOOR", 60.0)
	RsiLongBase = envFloat("LONG_RSI_MAX", 25.0)
	VetoH4MomPct = envFloat("VETO_H4_MOM_PCT", 1.0)
	ShortEnabled = envBool("ALLOW_SHORT", true)
	ShortRegimePct = envFloat("SHORT_REGIME_PCT", -1.5)
	ShortCoinMom = envFloat("SHORT_COIN_MOM", -6.0)
	BtcBearPause = envBool("BTC_BEAR_PAUSE", true)
	MinDevAtr = envFloat("MIN_DEV_ATR", 1.0)
	LongGateR24 = envFloat("LONG_GATE_R24", 999)
	LongGateDD = envFloat("LONG_GATE_DD", 3)
	LongGateBars = envFloat("LONG_GATE_BARS", 18)
	GateLogVerbose = envBool("GATE_LOG", false)
	GateLogAudit = envBool("GATE_AUDIT", true)
	SLAbsCap = envFloat("SL_ABS_CAP", 6.0)
}
// 覆盖度自查（2026-09-14 全仓扫描确认）: 包级 var 块内的 env 读取恰好这 14 个, 无遗漏。
//   判据: grep -nE '^\s*[A-Z][A-Za-z0-9_]*\s*=\s*(env(Float|Bool|Int)|os\.Getenv)\(' */*.go
//   并确认该行落在 `var (` ... `)` 块内。engine/trade/config/main 包内均无。

// 起因：slATRMult×ATR 会被 clampPct 抬到 slFloorPct(1.0%)，ATR<1.0/8=0.125%
// 时「自适应」实际失效 —— 有效止损倍数变成 1.0/ATR，ATR=0.03% 的股票类合约
// (KLAC/SOFTBANK/MSFT 这类) 上是 33×ATR，跟设计的 8× 差 4 倍多。
//
// 410币×48天，出场固定线上值(SL8×/TP10×ATR, 持仓300分)，往返成本按 OKX 账单
// 实测 taker 0.0909%，三段 Walk-Forward 判据「三段盈亏比全>1」：
//
//   做多  不过滤 PF 1.43 (1.76/1.87/1.05)  22459笔
//         ≥0.15% PF 1.50 (1.86/1.98/1.07)  保留71%
//         ≥0.20% PF 1.57 (1.93/2.07/1.12)  保留61%  t=18.06 ← 取此档
//         ≥0.25% PF 1.62 (2.01/2.14/1.14)  保留51%（PF 更高但信号砍掉一半）
//   做空  不过滤 PF 1.05 (1.00/1.13/1.01)  28474笔
//         ≥0.15% PF 1.07 (1.01/1.15/1.05)  保留68%  t=3.06 ← 取此档
//         ≥0.25% PF 1.08 但第1段 0.98 破 1，不取
//
// 做空门槛比做多松：做空本身边际薄(PF 1.05)，再砍信号量收益覆盖不了。
// 撞下限那批在做空里是纯亏损源（3579笔 PF 0.91，三段 0.89/0.88/0.94 全<1）。

const (
	// atrMinShortPct 做空的第二道 ATR 硬下限（在 atrFloorShort 之上再加一道）。
	//
	// 2026-08-11 从 0.8 → 0.5：用户要求「牺牲一些PF换信号量」，60天123币严格对齐回测
	// （方向1H / regime4H / 做多dev2.5+RSI20+峰值追踪 / 做空dev4.0+RSI65 / SL多8x空6x /
	//  TP8x / 回撤gate多1.0空2.0 / maker 0.04% / 含SL+TP+盈利回撤+移动止损+超时）：
	//
	//   档位      做空/天   做空PF   合计PF   合计收益   合计3段WF
	//   0.8(旧)    11.0     1.51     1.65    1623.6%   1.70/1.66/1.58 ✅
	//   0.5(新)    30.3     1.37     1.55    1785.8%   1.57/1.48/1.60 ✅  ← 采用
	//   0.25       88.9     1.10     1.30    1552.6%   1.09/1.40/1.48 ✅
	//
	// 选 0.5 的依据：信号×2.8 而**总收益反升10%**（1623→1785），是唯一"多做单还多赚"的档；
	// 空PF 1.37 仍高于 1.2 底线。同样×2.8 信号若走 dev 4.0→3.0 这条路，PF 会崩到 1.16
	// —— 相同信号增量下 ATR 的PF代价只有 dev 的一半，故选 ATR 维度放宽。
	// 再降到 0.25 则 PF 掉到 1.10 悬崖（安全垫几乎交光），不取。
	// 注：RSI 65→60 实测信号量零增长（658→658），dev 门槛已把该区间筛完，不是约束点。
	atrMinShortPct = 0.0 // 2026-08-11 回松: 0.5→0.0 去掉做空第二道ATR硬下限, 恢复下跌市做空对冲(对齐08-09当时版); 回测PF不变(1.34)
)

// atrPctOf 当前 ATR 占价格的百分比。取不到（数据不足/价格异常）返回 0，
// 调用方据此回退到固定阈值，绝不用「合理默认值」蒙。
func atrPctOf(candles []okx.Candle, refPrice float64) float64 {
	if len(candles) < atrPeriod+1 || refPrice <= 0 {
		return 0
	}
	highs := make([]float64, len(candles))
	lows := make([]float64, len(candles))
	closes := make([]float64, len(candles))
	for i, c := range candles {
		highs[i], lows[i], closes[i] = c.High, c.Low, c.Close
	}
	atr := calcATR(highs, lows, closes, atrPeriod)
	if atr <= 0 {
		return 0
	}
	return atr / refPrice * 100
}

// clampPct 把 ATR 倍数算出的阈值夹进 [lo, hi]
func clampPct(v, lo, hi float64) float64 {
	return math.Min(math.Max(v, lo), hi)
}

// calcATR 平均真实波幅。前 period 根取算术均值做种子，其后按 EMA 递推。
// 从 multi_strategy.go 原样搬来（该文件的死代码已删），实现逐字未改。
func calcATR(highs, lows, closes []float64, period int) float64 {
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

// EvaluateMTF 趋势跟随信号（5m EMA crossover + 1H方向过滤）
//
// 入场：5m EMA 金叉做多 / 死叉做空
// 方向过滤：1H 顺向确认（做多看1H趋势向上，做空看1H趋势向下）
// 出场：SL/TP(OCO) + 超时(executor.CheckPositions)。[2026-09-21] 评分器已删。
// 冷却由 engine.go 的 signalCooldown 统一处理。
func (e *Engine) EvaluateMTF(symbol string, candles5m []okx.Candle, candles1H []okx.Candle, candles15m []okx.Candle, currentPrice float64, _ string, dropLast bool, fundingRate ...float64) *Signal {
	// 【P2修复】dropLast=true 时丢弃每个时间框架最后一条未收盘 bar（OKX /candles 返回的
	// confirm=0 那根）。实盘传 true（剔除未收盘 bar，和回测口径对齐）；回测传 false
	//（回测数据全是已收盘的，剔除会白白丢一根有效 bar，凭空多 5 分钟延迟）。
	// 门槛要求剔除后至少 5m>=30/1H>=20 根。
	need5m, need1H := 30, 20
	if dropLast {
		need5m, need1H = 31, 21
	}
	if len(candles5m) < need5m || len(candles1H) < need1H {
		return nil
	}
	candles5mClosed := candles5m
	candles1HClosed := candles1H
	if dropLast {
		candles5mClosed = candles5mClosed[:len(candles5mClosed)-1]
		candles1HClosed = candles1HClosed[:len(candles1HClosed)-1]
	}

	// === 5m EMA 入场判断 ===
	closes5m := make([]float64, len(candles5mClosed))
	for i, c := range candles5mClosed {
		closes5m[i] = c.Close
	}
	ema5mFast := calcEMA(closes5m, e.emaFastInt)  // EMA10
	ema5mSlow := calcEMA(closes5m, e.emaSlowInt)  // EMA20
	if ema5mFast <= 0 || ema5mSlow <= 0 {
		return nil
	}
	n5m := len(closes5m)
	if n5m < e.emaSlowInt+5 {
		return nil // 数据不够
	}

	// 检测5m金叉/死叉（当前根 vs 前一根）
	ema5mFastPrev := calcEMA(closes5m[:n5m-1], e.emaFastInt)
	ema5mSlowPrev := calcEMA(closes5m[:n5m-1], e.emaSlowInt)
	if ema5mFastPrev <= 0 || ema5mSlowPrev <= 0 {
		return nil
	}
	bullCross := ema5mFast > ema5mSlow && ema5mFastPrev <= ema5mSlowPrev  // 金叉做多
	bearCross := ema5mFast < ema5mSlow && ema5mFastPrev >= ema5mSlowPrev  // 死叉做空

	// === 1H 方向过滤 ===
	closes1H := make([]float64, len(candles1HClosed))
	for i, c := range candles1HClosed {
		closes1H[i] = c.Close
	}
	ema1HFast := calcEMA(closes1H, e.emaFastInt)
	ema1HSlow := calcEMA(closes1H, e.emaSlowInt)
	if ema1HFast <= 0 || ema1HSlow <= 0 {
		return nil
	}
	trendUp1H := ema1HFast > ema1HSlow
	trendDown1H := ema1HFast < ema1HSlow

	// === 价格回溯方向过滤（dir_lookback=30min，与持仓时长匹配） ===
	if e.dirLookback > 0 {
		lb := e.dirLookback / 5
		if n5m > lb {
			chg := (closes5m[n5m-1] - closes5m[n5m-1-lb]) / closes5m[n5m-1-lb] * 100
			if bullCross && chg <= 0.5 {
				bullCross = false
			}
			if bearCross && chg >= -0.5 {
				bearCross = false
			}
		}
	}

	// === RSI 过滤：5m RSI，超买不做多，超卖不做空 ===
	rsi5m := calcRSI(closes5m, 14)

	// === 趋势跟随入场：5m crossover + 1H 顺向确认 + RSI 过滤 ===
	// 做多：5m金叉（短期启动）+ 1H涨（大趋势向上）+ RSI<70（未超买）→ 追涨
	// 做空：5m死叉（短期启动）+ 1H跌（大趋势向下）+ RSI>30（未超卖）→ 追空
	buySignal := bullCross && trendUp1H && rsi5m < 70
	sellSignal := bearCross && trendDown1H && rsi5m > 30

	// 无偏离门槛，无RSI过滤（对齐回测器TREND_DEV0）

	// === ATR 波动率过滤（对齐回测器 E6_12_ATR5） ===
	// ATR > 5% 的币通常是暴涨暴跌/插针行情，信号质量差
	atrPct := atrPctOf(candles5m, currentPrice)
	if atrPct > 5.0 {
		return nil
	}

	// SL固定3% + ATR×4 TP clamp[2%,4%] (C方案：ATR自适应止盈，低波动币TP=2%不变，高波动币TP提到4%)
	slLong := 3.0
	slShort := 3.0
	tp := 2.0
	if atrPct > 0 {
		tp = atrPct * 4.0
		if tp < 2.0 {
			tp = 2.0
		}
		if tp > 4.0 {
			tp = 4.0
		}
	}

	// 资金费率软过滤：做空时费率为负（空头付费）不利，降低 Score 而非拒绝
	fundingPenalty := 0.0
	if len(fundingRate) > 0 && fundingRate[0] < -0.0003 {
		fundingPenalty = (-fundingRate[0] - 0.0003) * 2000
		if fundingPenalty > 0.4 {
			fundingPenalty = 0.4
		}
	}

	// === 趋势跟随入场 ===
	if buySignal {
		return &Signal{
			Direction: "buy",
			Score:     0.85,
			Reason:    fmt.Sprintf("趋势跟随做多(5m金叉+1H涨,RSI=%.0f)", rsi5m),
			Price:     currentPrice,
			Symbol:    symbol,
			SLPct:     slLong,
			TPPct:     tp,
			Strategy:  "TREND",
		}
	}
	if sellSignal {
		score := 0.8 - fundingPenalty
		return &Signal{
			Direction: "sell",
			Score:     score,
			Reason:    fmt.Sprintf("趋势跟随做空(5m死叉+1H跌,RSI=%.0f)", rsi5m),
			Price:     currentPrice,
			Symbol:    symbol,
			SLPct:     slShort,
			TPPct:     tp,
			Strategy:  "TREND",
		}
	}

	return nil
}

func formatPct(v float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f%%", v), "0"), ".")
}

// updatePeakDev5mLow 做多峰值追踪: 维护每币dev5m最低值(负数), 随EMA衰减
// 做多时要求从最低点回升才进(不在暴跌末端接刀)
func (e *Engine) updatePeakDev5mLow(symbol string, dev5m float64) {
	e.peakDev5mMu.Lock()
	defer e.peakDev5mMu.Unlock()
	old := e.peakDev5mLow[symbol]
	if old < 0 {
		old *= 0.999 // 每次扫描衰减0.1%(绝对值缩小), 1小时回升6%
	}
	if dev5m < old {
		e.peakDev5mLow[symbol] = dev5m
	} else {
		e.peakDev5mLow[symbol] = old
	}
}

func (e *Engine) getPeakDev5mLow(symbol string) float64 {
	e.peakDev5mMu.RLock()
	defer e.peakDev5mMu.RUnlock()
	return e.peakDev5mLow[symbol]
}

// EvaluateStrategy 统一入口：mode 决定入场触发逻辑，出场(SL/TP/回撤/移动止损)由调用方(main.go runSymbol)统一处理。
// 复用引擎已有指标函数，保证与线上完全对齐。
// mode: "MR"(默认) / "RSI_BB" / "MOM" / "TREND" / "SR"
func (e *Engine) EvaluateStrategy(symbol string, candles []okx.Candle, mode string, regime ...string) *Signal {
	if len(candles) < 30 {
		return nil
	}
	closes := make([]float64, len(candles))
	for i, c := range candles {
		closes[i] = c.Close
	}
	refPrice := closes[len(closes)-1]
	atrPct := atrPctOf(candles, refPrice)
	if atrPct <= 0 {
		return nil
	}
	ema20 := calcEMA(closes, 20)
	if ema20 <= 0 {
		return nil
	}
	rsi := calcRSI(closes, e.RSIPeriod)
	dev := (refPrice - ema20) / ema20 * 100
	slLong := clampPct(e.slAtrMultLong*atrPct, e.slFloorPct, slCapPct)
	tpLong := clampPct(e.tpAtrMult*atrPct, tpFloorPct, tpCapPct)
	slShort := clampPct(e.slAtrMult*atrPct, e.slFloorPct, slCapPct)
	tpShort := clampPct(e.tpAtrMult*atrPct, tpFloorPct, tpCapPct)

	var dir string
	var reason string

	switch mode {
	case "RSI_BB":
		bbPeriod := envInt("BB_PERIOD", 20)
		bbMult := envFloat("BB_MULT", 2.0)
		rsiLong := envFloat("RSI_BB_LONG", 30)
		rsiShort := envFloat("RSI_BB_SHORT", 70)
		_, up, lo := calcBB(closes, bbPeriod, bbMult)
		if refPrice < lo && rsi < rsiLong {
			dir = "buy"
			reason = fmt.Sprintf("RSI_BB做多(RSI=%.1f<%.0f 破下轨)", rsi, rsiLong)
		} else if refPrice > up && rsi > rsiShort {
			dir = "sell"
			reason = fmt.Sprintf("RSI_BB做空(RSI=%.1f>%.0f 破上轨)", rsi, rsiShort)
		}
	case "MOM":
		momThr := envFloat("MOM_THR", 3.0)
		momSma := envInt("MOM_SMA", 50)
		momLook := envInt("MOM_LOOK", 30)
		smaM := calcEMA(closes, momSma)
		mom := (refPrice/closes[len(closes)-momLook] - 1) * 100
		if mom > momThr && refPrice > smaM {
			dir = "buy"
			reason = fmt.Sprintf("MOM做多(mom=%.1f%%>%.1f EMA%d上)", mom, momThr, momSma)
		} else if mom < -momThr && refPrice < smaM {
			dir = "sell"
			reason = fmt.Sprintf("MOM做空(mom=%.1f%%<-%.1f EMA%d下)", mom, momThr, momSma)
		}
	case "TREND":
		trEma := envInt("TR_EMA", 20)
		trRsi := envFloat("TR_RSI", 50)
		emaT := calcEMA(closes, trEma)
		if refPrice > emaT && rsi > trRsi {
			dir = "buy"
			reason = fmt.Sprintf("TREND做多(价>EMA%d RSI=%.1f>%.0f)", trEma, rsi, trRsi)
		} else if refPrice < emaT && rsi < trRsi {
			dir = "sell"
			reason = fmt.Sprintf("TREND做空(价<EMA%d RSI=%.1f<%.0f)", trEma, rsi, trRsi)
		}
	case "SR":
		srWin := envInt("SR_WIN", 50)
		srReb := envFloat("SR_REB", 0.5) / 100.0
		srRsiL := envFloat("SR_RSI_L", 40)
		srRsiS := envFloat("SR_RSI_S", 60)
		if len(closes) >= srWin {
			recentLow := closes[len(closes)-srWin]
			recentHigh := closes[len(closes)-srWin]
			for k := len(closes) - srWin + 1; k < len(closes)-1; k++ {
				if closes[k] < recentLow {
					recentLow = closes[k]
				}
				if closes[k] > recentHigh {
					recentHigh = closes[k]
				}
			}
			if refPrice <= recentLow*(1+srReb) && rsi < srRsiL {
				dir = "buy"
				reason = fmt.Sprintf("SR做多(近%d根低点反弹%.1f%%)", srWin, srReb*100)
			} else if refPrice >= recentHigh*(1-srReb) && rsi > srRsiS {
				dir = "sell"
				reason = fmt.Sprintf("SR做空(近%d根高点回落%.1f%%)", srWin, srReb*100)
			}
		}
	case "OBI":
		// OBI代理: 用bar的(close-open)/(high-low)近似盘口买卖压力
		// 收盘>开盘=买压倒(正), 实体占影线比越高=盘口越一边倒
		obiWin := envInt("OBI_WIN", 20)
		obiBuy := envFloat("OBI_BUY", 0.3)    // 买压阈值(做多触发)
		obiSell := envFloat("OBI_SELL", -0.3) // 卖压阈值(做空触发)
		n := len(closes)
		if n >= obiWin {
			sum := 0.0
			cnt := 0
			for k := n - obiWin; k < n; k++ {
				h := candles[k].High
				l := candles[k].Low
				if h > l {
					sum += (candles[k].Close - candles[k].Open) / (h - l)
					cnt++
				}
			}
			obiAvg := 0.0
			if cnt > 0 {
				obiAvg = sum / float64(cnt)
			}
			if obiAvg > obiBuy {
				dir = "buy"
				reason = fmt.Sprintf("OBI做多(盘口买压代理=%.3f>%.2f)", obiAvg, obiBuy)
			} else if obiAvg < obiSell {
				dir = "sell"
				reason = fmt.Sprintf("OBI做空(盘口卖压代理=%.3f<%.2f)", obiAvg, obiSell)
			}
		}
	default: // MR
		// Regime过滤: bear市跳过做多, bull市跳过做空
		if len(regime) > 0 {
			if regime[0] == "bear" && dev < -e.devAtrMultLong*atrPct && rsi < e.rsiLongBase {
				dir = ""
				reason = ""
			} else if regime[0] == "bull" && dev > e.devAtrMultShort*atrPct && rsi > RsiShortFloor {
				dir = ""
				reason = ""
			} else {
				if dev < -e.devAtrMultLong*atrPct && rsi < e.rsiLongBase {
					dir = "buy"
					reason = fmt.Sprintf("MR做多(dev=%.2f%%<-%.1f RSI=%.1f)", dev, e.devAtrMultLong*atrPct, rsi)
				} else if dev > e.devAtrMultShort*atrPct && rsi > RsiShortFloor {
					dir = "sell"
					reason = fmt.Sprintf("MR做空(dev=%.2f%%>%.1f RSI=%.1f)", dev, e.devAtrMultShort*atrPct, rsi)
				}
			}
		} else {
			if dev < -e.devAtrMultLong*atrPct && rsi < e.rsiLongBase {
				dir = "buy"
				reason = fmt.Sprintf("MR做多(dev=%.2f%%<-%.1f RSI=%.1f)", dev, e.devAtrMultLong*atrPct, rsi)
			} else if dev > e.devAtrMultShort*atrPct && rsi > RsiShortFloor {
				dir = "sell"
				reason = fmt.Sprintf("MR做空(dev=%.2f%%>%.1f RSI=%.1f)", dev, e.devAtrMultShort*atrPct, rsi)
			}
		}
	}

	if dir == "" {
		return nil
	}
	slPct, tpPct := slLong, tpLong
	if dir == "sell" {
		slPct, tpPct = slShort, tpShort
	}
	return &Signal{
		Direction: dir,
		Score:     0.8,
		Reason:    reason,
		Price:     refPrice,
		Symbol:    symbol,
		Deviation: dev,
		Strength:  1.0,
		SLPct:     slPct,
		TPPct:     tpPct,
	}
}
