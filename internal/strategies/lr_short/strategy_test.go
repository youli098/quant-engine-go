package lr_short

import "testing"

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
		{"涨regime原门槛(硬闸在Evaluate)", 0.30, 0.35, 0.05, 0.30},
		{"thrStrong关闭", 0.30, 0, -0.05, 0.30},
	}
	for _, c := range cases {
		if got := effThr(c.thr, c.thrStrong, c.poolRet); got != c.want {
			t.Errorf("%s: effThr(%.2f,%.2f,%.4f)=%.2f want %.2f",
				c.name, c.thr, c.thrStrong, c.poolRet, got, c.want)
		}
	}
}

// [U2] pickThr 三态: 涨段 thrUp(0=全禁)/非涨段 effThr/永不放宽。
func TestPickThr(t *testing.T) {
	// 涨段 + thrUp=0.15 → 0.15 (且不得宽于基准0.30)
	if thr, ok := pickThr(0.30, 0.35, 0.15, 0.0, true); !ok || thr != 0.15 {
		t.Fatalf("涨段U2: got thr=%.3f ok=%v", thr, ok)
	}
	// 涨段 + thrUp=0 → 全禁 (T4语义)
	if _, ok := pickThr(0.30, 0.35, 0, 0.0, true); ok {
		t.Fatalf("涨段thrUp=0必须全禁")
	}
	// 涨段 + thrUp 比基准宽 → 不放宽
	if thr, _ := pickThr(0.30, 0.35, 0.50, 0.0, true); thr != 0.30 {
		t.Fatalf("涨段不得放宽: got %.3f", thr)
	}
	// 非涨段 → effThr 语义 (急跌放宽/基准)
	if thr, ok := pickThr(0.30, 0.35, 0.15, -0.02, false); !ok || thr != 0.35 {
		t.Fatalf("非涨段急跌: got thr=%.3f ok=%v", thr, ok)
	}
	if thr, _ := pickThr(0.30, 0.35, 0.15, -0.001, false); thr != 0.30 {
		t.Fatalf("非涨段弱跌: got %.3f", thr)
	}
	// 趋势未知(btcUp=false) → 基准门槛 (fail-open)
	if thr, ok := pickThr(0.30, 0.35, 0.15, 0.0, false); !ok || thr != 0.30 {
		t.Fatalf("未知fail-open: got thr=%.3f ok=%v", thr, ok)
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
