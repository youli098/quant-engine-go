package funding_short

import (
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// fakeFetch 假费率源: 可编程返回值
type fakeFetch struct {
	rate float64
	ft   int64
	err  error
	n    int
}

func (f *fakeFetch) fn(instId string) (float64, int64, error) {
	f.n++
	return f.rate, f.ft, f.err
}

func newTest(t *testing.T, rate float64, ft int64) (*Strategy, *fakeFetch) {
	t.Helper()
	ff := &fakeFetch{rate: rate, ft: ft}
	s := New(0.001, contract.ExecParams{SLAtr: 12, SLCapPct: 8, TPAtr: 36, MaxHoldMin: 360}, ff.fn)
	return s, ff
}

func ctxFor(sym string) contract.MarketCtx {
	return contract.MarketCtx{Symbol: sym, NowMs: 1770000000000, Price: 1.23}
}

// TestBoundaryInclusive 边界含等号: rate 恰为 thr=0.001 必须触发 (回测口径 rate>=thr)
func TestBoundaryInclusive(t *testing.T) {
	s, _ := newTest(t, 0.001, 111)
	s.cache["AAA-USDT-SWAP"] = fundInfo{Rate: 0.001, Ft: 111, At: now()}
	if sig := s.Evaluate(ctxFor("AAA-USDT-SWAP")); sig == nil {
		t.Fatal("rate==thr(0.001) 必须触发(含边界) — 回测口径 rate>=thr")
	}
	s2, _ := newTest(t, 0.00099, 222)
	s2.cache["BBB-USDT-SWAP"] = fundInfo{Rate: 0.00099, Ft: 222, At: now()}
	if sig := s2.Evaluate(ctxFor("BBB-USDT-SWAP")); sig != nil {
		t.Fatalf("rate=0.00099 < thr 不该触发, 却出了 %v", sig)
	}
}

// TestPeriodDedupe 每费率周期只触发一次
func TestPeriodDedupe(t *testing.T) {
	s, _ := newTest(t, 0.002, 333)
	s.cache["CCC-USDT-SWAP"] = fundInfo{Rate: 0.002, Ft: 333, At: now()}
	if s.Evaluate(ctxFor("CCC-USDT-SWAP")) == nil {
		t.Fatal("首次应触发")
	}
	if s.Evaluate(ctxFor("CCC-USDT-SWAP")) != nil {
		t.Fatal("同 fundingTime 二次评估必须不触发(周期去重)")
	}
	// 新结算周期恢复触发
	s.cache["CCC-USDT-SWAP"] = fundInfo{Rate: 0.002, Ft: 444, At: now()}
	if s.Evaluate(ctxFor("CCC-USDT-SWAP")) == nil {
		t.Fatal("新 fundingTime 应恢复触发")
	}
}

// TestStaleFailClosed 数据陈旧 >30min 不开仓
func TestStaleFailClosed(t *testing.T) {
	s, _ := newTest(t, 0.002, 555)
	s.cache["DDD-USDT-SWAP"] = fundInfo{Rate: 0.002, Ft: 555, At: now().Add(-31 * 60_000_000_000)}
	if sig := s.Evaluate(ctxFor("DDD-USDT-SWAP")); sig != nil {
		t.Fatal("31 分钟前的陈旧费率不得开仓(fail-closed)")
	}
}

// TestSideLock 分侧铁律: 只 sell
func TestSideLock(t *testing.T) {
	s, _ := newTest(t, 0.001, 666)
	if s.Side() != contract.SideSell {
		t.Fatal("funding_short 必须锁 sell 侧")
	}
	if s.Name() != "funding_short" {
		t.Fatalf("命名(决定 strategySideOf 映射)不得改动: %s", s.Name())
	}
}

func now() time.Time { return time.Now() }

// TestSignalShape 信号字段完整 + 分数域合法 (NewSignal 校验通过即证)
func TestSignalShape(t *testing.T) {
	s, _ := newTest(t, 0.002, 777)
	s.cache["EEE-USDT-SWAP"] = fundInfo{Rate: 0.002, Ft: 777, At: now()}
	sig := s.Evaluate(ctxFor("EEE-USDT-SWAP"))
	if sig == nil {
		t.Fatal("应触发")
	}
	if sig.Side != contract.SideSell || sig.Strategy != "funding_short" || sig.Exec.SLAtr != 12 || sig.Exec.TPAtr != 36 {
		t.Fatalf("信号字段不对: %+v", sig)
	}
	if sig.Score <= 0 || sig.Score > 1 {
		t.Fatalf("分数域越界: %v", sig.Score)
	}
}
