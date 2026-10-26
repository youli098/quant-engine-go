package v4feat

import (
	"math"
	"testing"
)

// 这一组测试锁死「退化输入」口径: 低流动性币的平盘 bar / 零成交 / 常数窗口
// 在 Python 训练侧都会产出**有限值**(np.maximum 保护), 绝不能变成 NaN。
// 历史事故: Go 曾对 (h==l) 返回 NaN → 毒化其后 288 根 z 窗口 →
// 43% 的可交易币(ATR>=0.3%)永久无信号, 且回测(97~100% 有效)看不出来。

func mkSeries(n int, flatEvery int, zeroVolEvery int) []Bar {
	b := make([]Bar, n)
	p := 100.0
	for i := range b {
		p *= 1.0 + 0.0007
		hi, lo := p*1.0009, p*0.9991
		v := 1e5
		if flatEvery > 0 && i%flatEvery == 0 {
			hi, lo = p, p // 平盘: h==l==c
		}
		if zeroVolEvery > 0 && i%zeroVolEvery == 0 {
			v = 0
		}
		b[i] = Bar{High: hi, Low: lo, Close: p, QuoteVol: v}
	}
	return b
}

// TestV4FlatBarsProduceValues 含平盘 bar 的序列必须仍然可算(平盘 → 0, 不是 NaN)
func TestV4FlatBarsProduceValues(t *testing.T) {
	// 每 3 根就有一根平盘 —— 比实盘最差的 FLY(78%) 还极端
	bars := mkSeries(1200, 3, 0)
	f, ok := ExtractV4(bars)
	if !ok {
		t.Fatal("含平盘 bar 时 ExtractV4 返回 false(会静默丢弃该币)")
	}
	for k := 0; k < 7; k++ {
		if math.IsNaN(f[k]) || math.IsInf(f[k], 0) {
			t.Fatalf("特征[%d] 非有限值: %v", k, f[k])
		}
	}
}

// TestV4ZeroVolume 零成交额 bar(数据缺失)占比高时仍可算
func TestV4ZeroVolume(t *testing.T) {
	bars := mkSeries(1200, 0, 2) // 一半的 bar 成交额为 0
	f, ok := ExtractV4(bars)
	if !ok {
		t.Fatal("零成交额时 ExtractV4 返回 false")
	}
	for k := 0; k < 7; k++ {
		if math.IsNaN(f[k]) {
			t.Fatalf("特征[%d] = NaN", k)
		}
	}
}

// TestV4ConstantWindow 价格完全不动(sd=0) → z=0, 与 Python np.maximum(sd,1e-12) 一致
func TestV4ConstantWindow(t *testing.T) {
	bars := make([]Bar, 700)
	for i := range bars {
		bars[i] = Bar{High: 100, Low: 100, Close: 100, QuoteVol: 0}
	}
	f, ok := ExtractV4(bars)
	if !ok {
		t.Fatal("常数序列应可算(z=0), 实际返回 false")
	}
	for k := 0; k < 7; k++ {
		if math.Abs(f[k]) > 1e-9 {
			t.Fatalf("常数窗口特征[%d] 应为 0, 实际 %v", k, f[k])
		}
	}
}

// TestV4WarmupGate 575 根是真实下限(287 预热 + 288 z 窗口), 少于它必须 false
func TestV4WarmupGate(t *testing.T) {
	if _, ok := ExtractV4(mkSeries(574, 0, 0)); ok {
		t.Fatal("574 根应判不可算")
	}
	if _, ok := ExtractV4(mkSeries(575, 0, 0)); !ok {
		t.Fatal("575 根应判可算")
	}
}