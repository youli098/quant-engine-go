package engine

import (
	"quant-engine/okx"
	"testing"
)

// ===== alignOrderSize 张数对齐 =====

func TestAlignOrderSize(t *testing.T) {
	tests := []struct {
		name   string
		size   float64
		lotSz  float64
		expect float64
	}{
		{"精确对齐", 1.0, 1.0, 1.0},
		{"向下取整", 1.7, 1.0, 1.0},
		{"最小张数", 0.3, 1.0, 0.0},
		{"小数张", 2.5, 0.1, 2.5},
		{"小数张取整", 2.57, 0.1, 2.5},
		{"lotSz=0 取整", 1.234, 0.0, 1.0},
		{"精确倍数", 3.0, 0.5, 3.0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := alignOrderSize(tt.size, tt.lotSz)
			if got != tt.expect {
				t.Errorf("alignOrderSize(%v, %v) = %v, want %v", tt.size, tt.lotSz, got, tt.expect)
			}
		})
	}
}

func TestAlignOrderSizeUp(t *testing.T) {
	tests := []struct {
		name   string
		size   float64
		lotSz  float64
		expect float64
	}{
		{"精确对齐", 1.0, 1.0, 1.0},
		{"向上取整", 1.3, 1.0, 2.0},
		{"最小张数", 0.3, 1.0, 1.0},
		{"小数张", 2.57, 0.1, 2.6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := alignOrderSizeUp(tt.size, tt.lotSz)
			// float64 精度比较
			diff := got - tt.expect
			if diff < -1e-9 || diff > 1e-9 {
				t.Errorf("alignOrderSizeUp(%v, %v) = %v, want %v", tt.size, tt.lotSz, got, tt.expect)
			}
		})
	}
}

// ===== barCloseAgeMs / lastBarAgeMs 缓存新鲜度 =====

func TestBarCloseAgeMs(t *testing.T) {
	now := int64(1700000000000) // 任意时刻
	barMs := int64(300000)      // 5 分钟

	tests := []struct {
		name string
		ts   []int64
	}{
		{"空序列", nil},
		{"单根已收盘", []int64{now - 2*barMs}},
		{"单根未收盘", []int64{now - barMs + 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candles := make([]okx.Candle, len(tt.ts))
			for i, ts := range tt.ts {
				candles[i] = okx.Candle{Ts: ts}
			}
			age := barCloseAgeMs(candles, barMs)
			if tt.ts == nil && age <= 0 {
				t.Error("空序列应返回极大值")
			}
		})
	}
}

// ===== maxf 工具函数 =====

func TestMaxf(t *testing.T) {
	if maxf(1.0, 2.0) != 2.0 {
		t.Error("maxf(1,2) should be 2")
	}
	if maxf(3.0, 2.0) != 3.0 {
		t.Error("maxf(3,2) should be 3")
	}
	if maxf(-1.0, -2.0) != -1.0 {
		t.Error("maxf(-1,-2) should be -1")
	}
}

// ===== max 整数版 =====

func TestMaxInt(t *testing.T) {
	if max(1, 2) != 2 {
		t.Error("max(1,2) should be 2")
	}
	if max(5, 3) != 5 {
		t.Error("max(5,3) should be 5")
	}
}
