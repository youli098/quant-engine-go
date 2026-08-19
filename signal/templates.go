package signal

import (
	"fmt"
	"os"

	"quant-engine/okx"
)

// === 探测器架构 Layer3: 策略模板库 ===
// 每个模板 = 独立验证过的"状态→行动"映射, 返回 *Signal 或 nil。
// 所有模板共用 CoinState(由 Layer1 算好), 不重复计算指标。
// Score 字段用于路由层同币同方向去重(取最高分)。

// T2 趋势突破追多: regime=trend_up & 动量加速 & 价格突破近N根新高
// 与之前 TREND 死因(门槛太宽: ADX>25+EMA双斜率同向 = 已知死法)不同,
// T2 用"动量加速度+新高突破"双重确认, 只在加速段追, 不在钝化段接。
func (e *Engine) T2TrendBreakLong(st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	// 可调参数(env 驱动, 回测扫最优)
	adxMin := envFloat("T2_ADX", 25)
	lookback := envInt("T2_LOOK", 20) // 突破窗口(根5m)
	if st.Regime != "trend_up" || st.ADX < adxMin {
		return nil
	}
	if st.Momentum != "accel_up" && !(st.Momentum == "decel_up" && envFloat("T2_ALLOW_DECEL", 0) > 0) {
		return nil
	}
	n := len(c5m)
	if n < lookback+5 {
		return nil
	}
	// 突破近 lookback 根新高(不含最后一根, 避免未来函数)
	hi := c5m[n-lookback-1].High
	for k := n - lookback; k < n-1; k++ {
		if c5m[k].High > hi {
			hi = c5m[k].High
		}
	}
	if currentPrice <= hi {
		return nil // 未突破
	}
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slATRMultLong*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "buy", Score: 0.7, Strategy: "T2",
		Reason:    fmt.Sprintf("T2趋势突破追多(ADX%.1f regime=%s mom=%s 破近%d根高)", st.ADX, st.Regime, st.Momentum, lookback),
		Price: currentPrice, Symbol: st.Symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}

// T3 高波动宽止损抄底多: volatility=high & dev<-X%ATR & RSI<20
// 现有做多MR(atrFloorLong=0.35)在atrOK那道卡掉高波动币(它们ATR大但不一定垃圾)。
// T3 显式要"高波动"状态, 配更宽止损(用更高 slMult), 把被现有漏斗错杀的高波动抄底单拉回来。
func (e *Engine) T3HighVolLong(st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	devMult := envFloat("T3_DEV", 2.5)
	rsiMax := envFloat("T3_RSI", 20)
	slMult := envFloat("T3_SL", 16.0) // 比做多默认12更宽(高波动需更大呼吸空间)
	if st.Vol != "high" {
		return nil
	}
	if st.Dev5m >= -devMult*st.AtrPct {
		return nil // 偏离不够
	}
	if st.RSI >= rsiMax {
		return nil
	}
	// 不做空市接刀(bear市跌趋势逆势抄底最弱环节)
	if st.Regime == "bear" && os.Getenv("T3_ALLOW_BEAR") != "1" {
		return nil
	}
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slMult*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "buy", Score: 0.6, Strategy: "T3",
		Reason: fmt.Sprintf("T3高波动抄底多(vol=%s dev%.1f%% rsi%.0f)", st.Vol, st.Dev5m, st.RSI),
		Price: currentPrice, Symbol: st.Symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}

// T5 趋势末端反转空: regime=trend_up & 动量减速(accel_up转decel_up) & RSI>70
// 强涨末端(加速度衰减)做空, 赌涨势衰竭回落, 而非在加速段接飞刀(现有MR做空死因)。
func (e *Engine) T5TrendEndShort(st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	rsiMin := envFloat("T5_RSI", 70)
	adxMin := envFloat("T5_ADX", 25)
	if st.Regime != "trend_up" || st.ADX < adxMin {
		return nil
	}
	if st.Momentum != "decel_up" {
		return nil // 只在减速末端空, 加速段(decel_down/accel_down)不空
	}
	if st.RSI < rsiMin {
		return nil
	}
	sl := 6.0 // ATR取不到固定兜底
	tp := 8.0
	if st.AtrPct > 0 {
		sl = clampPct(SlAtrMult*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(TpAtrMultShort*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "sell", Score: 0.65, Strategy: "T5",
		Reason: fmt.Sprintf("T5趋势末端反转空(ADX%.1f regime=%s mom=%s rsi%.0f)", st.ADX, st.Regime, st.Momentum, st.RSI),
		Price: currentPrice, Symbol: st.Symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}

// RouteTemplate 按模板名触发单个模板(供回测 STRATEGY=T2/T3/T5/T6 单独验证)
func RouteTemplate(e *Engine, name string, st *CoinState, c5m []okx.Candle, px float64) *Signal {
	switch name {
	case "T2":
		return e.T2TrendBreakLong(st, c5m, px)
	case "T3":
		return e.T3HighVolLong(st, c5m, px)
	case "T5":
		return e.T5TrendEndShort(st, c5m, px)
	case "T6":
		return e.T6OBILong(st, c5m, px)
	case "T7":
		return e.T7ReversalLong(st, c5m, px)
	case "T8":
		return e.T8VolumeSpikeLong(st, c5m, px)
	case "T8S":
		return e.T8ShortVolumeClimax(st, c5m, px)
	case "TF":
		return e.TFlongFunding(st.Symbol, st, c5m, px)
	case "TFS":
		return e.TFshortFunding(st.Symbol, st, c5m, px)
	case "T9":
		return e.T9ScoreLong(st, c5m, px)
	default:
		return nil
	}
}

// RouteDetector 探测器主路由: 只跑已验证 PF>1 的模板(T1现有MR多 / T4现有MR空 / T8量能异常多)
// 同币同方向取最高分(不重复开)。返回最优单一信号或nil。
// 注: T2/T3/T5/T6/T7/T9 回测均 PF<1, 不纳入(避免拉低合并PF)。
func RouteDetector(e *Engine, st *CoinState, c5m, c1H, c15m []okx.Candle, px float64) *Signal {
	var longs, shorts []*Signal
	// T1(现有MR做多) + T8(量能异常多) + TF(Funding增强多)
	t1 := e.EvaluateMTF(st.Symbol, c5m, c1H, c15m, px, st.Regime, false)
	if t1 != nil && t1.Direction == "buy" {
		longs = append(longs, t1)
	}
	if s := e.T8VolumeSpikeLong(st, c5m, px); s != nil {
		longs = append(longs, s)
	}
	if s := e.TFlongFunding(st.Symbol, st, c5m, px); s != nil {
		longs = append(longs, s)
	}
	// T4(现有MR做空) + T8S(量能climax空) + TFS(Funding增强空)
	t4 := e.EvaluateMTF(st.Symbol, c5m, c1H, c15m, px, st.Regime, false)
	if t4 != nil && t4.Direction == "sell" {
		shorts = append(shorts, t4)
	}
	// T8S(量能climax做空): 补最稀缺的short信号
	if s := e.T8ShortVolumeClimax(st, c5m, px); s != nil {
		shorts = append(shorts, s)
	}
	if s := e.TFshortFunding(st.Symbol, st, c5m, px); s != nil {
		shorts = append(shorts, s)
	}

	best := func(sigs []*Signal) *Signal {
		if len(sigs) == 0 {
			return nil
		}
		b := sigs[0]
		for _, s := range sigs[1:] {
			if s.Score > b.Score {
				b = s
			}
		}
		return b
	}
	bLong := best(longs)
	bShort := best(shorts)
	if bLong != nil && bShort != nil {
		// 同币不可能同时多空(实盘禁止自我对冲), 取最高分
		if bLong.Score >= bShort.Score {
			return bLong
		}
		return bShort
	}
	if bLong != nil {
		return bLong
	}
	return bShort
}

// T6 OBI净买顺势多: obi=net_buy极端 & 价格站上EMA
// 盘口因子(实时维度, 与OHLCV低相关)——真正能突破MR框架的方向。
// 回测用bar代理(obiprox), 真值需离线采集/模拟盘测量; PF以代理近似为初筛, 不夸口。
func (e *Engine) T6OBILong(st *CoinState, c5m []okx.Candle, currentPrice float64) *Signal {
	if st == nil {
		return nil
	}
	if st.OBI != "net_buy" {
		return nil
	}
	// 价格站上5m EMA(顺势, 不接下跌中)
	n := len(c5m)
	if n < 20 {
		return nil
	}
	closes := closesOf(c5m[:n-1])
	ema5 := emaSeries(closes, 20)
	if len(ema5) == 0 || ema5[len(ema5)-1] <= 0 || currentPrice <= ema5[len(ema5)-1] {
		return nil
	}
	// 不追极端超买(防接在顶部)
	if st.RSI >= 75 {
		return nil
	}
	sl := e.SLPct
	tp := e.TPPct
	if st.AtrPct > 0 {
		sl = clampPct(slATRMultLong*st.AtrPct, slFloorPct, slCapPct)
		tp = clampPct(tpATRMult*st.AtrPct, tpFloorPct, tpCapPct)
	}
	return &Signal{
		Direction: "buy", Score: 0.55, Strategy: "T6",
		Reason: fmt.Sprintf("T6 OBI净买顺势多(obi=%s rsi%.0f)", st.OBI, st.RSI),
		Price: currentPrice, Symbol: st.Symbol, Deviation: st.Dev5m, AtrPct: st.AtrPct, Strength: 1.0,
		SLPct: sl, TPPct: tp,
	}
}
