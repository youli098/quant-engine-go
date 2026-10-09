package signal

// lr_router.go — mtf7b LR 策略路由 (exp077_pool 冠军配置落地)
// [2026-09-21] 新架构接线: 419 币逐币 LR → p≥0.95 多 / p<0.30 空 →
//   (2026-10-07 终审口径: SL12/TP36, 已取代 TP16/TP12 —— exp179 与 10-05 两轮旧判决均作废)
// [2026-09-21 加 / 2026-09-22 回滚] 曾误加"仅 ASIA 时段(UTC 0-7 ∪ 21-23)开仓"的门,
//   依据是误判训练端做了同样过滤。实测信号文件 24 小时全覆盖、回测默认全天
//   ⇒ 该门砍掉 69% 的开仓机会且与 71.64 口径不符, 已删除。现在是**全天 24h 交易**。
//
// 与训练端逐条对齐 (勿改动, 改动=训练-服务偏斜):
//   1. nowMs = 最后一根【已收盘】5m bar 的开盘 ts (parity_export.py 同款)
//   2. 4H 动量只用开盘 ≤ nowMs-4h 的已收盘 bar
//   3. SL/TP 的 ATR = run_exp073._atr 口径: Wilder ATR14 价格单位,
//      预热 = mean(tr[0..13])【含 tr[0]】, 递推 i≥14 —
//      ⚠ 与特征侧 _atr_pct(预热 tr[1..14]) 错一位, 两者不可混用
//   4. SL% = min(SLAtr×atr/price×100, SLCapPct);  TP% = TPAtr×atr/price×100 (无截断)
//   6. Δmom 的历史池中位用当前值近似 (中位数 60min 漂移远小于其分布宽度;
//      训练端缺失填 0, 实时端无此场景 — 4H 历史恒可得)

import (
	"fmt"
	"math"
	"sync"
	"time"

	"quant-engine/okx"
)


// LRStrategyName LR 路径信号的 Strategy 标记 (Phase-2 排序分支识别用)
const LRStrategyName = "LR_mtf7b"


// lrRateLimiter 限频日志 (每币 10 分钟一条)
var (
	lrLogMu      sync.Mutex
	lrLastLog    = map[string]time.Time{}
	lrOffHours   int64 // 非ASIA训练时段拦截累计 (P1-4)
)

func lrLogThrottled(sym, format string, args ...interface{}) {
	lrLogMu.Lock()
	defer lrLogMu.Unlock()
	if now, ok := lrLastLog[sym]; ok && time.Since(now) < 10*time.Minute {
		return
	}
	lrLastLog[sym] = time.Now()
	logInfo("lr_router", format, args...)
}

// LREngine mtf7b LR 策略引擎
type LREngine struct {
	pack *LRPack
}

// NewLREngine 创建 LR 引擎
func NewLREngine(pack *LRPack) *LREngine {
	return &LREngine{pack: pack}
}

// CoinList 排序币池
func (e *LREngine) CoinList() []string { return e.pack.CoinList() }

// Stats 累计统计 (日志/前端用)
func (e *LREngine) Stats() string {
	lrLogMu.Lock()
	defer lrLogMu.Unlock()
	return fmt.Sprintf("LR只空 时段拒%d (多头已迁LGB)", lrOffHours)
}

// EvaluateLR LR 信号路径。参数语义与 StrategyRouter.Evaluate 相同。
// poolMom: 全池中位动量 [mom4,mom24,mom72] (引擎跨全币池聚合, nanmedian)
func (r *StrategyRouter) EvaluateLR(symbol string, currentPrice float64,
	c5m, c4H []okx.Candle) *Signal {

	if r.lrEngine == nil {
		return nil
	}
	lre := r.lrEngine
	n := len(c5m)
	if n < 120 {
		return nil
	}

	// 剔除未收盘最后一根 (evaluateML 同款时间判断)
	const barMs5m = 300000
	evalCandles := c5m
	if c5m[n-1].Ts+barMs5m > time.Now().UnixMilli() {
		evalCandles = c5m[:n-1]
	}
	m := len(evalCandles)
	if m < 120 {
		return nil
	}

	// ★ nowMs = 已收盘最后一根的开盘 ts (训练端 timeline 语义)
	nowMs := evalCandles[m-1].Ts

	// [2026-09-22 回滚] 此处曾有一道 ASIA 时段门 (仅 UTC 0-7 ∪ 21-23 允许开仓), 已证伪删除。
	//   证伪依据 (exp190 调查):
	//     ① sig_mtf7b.npz 的 OK 掩码 24 小时全覆盖; 真正触发开仓的候选点
	//        ASIA 外 17256 vs ASIA 内 7718 ⇒ 该门砍掉 69% 的机会
	//     ② exp077b_pool_grid.do_grid 默认 hset_grid=(0,) = 全天; exp175/179/180/
	//        final_check 均未传该参 ⇒ 71.64 权威基线就是【全天 24h】跑出来的
	//     ③ run_exp071_realistic.py:63 的 HOURS=ASIA 是重写后不再生效的死变量 (有变量≠生效)
	//   ⇒ 回测与实盘口径均为 24 小时交易, 不做任何时段限制。
	//   注: engine 层 TRADE_HOURS 老门 (v6 口径 北京 6-23) 在 LR 模式下仍跳过, 见 engine.go。

	// 全池中位动量 (provider 注入, 引擎聚合)
	var poolMom [3]float64
	if r.poolMomFn != nil {
		poolMom = r.poolMomFn(nowMs)
	}

	// 7 维基线特征 (parity 21/21 覆盖)
	feats, ok := ExtractLRFeatures(evalCandles, c4H, nowMs, poolMom)
	if !ok {
		return nil // warmup 不足 → 本 bar 放弃 (训练端同口径)
	}

	// SL/TP 用的 ATR14 价格单位 (run_exp073._atr 口径, 与特征侧 _atr_pct 错一位!)
	hs := make([]float64, m)
	ls := make([]float64, m)
	cs := make([]float64, m)
	for i, x := range evalCandles {
		hs[i] = x.High
		ls[i] = x.Low
		cs[i] = x.Close
	}
	atrPx := atrPriceAt(hs, ls, cs, 14, m-1)
	price := cs[m-1]
	if atrPx <= 0 || price <= 0 {
		return nil
	}
	atrPct := atrPx / price * 100.0

	// 概率与方向 (门槛来自包: 多 0.95 / 空 p<0.30)
	p, err := lre.pack.PredictLongLR(symbol, feats)
	if err != nil {
		// [吞错清理] 无该币系数/推理失败此前静默return, 补上下文(symbol/操作名), 不出信号的逻辑不变
		logWarn("signal", "[LR] %s PredictLongLR失败(无该币系数或推理错误): %v", symbol, err)
		return nil // 无该币系数
	}
	// 扫描摘要口径: LR 空侧 p_long 低 => sp=1-p
	RecordScanProb(p, 1.0-p)
	// [2026-09-24 分侧铁律] LR 只出空; 多头改走 LGB_long. 禁止 LR→buy.
	var direction string
	if p < lre.pack.Thresholds.ShortPLong {
		direction = "sell"
	} else {
		return nil
	}

	// SL/TP: min(SLAtr×atr%, cap) / TPAtr×atr% (训练端价格单位口径换算回 %)
	sl := lre.pack.Execution.SLAtr * atrPct
	if cap := lre.pack.Execution.SLCapPct; cap > 0 && sl > cap {
		sl = cap
	}
	tp := lre.pack.Execution.TPAtr * atrPct

	// ★ [2026-09-22 Score方向化] p 是"未来上涨的概率"。做空时 p 天然很低(门槛<0.30),
	//   若直接作 Score, 引擎的 杠杆因子(0.5+Score) 与 保证金因子(Score/0.5) 会把
	//   最确信的空单打上最低的杠杆/保证金 —— 方向反了。统一语义为"本方向置信度":
	//   做空用 1-p。Seq 排序(pack.SeqOf)不依赖 Score, 无副作用。
	//   (此处 direction 恒为 "sell" — 上面 else 分支已 return nil; 原 if 死条件已删。)
	conf := 1.0 - p
	reason := fmt.Sprintf("LR p=%.4f conf=%.4f atr=%.2f%%", p, conf, atrPct)
	return &Signal{
		Direction: direction,
		Score:     conf,     // 本方向置信度 (日志/杠杆因子/保证金因子; 排序走 Seq)
		Reason:    reason,
		Price:     currentPrice,
		Symbol:    symbol,
		Deviation: feats[0], // z24 (信息字段; LR 模式排序不用它)
		AtrPct:    atrPct,
		Strength:  1.0, // 训练端 STAKE 恒定 → 无置信度加权
		SLPct:     sl,
		TPPct:     tp,
		Strategy:  LRStrategyName,
		Seq:       lre.pack.SeqOf(symbol),
	}
}


// atrPriceAt — run_exp073._atr 口径的 Wilder ATR (价格单位, 非 %)。
// 预热 a[:n] = mean(tr[0..n-1])【含 tr[0]】; 递推 i≥n: a[i]=(a[i-1]*(n-1)+tr[i])/n。
// ⚠ 不可用 atrPctAt 代替 (那是 exp007._atr_pct 口径, 预热 tr[1..n], 差一根 bar)。
func atrPriceAt(h, l, c []float64, n, at int) float64 {
	m := len(c)
	if m < n+1 || at < n || at >= m {
		return 0
	}
	tr := make([]float64, m)
	tr[0] = h[0] - l[0]
	for i := 1; i < m; i++ {
		tr[i] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
	}
	a := 0.0
	for i := 0; i < n; i++ { // ★ tr[0..n-1] 含 tr[0] (训练端 nanmean(tr[:n]))
		a += tr[i]
	}
	a /= float64(n)
	for i := n; i <= at; i++ {
		a = (a*float64(n-1) + tr[i]) / float64(n)
	}
	return a
}
