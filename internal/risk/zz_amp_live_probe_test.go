package risk

// zz_amp_live_probe_test.go — 临时探针(用完即删): 用真实 5m 数据验证 ampGate 会拦

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"

	"quant-engine/internal/contract"
)

func toF(v interface{}) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

func TestAmpGate_RealDataProbe(t *testing.T) {
	b, err := os.ReadFile("D:/okx/5m/MEW-USDT-SWAP_5m.json")
	if err != nil {
		t.Skipf("数据不可读: %v", err)
	}
	var raw struct {
		Rows [][]interface{} `json:"rows"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Skipf("解析失败: %v", err)
	}
	var cs []contract.OHLC
	for i := len(raw.Rows) - 1; i >= 0 && len(cs) < 50; i-- {
		r := raw.Rows[i]
		if len(r) < 9 {
			continue
		}
		if s, ok := r[8].(string); !ok || s != "1" {
			continue // 只要已收盘
		}
		cs = append(cs, contract.OHLC{
			High: toF(r[2]), Low: toF(r[3]), Close: toF(r[4]),
		})
	}
	if len(cs) < 5 {
		t.Skip("已收盘 bar 不足")
	}
	for i, j := 0, len(cs)-1; i < j; i, j = i+1, j-1 {
		cs[i], cs[j] = cs[j], cs[i]
	}
	last := cs[len(cs)-1]
	amp := (last.High - last.Low) / last.Close * 100
	t.Logf("MEW 最后已收盘 bar: H=%.6f L=%.6f C=%.6f 振幅=%.4f%%", last.High, last.Low, last.Close, amp)

	g := ampGate{on: true, minPct: 0.9}
	ctx := contract.MarketCtx{C5m: cs}
	ok, why := g.Allow(nil, nil, ctx)
	if amp < 0.9 {
		if ok {
			t.Fatalf("振幅 %.4f%% < 0.9%% 应拒绝, 实际放行", amp)
		}
		t.Logf("✓ 正确拒绝: %s", why)
	} else {
		if !ok {
			t.Fatalf("振幅 %.4f%% >= 0.9%% 应放行, 实际拒绝: %s", amp, why)
		}
		t.Logf("✓ 正确放行")
	}
}