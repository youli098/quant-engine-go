package funding_short

import (
	"fmt"
	"testing"

	"quant-engine/internal/contract"
)

// TestFiredRollbackOnSignalFailure [P2-8] fired 的生效写入以 NewSignal 成功为准:
//   - NewSignal 失败 → fired 回滚(本结算周期不烧掉, 下轮可重试) + sigFail 计数告警
//   - 成功 → fired 生效, 同 fundingTime 去重照旧
func TestFiredRollbackOnSignalFailure(t *testing.T) {
	s, _ := newTest(t, 0.002, 888)
	s.cache["GGG-USDT-SWAP"] = fundInfo{Rate: 0.002, Ft: 888, At: now()}

	old := newSignal
	fails := true
	newSignal = func(strategy string, strategySide contract.Side, symbol string, side contract.Side,
		score float64, exec contract.ExecParams, reason string, ts int64, price float64) (*contract.Signal, error) {
		if fails {
			return nil, fmt.Errorf("注入失败")
		}
		return old(strategy, strategySide, symbol, side, score, exec, reason, ts, price)
	}
	defer func() { newSignal = old }()

	// 构建失败: 不出信号
	if sig := s.Evaluate(ctxFor("GGG-USDT-SWAP")); sig != nil {
		t.Fatalf("NewSignal 失败不得出信号, got %v", sig)
	}
	// fired 必须回滚: 本周期未真正触发, 不算已触发
	if _, fired := s.fired["GGG-USDT-SWAP"]; fired {
		t.Fatal("NewSignal 失败必须 delete 回滚 fired(否则一次构建失败烧掉整个费率周期)")
	}
	// 计数告警
	if n := s.sigFail.Load(); n != 1 {
		t.Fatalf("sigFail 计数 = %d, want 1", n)
	}

	// 恢复构建: 同 fundingTime 必须仍可触发(失败没烧周期)
	fails = false
	if sig := s.Evaluate(ctxFor("GGG-USDT-SWAP")); sig == nil {
		t.Fatal("回滚后同 fundingTime 必须可重试触发")
	}
	if _, fired := s.fired["GGG-USDT-SWAP"]; !fired {
		t.Fatal("成功后 fired 必须生效")
	}
	// 成功后同周期去重照旧
	if sig := s.Evaluate(ctxFor("GGG-USDT-SWAP")); sig != nil {
		t.Fatalf("成功后同 fundingTime 必须去重, got %v", sig)
	}
	if n := s.sigFail.Load(); n != 1 {
		t.Fatalf("成功路径不得再计失败, sigFail = %d", n)
	}
}
