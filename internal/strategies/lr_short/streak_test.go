package lr_short

import (
	"testing"

	"quant-engine/internal/contract"
)

// mkBars 生成 n 天的 5m K 线(每天 288 根), closes 为每日收盘价
func mkBars(closes []float64, startDay int64) []contract.OHLC {
	out := make([]contract.OHLC, 0, len(closes)*288)
	for d, c := range closes {
		dayMs := (startDay + int64(d)) * 86400000
		for k := 0; k < 288; k++ {
			out = append(out, contract.OHLC{
				Ts: dayMs + int64(k)*300000, Open: c, High: c, Low: c, Close: c,
			})
		}
	}
	return out
}

// TestStreakUTC_Basic 基本形态: 数据不足 / 昨跌 / 连涨1天 / 连涨2天
func TestStreakUTC_Basic(t *testing.T) {
	if _, ok := dailyStreakUTC(mkBars([]float64{1, 2}, 20000)); ok {
		t.Fatal("2 天数据应判 ok=false")
	}

	cases := []struct {
		name   string
		closes []float64
		want   int
	}{
		// 今日必须是最后一天(不参与), 昨日=倒数第2
		{"昨跌", []float64{1.0, 1.2, 1.1, 1.05}, 0},   // 昨日(1.1)<前日(1.2)
		{"昨涨前日跌", []float64{1.2, 1.0, 1.1, 1.15}, 1}, // 昨日 1.1>1.0 涨, 前日 1.0<1.2 停 → 1 天
		{"连涨2天", []float64{1.0, 1.1, 1.2, 1.25}, 2},   // 昨日 1.2>1.1, 前日 1.1>1.0 → 2 天
		{"平盘不算涨", []float64{1.0, 1.0, 1.0, 1.0}, 0},
	}
	for _, c := range cases {
		got, ok := dailyStreakUTC(mkBars(c.closes, 20000))
		if !ok {
			t.Fatalf("%s: 期望 ok=true", c.name)
		}
		if got != c.want {
			t.Errorf("%s: streak=%d, want %d", c.name, got, c.want)
		}
	}
}

// TestStreakUTC_Streak1Case 精确构造"昨涨且前日不涨"(streak==1) —— 这是被禁的形态
func TestStreakUTC_Streak1Case(t *testing.T) {
	// 日1=1.0, 日2=0.9(跌), 日3=1.0(涨), 日4=今日(不参与)
	bars := mkBars([]float64{1.0, 0.9, 1.0, 1.05}, 20000)
	got, ok := dailyStreakUTC(bars)
	if !ok || got != 1 {
		t.Fatalf("昨涨前日跌应 streak=1, got %d ok=%v", got, ok)
	}
	if blocked, _ := streak1Blocked(bars); !blocked {
		t.Fatal("streak1Blocked 应返回 true")
	}
}

// TestStreakUTC_NotStreak1 连涨 2 天不应被禁
func TestStreakUTC_NotStreak1(t *testing.T) {
	bars := mkBars([]float64{1.0, 0.9, 0.95, 1.0, 1.05}, 20000)
	got, ok := dailyStreakUTC(bars)
	if !ok {
		t.Fatal("ok 应为 true")
	}
	if got == 1 {
		t.Fatalf("连涨 2 天以上不该是 1, got %d", got)
	}
	if blocked, _ := streak1Blocked(bars); blocked {
		t.Fatal("连涨2天不应被禁")
	}
}

// TestStreakUTC_Switch 开关关闭时应放行
func TestStreakUTC_Switch(t *testing.T) {
	bars := mkBars([]float64{1.0, 0.9, 1.0, 1.05}, 20000)
	old := noStreak1On
	noStreak1On = false
	defer func() { noStreak1On = old }()
	if blocked, _ := streak1Blocked(bars); blocked {
		t.Fatal("开关关闭时应放行")
	}
}