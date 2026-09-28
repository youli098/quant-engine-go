package signal

// lgb_long_router.go — LGB 多头路由：只出 buy，绝不出 sell.

import (
	"fmt"
	"sync"
	"time"

	"quant-engine/okx"
)


// LGBLongStrategyName 多头策略标记
const LGBLongStrategyName = "LGB_long"

var (
	lgbLongMu    sync.Mutex
	lgbLastLog   = map[string]time.Time{}
	lgbLongCand  int64
	lgbLongSkip  int64
)

// LGBLongEngine 多头引擎
type LGBLongEngine struct {
	pack *LGBLongPack
}

// NewLGBLongEngine 创建
func NewLGBLongEngine(pack *LGBLongPack) *LGBLongEngine {
	return &LGBLongEngine{pack: pack}
}

// Stats 统计
func (e *LGBLongEngine) Stats() string {
	lgbLongMu.Lock()
	defer lgbLongMu.Unlock()
	return fmt.Sprintf("LGB多候%d 维缺%d", lgbLongCand, lgbLongSkip)
}

func lgbLogThrottled(sym, format string, args ...interface{}) {
	lgbLongMu.Lock()
	defer lgbLongMu.Unlock()
	if now, ok := lgbLastLog[sym]; ok && time.Since(now) < 10*time.Minute {
		return
	}
	lgbLastLog[sym] = time.Now()
	logInfo("lgb_long_router", format, args...)
}

// EvaluateLGBLong 仅返回 side=buy；其他情况 nil.
func (r *StrategyRouter) EvaluateLGBLong(symbol string, currentPrice float64,
	c5m, c1H, c4H []okx.Candle) *Signal {

	if r.lgbLongEngine == nil {
		return nil
	}
	eng := r.lgbLongEngine
	if eng.pack == nil || !eng.pack.SidePolicy.AllowLong || eng.pack.SidePolicy.AllowShort {
		return nil // fail-closed: 包策略异常则不开多
	}
	n := len(c5m)
	if n < 1200 {
		return nil
	}
	const barMs5m = 300000
	eval := c5m
	if c5m[n-1].Ts+barMs5m > time.Now().UnixMilli() {
		eval = c5m[:n-1]
	}
	if len(eval) < 1200 {
		return nil
	}
	nowMs := eval[len(eval)-1].Ts

	var poolMom [3]float64
	if r.poolMomFn != nil {
		poolMom = r.poolMomFn(nowMs)
	}

	feats, ok := ExtractLGBLongFeatures(eval, c1H, c4H, nowMs, poolMom)
	if !ok {
		lgbLongMu.Lock()
		lgbLongSkip++
		lgbLongMu.Unlock()
		return nil
	}

	p, ok := eng.pack.PredictLong(feats[:])
	if ok {
		RecordScanProb(p, 0) // 只做多: 不计空概率
	}
	if !ok {
		lgbLongMu.Lock()
		lgbLongSkip++
		lgbLongMu.Unlock()
		return nil
	}
	if p < eng.pack.LongP() {
		return nil
	}
	// 铁律: 只做多
	direction := "buy"

	// SL/TP 与多头回测一致
	m := len(eval)
	hs := make([]float64, m)
	ls := make([]float64, m)
	cs := make([]float64, m)
	for i, x := range eval {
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
	ex := eng.pack.Exec()
	sl := ex.SLAtr * atrPct
	if ex.SLCapPct > 0 && sl > ex.SLCapPct {
		sl = ex.SLCapPct
	}
	tp := ex.TPAtr * atrPct

	// [2026-09-25 #56] 候选计数移到全部校验通过后, 避免 ATR/价格校验失败仍虚增 lgbLongCand
	lgbLongMu.Lock()
	lgbLongCand++
	lgbLongMu.Unlock()

	reason := fmt.Sprintf("LGB p=%.4f atr=%.2f%%", p, atrPct)
	return &Signal{
		Direction: direction,
		Score:     p,
		Reason:    reason,
		Price:     currentPrice,
		Symbol:    symbol,
		AtrPct:    atrPct,
		Strength:  1.0,
		SLPct:     sl,
		TPPct:     tp,
		Strategy:  LGBLongStrategyName,
		Seq:       0,
	}
}
