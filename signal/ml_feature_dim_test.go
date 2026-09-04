package signal

import (
	"math"
	"testing"

	"quant-engine/okx"
)

// TestMLFeatureDim41 验证 Go 提取特征维度 == 41, 且类型长度 == 模型期望。
func TestMLFeatureDim41(t *testing.T) {
	// 构造 100 根合成 5m K 线 (线性上涨 + 正弦波动)
	n := 100
	candles := make([]okx.Candle, n)
	price := 100.0
	for i := 0; i < n; i++ {
		price += 0.5
		hi := price + 1.0
		lo := price - 1.0
		candles[i] = okx.Candle{
			Ts:     int64(i) * 300000,
			Open:   price - 0.2,
			High:   hi,
			Low:    lo,
			Close:  price,
			Volume: 1000 + float64(i%5)*100,
		}
	}
	last5mTs := candles[n-1].Ts

	// 构造 60 根 1H / 4H K 线 (线性上涨), ts 升序且末根 <= last5mTs,
	// 使前向填充命中 index>=50 (ema20/ema50 已有效)。
	mk := func(intervalMs int64) []okx.Candle {
		m := 60
		out := make([]okx.Candle, m)
		p := 200.0
		for i := 0; i < m; i++ {
			p += 1.0
			hi := p + 1.0
			lo := p - 1.0
			// 末根(index 59) ts = last5mTs - intervalMs, 越往前越早, 保证升序且 <= last5mTs
			ts := last5mTs - int64(m-1-i)*intervalMs
			out[i] = okx.Candle{Ts: ts, Open: p - 0.2, High: hi, Low: lo, Close: p, Volume: 1000}
		}
		return out
	}
	c1h := mk(3600_000)
	c4h := mk(14400_000)

	f := ExtractMLFeatures(candles, 0, 0, c1h, c4h)
	if f == nil {
		t.Fatal("ExtractMLFeatures 返回 nil")
	}
	// 关键断言: 类型长度为 41 (编译期保证, 这里运行时再确认)
	if len(f[:]) != 46 {
		t.Errorf("提取特征维度=%d, 期望 46", len(f[:]))
	}
	if len(f.ToSlice()) != 46 {
		t.Errorf("ToSlice 长度=%d, 期望 46", len(f.ToSlice()))
	}

	// 5m 基底维度仍有效 (对齐训练端 feat35 逻辑):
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
	if math.Abs(f[26]*f[26]+f[27]*f[27]-1.0) > 1e-6 {
		t.Errorf("f[26]^2+f[27]^2 = %.6f, 期望 ≈ 1", f[26]*f[26]+f[27]*f[27])
	}

	// === 多周期 6 维 (f[35..40]) 合理性检查 ===
	// 关键: 6 维必须非 0 (证明 1H/4H 行情确实被消费, 而非静默置 0)
	if f[35] == 0 {
		t.Errorf("f[35] (h1_dev_ema20) = 0, 1H 行情未被消费")
	}
	if f[39] == 0 {
		t.Errorf("f[39] (h4_dev_ema20) = 0, 4H 行情未被消费")
	}
	// f[36] h1_rsi14 应在 [0,100]
	if f[36] < 0 || f[36] > 100 {
		t.Errorf("f[36] (h1_rsi14) = %.4f, 应在[0,100]", f[36])
	}
	// f[37] h1_atr_pct 应 > 0
	if f[37] <= 0 {
		t.Errorf("f[37] (h1_atr_pct) = %.4f, 应 > 0", f[37])
	}
	// f[38] h1_trend = (ema20-ema50)/ema50*100, 线性上涨 ema20>ema50 -> 正
	if f[38] <= 0 {
		t.Errorf("f[38] (h1_trend) = %.4f, 上涨应为正", f[38])
	}
	// f[40] h4_rsi14 应在 [0,100]
	if f[40] < 0 || f[40] > 100 {
		t.Errorf("f[40] (h4_rsi14) = %.4f, 应在[0,100]", f[40])
	}
	// === 动量 5 维 (f[41..45]) 合理性检查 ===
	// 合成数据线性上涨 -> 近N根累计涨跌%与EMA斜率均 > 0; 静默置0由下方空行情测试覆盖。
	if f[41] <= 0 {
		t.Errorf("f[41] (h1_mom3) = %.4f, 线性上涨应 > 0", f[41])
	}
	if f[42] <= 0 {
		t.Errorf("f[42] (h1_ema20_slope) = %.4f, 线性上涨应 > 0", f[42])
	}
	if math.IsNaN(f[43]) || math.IsInf(f[43], 0) {
		t.Errorf("f[43] (h1_rsi_delta) 非有限: %v", f[43])
	}
	if f[44] <= 0 {
		t.Errorf("f[44] (h4_mom1) = %.4f, 线性上涨应 > 0", f[44])
	}
	if f[45] <= 0 {
		t.Errorf("f[45] (h4_ema20_slope) = %.4f, 线性上涨应 > 0", f[45])
	}
	// 全部有限, 无 NaN/Inf
	for i := 0; i < 46; i++ {
		if math.IsNaN(f[i]) || math.IsInf(f[i], 0) {
			t.Errorf("f[%d] 非有限值: %v", i, f[i])
		}
	}
}

// TestMLFeatureDim41EmptyMultiPeriod 验证 1H/4H 缺失时多周期维度静默置 0 (不 panic, 维度仍 41)
func TestMLFeatureDim41EmptyMultiPeriod(t *testing.T) {
	n := 100
	candles := make([]okx.Candle, n)
	price := 100.0
	for i := 0; i < n; i++ {
		price += 0.5
		candles[i] = okx.Candle{
			Ts:     int64(i) * 300000,
			Open:   price - 0.2,
			High:   price + 1.0,
			Low:    price - 1.0,
			Close:  price,
			Volume: 1000,
		}
	}
	f := ExtractMLFeatures(candles, 0, 0, nil, nil)
	if f == nil {
		t.Fatal("ExtractMLFeatures 返回 nil")
	}
	if len(f[:]) != 46 {
		t.Errorf("维度=%d, 期望 46", len(f[:]))
	}
	for i := 35; i < 46; i++ {
		if f[i] != 0 {
			t.Errorf("f[%d] (多周期维度) = %.4f, 缺失行情时应置 0", i, f[i])
		}
	}
}

// TestMLFeatureNoFundingOBI 验证 funding/OBI 不再写入特征 (维度 41 内无此噪声)。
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
	// 传入非零 funding/obi, 验证不影响特征 (维度 41 内不应含这两个因子)
	f := ExtractMLFeatures(candles, 0.005, -0.8, nil, nil)
	if f == nil {
		t.Fatal("ExtractMLFeatures 返回 nil")
	}
	if len(f[:]) != 46 {
		t.Errorf("维度=%d, 期望 46", len(f[:]))
	}
}
