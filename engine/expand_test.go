package engine

import (
	"testing"

	"quant-engine/okx"
)

// ===== 缓存数据结构验证 =====

func TestCacheDataStructures(t *testing.T) {
	e := &Engine{
		cache5m:     make(map[string][]okx.Candle),
		cache1H:     make(map[string][]okx.Candle),
		warmupCache: make(map[string][]okx.Candle),
	}

	// 写入
	e.cache5m["BTC-USDT-SWAP"] = []okx.Candle{
		{Ts: 1700000000000, Open: 50000, High: 51000, Low: 49000, Close: 50500, Volume: 100},
		{Ts: 1700000300000, Open: 50500, High: 51500, Low: 50000, Close: 51000, Volume: 110},
	}

	// 验证
	if len(e.cache5m) != 1 {
		t.Errorf("cache5m has %d coins, want 1", len(e.cache5m))
	}
	btc := e.cache5m["BTC-USDT-SWAP"]
	if len(btc) != 2 {
		t.Errorf("BTC has %d candles, want 2", len(btc))
	}
	if btc[0].Close != 50500 {
		t.Errorf("candle[0].Close = %v, want 50500", btc[0].Close)
	}
}

// ===== 常量非零验证 =====

func TestConstantsUsedInCode(t *testing.T) {
	critical := map[string]interface{}{
		"CostBP":          CostBP,
		"DefaultLeverage": DefaultLeverage,
		"MaxPos":          MaxPos,
		"StakePct":        StakePct,
		"ATRFloorPct":     ATRFloorPct,
		"MarginSafetyPct": MarginSafetyPct,
		"LossStreakN":     LossStreakN,
		"LossCoolCD":      LossCoolCD,
		"LiquidationPct":  LiquidationPct,
	}
	for name, val := range critical {
		switch v := val.(type) {
		case float64:
			if v == 0 {
				t.Errorf("%s = 0, should be non-zero", name)
			}
		case int:
			if v == 0 {
				t.Errorf("%s = 0, should be non-zero", name)
			}
		}
	}
}

// ===== 仓位上限合理性 =====

func TestPositionLimits(t *testing.T) {
	if MaxPos <= 0 {
		t.Error("MaxPos should be positive")
	}
	if DayCap <= 0 {
		t.Error("DayCap should be positive")
	}
	if StakePct*float64(MaxPos) > 1.0 {
		t.Errorf("StakePct×MaxPos = %v, should be <= 1.0", StakePct*float64(MaxPos))
	}
}

// ===== 成本参数合理性 =====

func TestCostReasonable(t *testing.T) {
	if CostBP < 1 || CostBP > 100 {
		t.Errorf("CostBP = %v, should be in [1, 100] bp", CostBP)
	}
}
