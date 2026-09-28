package portfolio

import "testing"

func TestDynMaxPosMatchesLegacy(t *testing.T) {
	cfg := Default()
	for _, c := range []struct {
		eq   float64
		want int
	}{{10.5, 5}, {100, 5}, {2, 1}, {20, 5}} {
		if got := DynMaxPos(c.eq, cfg); got != c.want {
			t.Fatalf("eq=%v got=%d want=%d", c.eq, got, c.want)
		}
	}
}
