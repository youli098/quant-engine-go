package signal

import (
	"fmt"
	"sort"

	"quant-engine/okx"
)

// === 探测器架构 Layer3 补充: 均值回归变体(非趋势类) ===
// A=T7反转形态MR / B=T8量能异常MR / C=T9多因子线性评分

// T7 反转形态MR: 超卖(放宽到RSI<30) + 出现看涨反转K线(锤子线/长下影/看涨吞没)
// 与T1(硬卡RSI<15)区别: 用K线形态确认见底, 不靠单一RSI极值 → 覆盖没到15但已见底的币
func (e *Engine) T7ReversalLong(st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	rsiMax := envFloat("T7_RSI", 30)
	wickMin := envFloat("T7_WICK", 0.6) // 下影线比例阈值
	if st.RSI >= rsiMax {
		return nil
	}
	n := len(c5m)
	if n < 3 {
		return nil
	}
	last := c5m[n-1]
	prev := c5m[n-2]
	// 看涨反转形态判定:
	// ① 长下影锤子线: 下影比例>wickMin 且 实体偏小
	// ② 看涨吞没: 当前阳线实体包住前一根阴线实体
	hammer := lowerWickRatio(last) >= wickMin && (last.Close-last.Open) >= 0
	engulf := last.Close > last.Open && prev.Close < prev.Open &&
		last.Close >= prev.Open && last.Open <= prev.Close
	if !hammer && !engulf {
		return nil // 无反转形态确认
	}
	// 偏离辅助(不强制深, 但要有一定超卖位置)
	if st.Dev5m >= -0.5 {
		return nil
	}
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slATRMultLong*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "buy", Score: 0.6, Strategy: "T7",
		Reason: fmt.Sprintf("T7反转形态MR(rsi%.0f %s 下影%.1f%% dev%.1f%%)", st.RSI, map[bool]string{true: "锤子", false: "吞没"}[hammer], lowerWickRatio(last)*100, st.Dev5m),
		Price: currentPrice, Symbol: st.Symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}

// T8Short 量能异常MR做空: 超买(RSI>75) + 成交量突增(买盘高潮见顶) + 价格已在EMA上方
// 与T4(价格偏离做空)互补: T4靠"跌多了反弹", T8Short靠"涨猛了放量见顶"——补最稀缺的short信号
func (e *Engine) T8ShortVolumeClimax(st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	rsiMin := envFloat("T8S_RSI", 75) // 超买下限
	volMult := envFloat("T8S_VOL", 3.0)
	if st.RSI <= rsiMin {
		return nil
	}
	if st.Dev5m < 0 {
		return nil // 价格还在EMA下方(下跌中), 不是买盘高潮见顶
	}
	n := len(c5m)
	if n < 15 {
		return nil
	}
	vr := volRatioNow(c5m, 15)
	if vr < volMult {
		return nil // 量能未异常
	}
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slATRMult*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "sell", Score: 0.58, Strategy: "T8S",
		Reason: fmt.Sprintf("T8Short量能climax做空(rsi%.0f 量比%.1fx dev%.1f%%)", st.RSI, vr, st.Dev5m),
		Price: currentPrice, Symbol: st.Symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}

// === 探测器架构 Layer4: Funding Rate(资金费率)外部因子 ===
// OKX 每8h一条历史费率, 与价格低相关, 是框架外唯一有真历史的情绪维度。
// 回测器启动时注入缓存(scripts/.cache_funding.json), 实盘走 OKX API。
// fundingCache: symbol -> {ts_ms(int64) : rate(float64)}; 查询取"<=查询时刻"最近一条。

var fundingCache map[string]map[int64]float64
var fundingTimes map[string][]int64 // 排序后的 ts 列表, 加速二分

// SetFundingCache 注入 funding rate 历史(回测器调用; 实盘可传 nil 走 API)
func SetFundingCache(c map[string]map[int64]float64) {
	fundingCache = c
	fundingTimes = make(map[string][]int64, len(c))
	for sym, m := range c {
		ts := make([]int64, 0, len(m))
		for k := range m {
			ts = append(ts, k)
		}
		sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
		fundingTimes[sym] = ts
	}
}

// fundingRateAt 取 queryTs(毫秒) 之前最近的一条费率。无数据返回 0(不强制过滤)。
func fundingRateAt(symbol string, queryTs int64) float64 {
	ts, ok := fundingTimes[symbol]
	if !ok || len(ts) == 0 {
		return 0
	}
	// 二分找 <= queryTs 的最后一条
	idx := sort.Search(len(ts), func(i int) bool { return ts[i] > queryTs }) - 1
	if idx < 0 {
		return 0
	}
	return fundingCache[symbol][ts[idx]]
}

// TFlong Funding Rate增强MR做多: 价格超卖偏离 + funding极端负(空头拥挤=局部底)
// 与T1区别: 叠加情绪维度确认, 过滤掉"价格超卖但资金仍在追空(可能继续跌)"的假信号
func (e *Engine) TFlongFunding(symbol string, st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	rsiMax := envFloat("TF_RSI", 20)
	fundMin := envFloat("TF_FUND", -0.0005) // funding <= 此值(极端负)才确认局部底; 0=不卡
	if st.RSI >= rsiMax {
		return nil
	}
	if fundMin != 0 {
		// 用当前5m bar的收盘时间(毫秒)查最近费率
		var qts int64
		if len(c5m) > 0 {
			qts = c5m[len(c5m)-1].Ts
		}
		if fundingRateAt(symbol, qts) > fundMin {
			return nil // 资金费率不够负(空头不拥挤), 不确认底部
		}
	}
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slATRMultLong*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "buy", Score: 0.62, Strategy: "TF",
		Reason: fmt.Sprintf("TF Funding增强做多(rsi%.0f fund%.4f dev%.1f%%)", st.RSI, fundingRateAt(symbol, c5m[len(c5m)-1].Ts), st.Dev5m),
		Price: currentPrice, Symbol: symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}

// TFshort Funding Rate增强MR做空: 价格超买偏离 + funding极端正(多头拥挤=局部顶)
func (e *Engine) TFshortFunding(symbol string, st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	rsiMin := envFloat("TFS_RSI", 65)
	fundMax := envFloat("TFS_FUND", 0.0005) // funding >= 此值(极端正)才确认局部顶; 0=不卡
	if st.RSI <= rsiMin {
		return nil
	}
	if st.Dev5m < 0 {
		return nil // 价格还在EMA下方(下跌中), 不是多头拥挤见顶
	}
	if fundMax != 0 {
		var qts int64
		if len(c5m) > 0 {
			qts = c5m[len(c5m)-1].Ts
		}
		if fundingRateAt(symbol, qts) < fundMax {
			return nil // 资金费率不够正(多头不拥挤), 不确认顶部
		}
	}
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slATRMult*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "sell", Score: 0.62, Strategy: "TFS",
		Reason: fmt.Sprintf("TFS Funding增强做空(rsi%.0f fund%.4f dev%.1f%%)", st.RSI, fundingRateAt(symbol, c5m[len(c5m)-1].Ts), st.Dev5m),
		Price: currentPrice, Symbol: symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}
// 与T1区别: 加"量能异常率"新因子, 量和价背离时开仓, 和纯价格偏离互补
func (e *Engine) T8VolumeSpikeLong(st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	rsiMax := envFloat("T8_RSI", 20)
	volMult := envFloat("T8_VOL", 3.0) // 当前根量/前14根均量倍数(回测验证VOL3.0+RSI20 PF=1.09 三段全过)
	devMax := envFloat("T8_DEVMAX", 0.0) // 价格偏离上限(%, 0=只在EMA下方放量才开, 砍掉顶部买盘高潮假信号)
	dropMin := envFloat("T8_DROP", 0.0) // 近20根最低价→现价的反弹幅度下限(%, 0=不卡; >0=要求近期确实跌过=恐慌末端上下文)
	if st.RSI >= rsiMax {
		return nil
	}
	if st.Dev5m > devMax {
		return nil // 价格已在EMA上方(顶部放量=买盘高潮, 非恐慌末端)
	}
	n := len(c5m)
	if n < 15 {
		return nil
	}
	vr := volRatioNow(c5m, 15)
	if vr < volMult {
		return nil // 量能未异常
	}
	// 恐慌末端上下文: 近20根最低价明显低于现价(曾急跌→放量反弹), 而非高位横盘放量
	if dropMin > 0 {
		lo20 := c5m[n-20].Low
		for k := n - 20; k < n; k++ {
			if c5m[k].Low < lo20 {
				lo20 = c5m[k].Low
			}
		}
		if currentPrice <= lo20*(1+dropMin/100) {
			return nil // 现价离近期最低太近=还没反弹确认, 或仍在下跌途中
		}
	}
	// 量增+超卖+恐慌末端上下文 = 高质量MR做多(量能异常本身是独立确认, 与T1价格偏离互补)
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slATRMultLong*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "buy", Score: 0.58, Strategy: "T8",
		Reason: fmt.Sprintf("T8量能异常MR(rsi%.0f 量比%.1fx dev%.1f%%)", st.RSI, vr, st.Dev5m),
		Price: currentPrice, Symbol: st.Symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}

// T9 多因子线性评分: 特征(RSI低/偏离深/ATR适中/量比高/动量转平)加权求和>gate才开
// 与T1硬AND门槛区别: 连续评分 → 动态, 覆盖"单项不极端但综合偏空"的币
// 权重网格可搜(回测扫最优); 默认权重偏保守
func (e *Engine) T9ScoreLong(st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	// 特征归一化(0~1, 越大越偏多)
	fRSI := clampPct((20.0-st.RSI)/20.0, 0, 1)        // RSI越低分越高
	fDev := clampPct(-st.Dev5m/5.0, 0, 1)             // 偏离下方越深分越高
	fVol := 0.0
	if st.Vol == "high" {
		fVol = 1.0
	} else if st.Vol == "mid" {
		fVol = 0.5
	}
	fMom := 0.0
	if st.Momentum == "decel_down" || st.Momentum == "accel_down" {
		fMom = 0.5 // 下跌动能减弱/加速末端(接近见底)
	}
	// 权重(env驱动, 回测扫)
	wRSI := envFloat("T9_W_RSI", 0.4)
	wDev := envFloat("T9_W_DEV", 0.3)
	wVol := envFloat("T9_W_VOL", 0.15)
	wMom := envFloat("T9_W_MOM", 0.15)
	gate := envFloat("T9_GATE", 0.5)
	score := fRSI*wRSI + fDev*wDev + fVol*wVol + fMom*wMom
	if score < gate {
		return nil
	}
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slATRMultLong*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "buy", Score: score, Strategy: "T9",
		Reason: fmt.Sprintf("T9多因子评分(%.2f≥%.2f rsi%.0f dev%.1f%% vol=%s mom=%s)", score, gate, st.RSI, st.Dev5m, st.Vol, st.Momentum),
		Price: currentPrice, Symbol: st.Symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}
