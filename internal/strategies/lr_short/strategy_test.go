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
