package lr_short

import "testing"

// 质量包双门槛: effThr 三态 (关闭/涨regime收紧/跌regime原门槛)。
func TestEffThr(t *testing.T) {
	cases := []struct {
		name                string
		thr, thrUp, poolRet float64
		want                float64
	}{
		{"双门槛关闭(恒thr)", 0.30, 0, 0.05, 0.30},
		{"涨regime收紧", 0.30, 0.25, 0.01, 0.25},
		{"涨regime(边界0.0严格>)", 0.30, 0.25, 0.0, 0.30},
		{"跌regime原门槛", 0.30, 0.25, -0.02, 0.30},
		{"thrUp关但regime涨", 0.30, 0, 0.10, 0.30},
	}
	for _, c := range cases {
		if got := effThr(c.thr, c.thrUp, c.poolRet); got != c.want {
			t.Errorf("%s: effThr(%.2f,%.2f,%.4f)=%.2f want %.2f",
				c.name, c.thr, c.thrUp, c.poolRet, got, c.want)
		}
	}
}
