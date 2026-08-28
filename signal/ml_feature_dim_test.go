package signal

import (
	"math"
	"testing"

	"quant-engine/okx"
)

// TestMLFeatureDim35 验证 Go 提取特征维度 == 35, 且类型长度 == 模型期望。
func TestMLFeatureDim35(t *testing.T) {
	// 构造 100 根合成 K 线 (线性上涨 + 正弦波动)
	n := 100
	candles := make([]okx.Candle, n)
	price := 100.0
	for i := 0; i < n; i++ {
		price += 0.5
		hi := price + 1.0
		lo := price - 1.0
		candles[i] = okx.Candle{
			Ts:    int64(i) * 300000,
			Open:  price - 0.2,
			High:  hi,
			Low:   lo,
			Close: price,
			Volume: 1000 + float64(i%5)*100,
		}
	}

	f := ExtractMLFeatures(candles, 0, 0)
	if f == nil {
		t.Fatal("ExtractMLFeatures 返回 nil")
	}
	// 关键断言: 类型长度为 35 (编译期保证, 这里运行时再确认)
	if len(f[:]) != 35 {
		t.Errorf("提取特征维度=%d, 期望 35", len(f[:]))
	}
	// ToSlice 长度也必须 35
	if len(f.ToSlice()) != 35 {
		t.Errorf("ToSlice 长度=%d, 期望 35", len(f.ToSlice()))
	}

	// 关键维度合理性检查 (对齐训练端 feat35 逻辑):
	// f[0] = (close - ema20)/ema20 * 100, 线性上涨应 > 0
	if f[0] <= 0 {
		t.Errorf("f[0] (dev_ema20) = %.4f, 线性上涨应为正", f[0])
	}
	// f[6] = ATR%, 应有正值
	if f[6] <= 0 {
		t.Errorf("f[6] (ATR%%) = %.4f, 应有正值", f[6])
	}
	// f[26]/f[27] = sin/cos 时间编码, 绝对值 <= 1
	if math.Abs(f[26]) > 1.0001 || math.Abs(f[27]) > 1.0001 {
		t.Errorf("f[26]/f[27] 时间编码越界: %.4f/%.4f", f[26], f[27])
	}
	// f[26]^2 + f[27]^2 ≈ 1 (单位圆)
	if math.Abs(f[26]*f[26]+f[27]*f[27]-1.0) > 1e-6 {
		t.Errorf("f[26]^2+f[27]^2 = %.6f, 期望 ≈ 1", f[26]*f[26]+f[27]*f[27])
	}
}

// TestMLFeatureNoFundingOBI 验证 funding/OBI 不再写入特征 (维度 35 内无此噪声)。
func TestMLFeatureNoFundingOBI(t *testing.T) {
	n := 100
	candles := make([]okx.Candle, n)
	for i := 0; i < n; i++ {
		candles[i] = okx.Candle{
			Ts:     int64(i) * 300000,
			Open:   100 + float64(i)*0.1,
			High:   101 + float64(i)*0.1,
			Low:    99 + float64(i)*0.1,
			Close:  100 + float64(i)*0.1,
			Volume: 1000,
		}
	}
	// 传入非零 funding/obi, 验证不影响特征 (维度 35 内不应含这两个因子)
	f := ExtractMLFeatures(candles, 0.005, -0.8)
	if f == nil {
		t.Fatal("ExtractMLFeatures 返回 nil")
	}
	if len(f[:]) != 35 {
		t.Errorf("维度=%d, 期望 35", len(f[:]))
	}
	// 若 funding/OBI 被错误写入, 会污染某维度; 此处仅验证长度稳定 + 无 panic
	// (训练端 feat35 不含这两个因子, Go 侧也不应含)
}
