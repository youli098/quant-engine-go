package lr_short

import (
	"testing"

	"quant-engine/internal/contract"
)

// [G1 2026-10-01] effThr 双门槛: 急跌段(池24h<-1%)放宽 thrStrong, 其余 thr。
func TestEffThr(t *testing.T) {
	cases := []struct {
		name                    string
		thr, thrStrong, poolRet float64
		want                    float64
	}{
		{"急跌放宽(-1%边界外)", 0.30, 0.35, -0.011, 0.35},
		{"急跌恰好-1%(边界内不放宽,严格<)", 0.30, 0.35, -0.01, 0.30},
		{"弱跌原门槛", 0.30, 0.35, -0.001, 0.30},
		{"平稳原门槛", 0.30, 0.35, 0.0, 0.30},
		{"非双涨原门槛(双涨收紧在pickThr, 无涨段硬禁)", 0.30, 0.35, 0.05, 0.30},
		{"thrStrong关闭", 0.30, 0, -0.05, 0.30},
	}
	for _, c := range cases {
		if got := effThr(c.thr, c.thrStrong, c.poolRet); got != c.want {
			t.Errorf("%s: effThr(%.2f,%.2f,%.4f)=%.2f want %.2f",
				c.name, c.thr, c.thrStrong, c.poolRet, got, c.want)
		}
	}
}

// [U2/S3] pickThr 三态: 双涨(BTC30d涨 且 本币30d涨, upBoth) thrUp(0=全禁)/非双涨 effThr/永不放宽。
//   [参数名] upBoth 不是单看 BTC (btcUp 是旧名, 已改)。
func TestPickThr(t *testing.T) {
	// 双涨 + thrUp=0.15 → 0.15 (且不得宽于基准0.30)
	if thr, ok := pickThr(0.30, 0.35, 0.15, 0.0, true); !ok || thr != 0.15 {
		t.Fatalf("双涨U2: got thr=%.3f ok=%v", thr, ok)
	}
	// 双涨 + thrUp=0 → 全禁 (T4语义)
	if _, ok := pickThr(0.30, 0.35, 0, 0.0, true); ok {
		t.Fatalf("双涨thrUp=0必须全禁")
	}
	// 双涨 + thrUp 比基准宽 → 不放宽
	if thr, _ := pickThr(0.30, 0.35, 0.50, 0.0, true); thr != 0.30 {
		t.Fatalf("双涨不得放宽: got %.3f", thr)
	}
	// 非双涨 → effThr 语义 (急跌放宽/基准)
	if thr, ok := pickThr(0.30, 0.35, 0.15, -0.02, false); !ok || thr != 0.35 {
		t.Fatalf("非双涨急跌: got thr=%.3f ok=%v", thr, ok)
	}
	if thr, _ := pickThr(0.30, 0.35, 0.15, -0.001, false); thr != 0.30 {
		t.Fatalf("非双涨弱跌: got thr=%.3f", thr)
	}
	// 趋势未知(upBoth=false) → 基准门槛 (fail-open)
	if thr, ok := pickThr(0.30, 0.35, 0.15, 0.0, false); !ok || thr != 0.30 {
		t.Fatalf("未知fail-open: got thr=%.3f ok=%v", thr, ok)
	}
}

// [P1-10] New() thrUp>thr: 旧 pickThr 静默 min(thr) 全程无感 → 改为 New 钳制+logWarn。
//   thrUp 不得放宽于基准 thr (放宽=配置自相矛盾)。
func TestNewThrUpClampedWithWarn(t *testing.T) {
	p := writeLRPack(t, `{
	  "version": "t",
	  "thresholds": {"long_p": 0, "short_p_long": 0.3},
	  "execution": {"sl_atr": 8, "sl_cap_pct": 8, "tp_atr": 16, "max_hold_min": 360, "stake": 0.1, "max_pos": 5},
	  "models": {"BTC-USDT-SWAP": {"w": [0,0,0,0,0,0,0], "b": 0}}
	}`)
	// thrUp>thr → 钳到 thr
	s, err := New(p, 0.30, 0, 0.50, contract.ExecParams{})
	if err != nil {
		t.Fatal(err)
	}
	if s.thrUp != 0.30 {
		t.Fatalf("thrUp>thr 必须钳到 thr: got %.3f", s.thrUp)
	}
	// thrUp<=thr 原样
	s2, err := New(p, 0.30, 0, 0.15, contract.ExecParams{})
	if err != nil {
		t.Fatal(err)
	}
	if s2.thrUp != 0.15 {
		t.Fatalf("thrUp<=thr 不得动: got %.3f", s2.thrUp)
	}
	// 钳制后 pickThr 行为不变 (双涨=收紧到基准, 不放宽)
	if thr, ok := pickThr(s.thr, s.thrStrong, s.thrUp, 0, true); !ok || thr != 0.30 {
		t.Fatalf("钳制实例双涨应=基准: got thr=%.3f ok=%v", thr, ok)
	}
}

// [G1] LastP 同bar语义: nowMs 匹配才可用, 过期=ok=false。
func TestLastPSameBar(t *testing.T) {
	s := &Strategy{lastP: map[string]lastPRec{}}
	s.storeP("BTC-USDT-SWAP", 1000, 0.7)
	if p, ok := s.LastP("BTC-USDT-SWAP", 1000); !ok || p != 0.7 {
		t.Fatalf("同bar应命中: p=%.3f ok=%v", p, ok)
	}
	if _, ok := s.LastP("BTC-USDT-SWAP", 2000); ok {
		t.Fatalf("过期bar必须 ok=false")
	}
	if _, ok := s.LastP("ETH-USDT-SWAP", 1000); ok {
		t.Fatalf("他币必须 ok=false")
	}
}
