package engine

import (
	"math"
	"testing"

	"quant-engine/okx"
)

// TestBtcERFromDaily [10-22 招二形态闸] btcERFromDaily 纯函数边界与真值。
// 口径: ER(n) = |C_last - C_{last-n}| / Σ|C_i - C_{i-1}|, 只用已收盘日线。
func TestBtcERFromDaily(t *testing.T) {
	mk := func(closes ...float64) []okx.Candle {
		out := make([]okx.Candle, len(closes))
		for i, c := range closes {
			out[i] = okx.Candle{Ts: int64(i) * 86400000, Close: c}
		}
		return out
	}

	// --- 边界: 根数不足 ---
	if _, ok := btcERFromDaily(nil, 3); ok {
		t.Fatal("nil 必须 ok=false")
	}
	if _, ok := btcERFromDaily(mk(100, 110, 120), 3); ok {
		t.Fatal("3 根不足 n=3 所需 4 根, 必须 ok=false")
	}
	if _, ok := btcERFromDaily(mk(100, 110, 120, 130), 1); ok {
		t.Fatal("n<2 必须 ok=false (ER(1日)数学恒等=1 无意义)")
	}

	// --- 纯单边: 100 110 120 130 -> net=30 path=30 -> ER=1 ---
	if v, ok := btcERFromDaily(mk(100, 110, 120, 130), 3); !ok || math.Abs(v-1.0) > 1e-9 {
		t.Fatalf("单边趋势 ER 必须=1.0, 得 %.9f ok=%v", v, ok)
	}

	// --- 纯来回: 100 110 100 110 -> net=|110-100|=10, path=10+10+10=30 -> ER=1/3 ---
	if v, ok := btcERFromDaily(mk(100, 110, 100, 110), 3); !ok || math.Abs(v-1.0/3.0) > 1e-9 {
		t.Fatalf("来回震荡 ER 必须=0.3333, 得 %.9f ok=%v", v, ok)
	}

	// --- 今日(10-22)真实画像: 取最后 4 根日线 ---
	//   81912 -> 82577 -> 84502 -> 81898
	//   net  = |81898-81912|          = 14
	//   path = 665 + 1925 + 2604      = 5194
	//   ER   = 14/5194 = 0.0026954...  (BTC 连涨3天后一天跌回 = 典型来回抽形态)
	v, ok := btcERFromDaily(mk(81312, 81136, 81912, 82577, 84502, 81898), 3)
	if !ok {
		t.Fatal("今日画像必须 ok=true")
	}
	want := 14.0 / 5194.0
	if math.Abs(v-want) > 1e-9 {
		t.Fatalf("今日 ER 应为 %.9f, 得 %.9f", want, v)
	}
	if v > 0.35 {
		t.Fatalf("今日 ER=%.6f 必须 <=0.35 才会启用震荡市规则(实际区间判定变了?)", v)
	}

	// --- 零位移: 全平 -> path=0 -> ER 数学上 0/0 未定义, 必须 ok=false(fail-open, 不启用规则) ---
	if _, ok := btcERFromDaily(mk(100, 100, 100, 100), 3); ok {
		t.Fatal("零位移 path=0 无法定义 ER, 必须 ok=false(fail-open 保持现役行为)")
	}

	// --- 非法价格: Close<=0 必须拒绝(防脏数据把 ER 算成 1) ---
	if _, ok := btcERFromDaily(mk(100, 0, 100, 100), 3); ok {
		t.Fatal("Close<=0 必须 ok=false")
	}

	// --- n=5 窗口: 取最后 6 根 ---
	if _, ok := btcERFromDaily(mk(100, 110, 120, 130, 140), 5); ok {
		t.Fatal("5 根不足 n=5 所需 6 根, 必须 ok=false")
	}
	if v, ok := btcERFromDaily(mk(100, 110, 120, 130, 140, 150), 5); !ok || math.Abs(v-1.0) > 1e-9 {
		t.Fatalf("n=5 单边趋势 ER 必须=1.0, 得 %.9f ok=%v", v, ok)
	}
}