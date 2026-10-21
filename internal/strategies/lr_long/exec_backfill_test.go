package lr_long

import (
	"os"
	"path/filepath"
	"testing"

	"quant-engine/internal/contract"
)

func writePack(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pack.json")
	body := `{
	  "version": "t",
	  "thresholds": {"long_p": 0.95, "short_p_long": 0.3},
	  "execution": {"sl_atr": 12, "sl_cap_pct": 8, "tp_atr": 36, "max_hold_min": 360, "stake": 0.1, "max_pos": 5},
	  "models": {"BTC-USDT-SWAP": {"w": [0,0,0,0,0,0,0], "b": 0}}
	}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestExecDefaultBackfill [P2-9] exec 字段缺失/零值 → 回填 X21 审定几何 SL16/cap8/TP24/180min。
//
//	why: config 漏写 tp_atr 旧实现会把 TPAtr=0 传下去 = TP 价=入场价, 出场几何失真。
func TestExecDefaultBackfill(t *testing.T) {
	// 全零 exec → 全部回填
	s, err := New(nil, writePack(t), 0, 0, contract.ExecParams{})
	if err != nil {
		t.Fatal(err)
	}
	e := s.Exec()
	if e.SLAtr != 16 || e.SLCapPct != 8 || e.TPAtr != 24 || e.MaxHoldMin != 180 {
		t.Fatalf("全零 exec 回填 = %+v, want SL16/cap8/TP24/180", e)
	}
	// 逐字段回填: 已给的不动, 缺的补 X21
	s2, err := New(nil, writePack(t), 0, 0, contract.ExecParams{SLAtr: 3, TPAtr: 5})
	if err != nil {
		t.Fatal(err)
	}
	e2 := s2.Exec()
	if e2.SLAtr != 3 || e2.TPAtr != 5 {
		t.Fatalf("已给字段不得覆盖: %+v", e2)
	}
	if e2.SLCapPct != 8 || e2.MaxHoldMin != 180 {
		t.Fatalf("缺失字段回填 = %+v, want cap8/180", e2)
	}
	// 现役 config 值(16/8/24/180)原样透传, 不吃回填
	s3, err := New(nil, writePack(t), 0, 0, contract.ExecParams{SLAtr: 16, SLCapPct: 8, TPAtr: 24, MaxHoldMin: 180})
	if err != nil {
		t.Fatal(err)
	}
	e3 := s3.Exec()
	if e3.SLAtr != 16 || e3.SLCapPct != 8 || e3.TPAtr != 24 || e3.MaxHoldMin != 180 {
		t.Fatalf("现役几何必须原样: %+v", e3)
	}
}
