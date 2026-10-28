package extreme_dip_long

import (
	"errors"
	"testing"

	"quant-engine/internal/contract"
)

// 本测试表覆盖 9 种形态; 全部打真实生产类型, 禁止复刻副本。
// 命名一律带 edl 前缀, 避免与同包 helper 撞名 (Go 同包测试共享符号)。

func edlCtx(sym string, btc24 float64, ok bool, nowMs int64) contract.MarketCtx {
	return contract.MarketCtx{
		Symbol:    sym,
		NowMs:     nowMs,
		Price:     100,
		Btc24hPct: btc24,
		Btc24hOK:  ok,
	}
}

func edlExec() contract.ExecParams {
	// 与生产 config.flex.json 一致: sl_atr/tp_atr 天文数字 + sl_cap_pct=25 → SL=25%, TP>=999 不挂
	return contract.ExecParams{SLAtr: 1000000, SLCapPct: 25, TPAtr: 1000000, MaxHoldMin: 780}
}

func edlPool() []string { return []string{"BTC", "ETH", "SOL"} }

// ① 池外币永不出单 (小币接刀是毒: 同形态全池每笔 -0.59%)
func TestEDL_PoolMiss(t *testing.T) {
	s := New(-8.0, edlPool(), 0, edlExec())
	if sig := s.Evaluate(edlCtx("DOGE", -9.0, true, 1000)); sig != nil {
		t.Fatalf("池外币 DOGE 不应出单, got %+v", sig)
	}
	// 全名形式应当命中
	if sig := s.Evaluate(edlCtx("BTC-USDT-SWAP", -9.0, true, 2000)); sig == nil {
		t.Fatal("全名 BTC-USDT-SWAP 应命中池子")
	}
}

// ② BTC24h 未知 → fail-closed (数据盲区不接刀)
func TestEDL_UnknownFailClosed(t *testing.T) {
	s := New(-8.0, edlPool(), 0, edlExec())
	if sig := s.Evaluate(edlCtx("BTC", -9.0, false, 1000)); sig != nil {
		t.Fatal("Btc24hOK=false 时必须 fail-closed")
	}
}

// ③ 未达阈值不出单 (-8.0 阈值时 -7.99 不出)
func TestEDL_BelowThreshold(t *testing.T) {
	s := New(-8.0, edlPool(), 0, edlExec())
	if sig := s.Evaluate(edlCtx("BTC", -7.99, true, 1000)); sig != nil {
		t.Fatal("-7.99% 未达 -8.0% 阈值, 不应出单")
	}
}

// ④ 边界含等号: 恰好 -8.0 出单 (与回测 chg <= thr 严格一致)
func TestEDL_BoundaryInclusive(t *testing.T) {
	s := New(-8.0, edlPool(), 0, edlExec())
	sig := s.Evaluate(edlCtx("BTC", -8.0, true, 1000))
	if sig == nil {
		t.Fatal("-8.0% 恰好等于阈值, 必须出单 (边界含等号)")
	}
	if sig.Side != contract.SideBuy {
		t.Fatalf("方向必须 buy, got %v", sig.Side)
	}
	if sig.Strategy != "extreme_dip_long" {
		t.Fatalf("策略名必须 extreme_dip_long, got %v", sig.Strategy)
	}
}

// ⑤ 出单几何与配置一致
func TestEDL_ExecPassthrough(t *testing.T) {
	ex := edlExec()
	s := New(-8.0, edlPool(), 0, ex)
	sig := s.Evaluate(edlCtx("ETH", -10.0, true, 1000))
	if sig == nil {
		t.Fatal("应出单")
	}
	if sig.Exec.SLCapPct != 25 || sig.Exec.MaxHoldMin != 780 {
		t.Fatalf("几何未透传: %+v", sig.Exec)
	}
	if !(sig.Exec.TPAtr >= 999*1) {
		t.Fatalf("TP 必须为不挂止盈口径(天文倍数), got %v", sig.Exec.TPAtr)
	}
}

// ⑥ 同币冷却期内不重复出单 (BTC 跌超 8% 常持续 1-2 天, 不去重会占满床位)
func TestEDL_Cooldown(t *testing.T) {
	cd := int64(4 * 60 * 60 * 1000)
	s := New(-8.0, edlPool(), cd, edlExec())
	if sig := s.Evaluate(edlCtx("BTC", -9.0, true, 1_000_000)); sig == nil {
		t.Fatal("首次应出单")
	}
	if sig := s.Evaluate(edlCtx("BTC", -9.5, true, 1_000_000+cd-1)); sig != nil {
		t.Fatal("冷却期内不应重复出单")
	}
	// 另一币不受影响
	if sig := s.Evaluate(edlCtx("ETH", -9.5, true, 1_000_000+1000)); sig == nil {
		t.Fatal("其他币不应被同币冷却影响")
	}
	// 冷却到期后可再出
	if sig := s.Evaluate(edlCtx("BTC", -10.0, true, 1_000_000+cd)); sig == nil {
		t.Fatal("冷却到期后应可再出单")
	}
}

// ⑦ 空池 = 策略永不生效 (配置漏 pool 时不许退化成全池接刀)
func TestEDL_EmptyPoolDisabled(t *testing.T) {
	s := New(-8.0, nil, 0, edlExec())
	if s.Enabled() {
		t.Fatal("空池必须 Enabled()=false")
	}
	if sig := s.Evaluate(edlCtx("BTC", -12.0, true, 1000)); sig != nil {
		t.Fatal("空池不许出单")
	}
	// nil 接收者同样安全
	var ns *Strategy
	if ns.Enabled() {
		t.Fatal("nil 策略 Enabled 必须 false")
	}
	if sig := ns.Evaluate(edlCtx("BTC", -12.0, true, 1000)); sig != nil {
		t.Fatal("nil 策略不许出单")
	}
}

// ⑧ 信号构建失败 → 占位回滚, 下一轮可重试 (与 funding_short P2-8 同惯例)
func TestEDL_SignalFailRollback(t *testing.T) {
	orig := newSignal
	defer func() { newSignal = orig }()
	newSignal = func(string, contract.Side, string, contract.Side, float64, contract.ExecParams,
		string, int64, float64) (*contract.Signal, error) {
		return nil, errors.New("boom")
	}
	s := New(-8.0, edlPool(), 4*60*60*1000, edlExec())
	if sig := s.Evaluate(edlCtx("BTC", -9.0, true, 1000)); sig != nil {
		t.Fatal("构建失败应返回 nil")
	}
	// 回滚后同币同一时刻应能重试(而不是被自己的占位锁死一轮冷却)
	newSignal = orig
	if sig := s.Evaluate(edlCtx("BTC", -9.0, true, 1000)); sig == nil {
		t.Fatal("失败后占位未回滚, 该币被锁死 4h")
	}
}

// ⑨ 阈值非负/零值回落默认 -8.0 (配置写错不许变成"任何时刻都开多")
func TestEDL_ThresholdSanity(t *testing.T) {
	s := New(0, edlPool(), 0, edlExec())
	if s.Threshold() != -8.0 {
		t.Fatalf("thr<=0 应回落 -8.0, got %v", s.Threshold())
	}
	// +5% 这种正阈值配错, 回落后也不能在 BTC 上涨时出单
	s2 := New(5.0, edlPool(), 0, edlExec())
	if sig := s2.Evaluate(edlCtx("BTC", 5.5, true, 1000)); sig != nil {
		t.Fatal("正阈值配置必须回落 -8.0, 不许在上涨时开多")
	}
}