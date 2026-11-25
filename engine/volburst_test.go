package engine

import (
	"math"
	"os"
	"strings"
	"testing"

	"quant-engine/okx"
)

// mk5m 造一串 5m K 线，只要 QuoteVol 有意义。
func mk5mVol(vals ...float64) []okx.Candle {
	cs := make([]okx.Candle, len(vals))
	for i, v := range vals {
		cs[i] = okx.Candle{Ts: int64(i) * 300000, Open: 1, High: 1, Low: 1, Close: 1, QuoteVol: v}
	}
	return cs
}

// 正常路径：窗口 12 根全是 1000，最后一根 15000 → 15 倍。
func TestSigVolBurstBasic(t *testing.T) {
	e := &Engine{cache5m: make(map[string][]okx.Candle)}
	// 14 根：cs[1:13] 是 12 根窗口，cs[13] 是当前根。
	vals := make([]float64, 14)
	for i := range vals {
		vals[i] = 1000
	}
	vals[13] = 15000
	e.cache5m["AAA-USDT-SWAP"] = mk5mVol(vals...)

	mult, cur, med, ok := e.sigVolBurst("AAA-USDT-SWAP")
	if !ok {
		t.Fatal("14 根 + 有效成交额应该 ok")
	}
	if math.Abs(mult-15) > 1e-9 {
		t.Errorf("倍数应为 15，实际 %.6f", mult)
	}
	if cur != 15000 || med != 1000 {
		t.Errorf("cur/med 应为 15000/1000，实际 %v/%v", cur, med)
	}
}

// 数据不足（13 根）→ 不打标签。
func TestSigVolBurstTooShort(t *testing.T) {
	e := &Engine{cache5m: make(map[string][]okx.Candle)}
	vals := make([]float64, 13)
	for i := range vals {
		vals[i] = 1000
	}
	vals[12] = 50000
	e.cache5m["AAA-USDT-SWAP"] = mk5mVol(vals...)
	if _, _, _, ok := e.sigVolBurst("AAA-USDT-SWAP"); ok {
		t.Error("13 根必须返回 ok=false（窗口需要 12 根 + 当前 1 + 余量 1）")
	}
	if _, _, _, ok := e.sigVolBurst("NOT-EXIST"); ok {
		t.Error("不存在的币必须返回 ok=false")
	}
}

// 当前根零成交（死盘 / 股票代币闭市）→ 不打标签，避免 "vol=+Inf x"。
func TestSigVolBurstZeroCurrent(t *testing.T) {
	e := &Engine{cache5m: make(map[string][]okx.Candle)}
	vals := make([]float64, 14)
	for i := range vals {
		vals[i] = 1000
	}
	vals[13] = 0
	e.cache5m["AAA-USDT-SWAP"] = mk5mVol(vals...)
	if _, _, _, ok := e.sigVolBurst("AAA-USDT-SWAP"); ok {
		t.Error("当前根成交额为 0 必须 ok=false")
	}
}

// 窗口里一半以上零成交 → 中位不可信，不打标签。
func TestSigVolBurstMostlyDead(t *testing.T) {
	e := &Engine{cache5m: make(map[string][]okx.Candle)}
	vals := make([]float64, 14)
	for i := range vals {
		vals[i] = 5000
	}
	// cs[1:13] 这 12 根里放 7 个 0 → 只剩 5 个有效 < 6
	for i := 1; i <= 7; i++ {
		vals[i] = 0
	}
	vals[13] = 5000
	e.cache5m["AAA-USDT-SWAP"] = mk5mVol(vals...)
	if _, _, _, ok := e.sigVolBurst("AAA-USDT-SWAP"); ok {
		t.Error("窗口有效根数 <6 必须 ok=false")
	}
}

// 全零（完全没成交）→ 不打标签，绝不能出现除零。
func TestSigVolBurstAllZero(t *testing.T) {
	e := &Engine{cache5m: make(map[string][]okx.Candle)}
	vals := make([]float64, 20)
	e.cache5m["AAA-USDT-SWAP"] = mk5mVol(vals...)
	if _, _, _, ok := e.sigVolBurst("AAA-USDT-SWAP"); ok {
		t.Error("全零必须 ok=false")
	}
}

// 中位数用「排序后取中间」，不受极端值影响：窗口 11 个 100 + 1 个 1e9 → 中位 100。
func TestSigVolBurstMedianRobust(t *testing.T) {
	e := &Engine{cache5m: make(map[string][]okx.Candle)}
	vals := make([]float64, 14)
	for i := 1; i <= 12; i++ {
		vals[i] = 100
	}
	vals[5] = 1e9 // 窗口内一个巨大离群值
	vals[13] = 2000
	e.cache5m["AAA-USDT-SWAP"] = mk5mVol(vals...)
	mult, _, med, ok := e.sigVolBurst("AAA-USDT-SWAP")
	if !ok {
		t.Fatal("应该 ok")
	}
	if med != 100 {
		t.Errorf("中位应被离群值免疫（100），实际 %v", med)
	}
	if math.Abs(mult-20) > 1e-9 {
		t.Errorf("倍数应为 20，实际 %v", mult)
	}
}

// volTag 的文本形状必须稳定，后续要靠它做日志正则解析。
func TestVolTagFormat(t *testing.T) {
	e := &Engine{cache5m: make(map[string][]okx.Candle)}
	vals := make([]float64, 14)
	for i := range vals {
		vals[i] = 1000
	}
	vals[13] = 15000
	e.cache5m["AAA-USDT-SWAP"] = mk5mVol(vals...)
	got := e.volTag("AAA-USDT-SWAP")
	want := " vol=15.0x($15k/中位$1k)"
	if got != want {
		t.Errorf("volTag 格式变了（会破坏日志解析）:\n got=%q\nwant=%q", got, want)
	}
	if e.volTag("NOT-EXIST") != "" {
		t.Error("取不到时必须返回空串，不能打半截字段")
	}

	// 百万级格式
	if s := fmtVolUSD(1.5e6); s != "1.5M" {
		t.Errorf("fmtVolUSD(1.5e6)=%q，应为 1.5M", s)
	}
	if s := fmtVolUSD(0); s != "0" {
		t.Errorf("fmtVolUSD(0)=%q，应为 0", s)
	}
}

// 纯观测契约：函数不得改写缓存（调用前后逐字节一致）。
func TestSigVolBurstReadOnly(t *testing.T) {
	e := &Engine{cache5m: make(map[string][]okx.Candle)}
	vals := make([]float64, 14)
	for i := range vals {
		vals[i] = float64(1000 + i)
	}
	cs := mk5mVol(vals...)
	e.cache5m["AAA-USDT-SWAP"] = cs

	before := make([]float64, len(cs))
	for i, c := range cs {
		before[i] = c.QuoteVol
	}
	for i := 0; i < 5; i++ {
		e.sigVolBurst("AAA-USDT-SWAP")
		e.volTag("AAA-USDT-SWAP")
	}
	after := e.cache5m["AAA-USDT-SWAP"]
	if len(after) != len(before) {
		t.Fatalf("缓存长度被改变: %d -> %d", len(before), len(after))
	}
	for i := range after {
		if after[i].QuoteVol != before[i] {
			t.Fatalf("缓存第 %d 根成交额被改写: %v -> %v", i, before[i], after[i].QuoteVol)
		}
	}
}

// 源码契约：两处日志都必须带 volTag，否则观测会静默消失。
func TestSignalLogsCarryVolTag(t *testing.T) {
	src, err := os.ReadFile("engine_scan.go")
	if err != nil {
		t.Fatalf("读 engine_scan.go 失败: %v", err)
	}
	s := string(src)
	for _, anchor := range []string{
		`"[信号] %s %s score=%.2f dev=%.2f%%%s %s"`,
		`保证金$%.2f%s%s (限价单`,
	} {
		if !strings.Contains(s, anchor) {
			t.Errorf("日志格式串缺少 volTag 占位: %s", anchor)
		}
	}
	// 每个 anchor 附近必须有 volTag 调用
	i := strings.Index(s, "[信号] %s %s score=")
	if i < 0 || !strings.Contains(s[i:i+400], "e.volTag(") {
		t.Error("[信号] 行没有调用 e.volTag() —— 观测字段丢失")
	}
	j := strings.Index(s, "[下单成功]")
	if j < 0 || !strings.Contains(s[j:j+700], "e.volTag(") {
		t.Error("[下单成功] 行没有调用 e.volTag() —— 观测字段丢失")
	}
}