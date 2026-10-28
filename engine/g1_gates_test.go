package engine

import (
	"testing"
	"time"

	"quant-engine/internal/risk"
	"quant-engine/okx"
)

// [G1] trendFromDaily: 样本不足/坏价 → ok=false; 30天口径 = 最后一根 vs 倒数第31根。
func TestTrendFromDaily(t *testing.T) {
	mk := func(closes ...float64) []okx.Candle {
		out := make([]okx.Candle, len(closes))
		for i, c := range closes {
			out[i] = okx.Candle{Ts: int64(i) * 86400000, Close: c}
		}
		return out
	}
	if _, ok := trendFromDaily(mk(1, 2, 3)); ok {
		t.Fatalf("3根样本必须 ok=false")
	}
	ds := make([]float64, 31)
	for i := range ds {
		ds[i] = 100
	}
	ds[30] = 110 // 涨10%
	chg, ok := trendFromDaily(mk(ds...))
	if !ok || chg < 0.0999 || chg > 0.1001 {
		t.Fatalf("涨段: chg=%.4f ok=%v", chg, ok)
	}
	ds[30] = 90
	chg, _ = trendFromDaily(mk(ds...))
	if chg >= 0 {
		t.Fatalf("跌段必须 <0: %.4f", chg)
	}
	ds[0] = 0 // 坏价
	if _, ok := trendFromDaily(mk(ds...)); ok {
		t.Fatalf("坏价必须 ok=false")
	}
}

// [S3] coinTrendBook: get/update/stale 语义 + 未灌=未知。
func TestCoinTrendBook(t *testing.T) {
	b := &coinTrendBook{m: map[string]*coinTrendEntry{}}
	if _, ok := b.get("X"); ok {
		t.Fatalf("未灌必须 ok=false")
	}
	b.update("X", 0.05, true)
	if chg, ok := b.get("X"); !ok || chg != 0.05 {
		t.Fatalf("灌后应命中: %.3f %v", chg, ok)
	}
	b.update("X", -0.01, false)
	if _, ok := b.get("X"); ok {
		t.Fatalf("ok=false 须透传")
	}
	st := b.stale([]string{"X", "Y"}, 5, -1) // minAge=-1 → 恒陈旧(测试时序无关, 防flaky)
	if len(st) != 2 {
		t.Fatalf("stale 应含 X,Y: %v", st)
	}
	if st2 := b.stale([]string{"X"}, 5, 3600000); len(st2) != 0 {
		t.Fatalf("1h内刚灌的不该陈旧: %v", st2)
	}
}

// [S3] coinTrendBook: get 新鲜度(>48h=未知 fail-open) + stale 轮转/连续失败降级。
func TestCoinTrendBookFreshness(t *testing.T) {
	b := &coinTrendBook{m: map[string]*coinTrendEntry{}}
	b.update("X", 0.05, true)
	b.m["X"].fetchedAt = time.Now().UnixMilli() - 49*60*60*1000 // 49h 前
	if _, ok := b.get("X"); ok {
		t.Fatalf("fetchedAt>48h 必须视为未知(fail-open)")
	}
	b.m["X"].fetchedAt = time.Now().UnixMilli() - 47*60*60*1000 // 47h 前
	if chg, ok := b.get("X"); !ok || chg != 0.05 {
		t.Fatalf("47h 内应命中: %.3f %v", chg, ok)
	}
}

func TestCoinTrendStaleRotation(t *testing.T) {
	b := &coinTrendBook{m: map[string]*coinTrendEntry{}}
	syms := []string{"A", "B", "C"}
	// 轮转: 连续 3 轮各取 1 个, 必须 A,B,C 轮着来(原来恒取头部 → A,B 饿死 C)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		got := b.stale(syms, 1, -1)
		if len(got) != 1 {
			t.Fatalf("第%d轮应取1个: %v", i, got)
		}
		seen[got[0]] = true
	}
	if len(seen) != 3 {
		t.Fatalf("3 轮应轮转覆盖 A,B,C, 实际 %v", seen)
	}
	// 连续失败币降级: A 连败 3 次后有别人可选就先跳过
	b2 := &coinTrendBook{m: map[string]*coinTrendEntry{}}
	for i := 0; i < coinTrendFailSkip; i++ {
		b2.markFail("A")
	}
	for i := 0; i < 5; i++ { // 多跑几轮, 不许再选到 A(轮转起点会绕过 A)
		if got := b2.stale(syms, 1, -1); got[0] == "A" {
			t.Fatalf("连续失败币有别人可选时应跳过, 第%d轮却选了 A", i)
		}
	}
	// 但只剩它时补位重试(永不放弃)
	if got := b2.stale([]string{"A"}, 1, -1); len(got) != 1 || got[0] != "A" {
		t.Fatalf("只剩连续失败币时应补位重试: %v", got)
	}
	// 拉取成功清零失败计数
	b2.update("A", 0.01, true)
	if b2.fail["A"] != 0 {
		t.Fatalf("update 成功应清零连续失败计数: %d", b2.fail["A"])
	}
}

// [G1] g1LongBlock 三闸全表: 时段/BTC30d/LR共识, fail-closed 语义。
func TestG1LongBlock(t *testing.T) {
	b := &V2Bridge{}
	// 北京 21 点 (UTC 13:00)
	t21 := time.Date(2026, 10, 1, 13, 0, 0, 0, time.UTC).UnixMilli()
	if why := b.g1LongBlock(t21, 0.9, true, false, false); why == "" {
		t.Fatalf("21点必须拦")
	}
	// 北京 10 点 (UTC 02:00) + 趋势未知 → fail-closed
	t10 := time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC).UnixMilli()
	if why := b.g1LongBlock(t10, 0.9, true, false, false); why == "" {
		t.Fatalf("趋势未知必须拦(fail-closed)")
	}
	// [X25 归因] lr_long 豁免 BTC30d 段: 趋势未知/非涨段都不拦 (21-23/共识仍拦)
	if why := b.g1LongBlock(t10, 0.9, true, true, false); why != "" {
		t.Fatalf("lr_long豁免BTC30d后 10点+趋势未知必须放行, got %q", why)
	}
	if why := b.g1LongBlock(t21, 0.9, true, true, false); why == "" {
		t.Fatalf("豁免不得越过21-23闸")
	}
	// 已知非涨段
	b.SetBtcTrend(-0.02, true)
	if why := b.g1LongBlock(t10, 0.9, true, false, false); why == "" {
		t.Fatalf("非涨段必须拦")
	}
	// 涨段但 LR 缺失/不通过
	b.SetBtcTrend(0.05, true)
	if why := b.g1LongBlock(t10, 0.9, false, false, false); why == "" {
		t.Fatalf("LR缺失必须拦(fail-closed)")
	}
	if why := b.g1LongBlock(t10, 0.59, true, false, false); why == "" {
		t.Fatalf("LR p<0.6 必须拦(弃权不放行)")
	}
	// 全过 (E34: 共识 0.6 "必须赞成")
	if why := b.g1LongBlock(t10, 0.6, true, false, false); why != "" {
		t.Fatalf("全条件满足必须放行, got %q", why)
	}
	_ = risk.AsiaShanghai // 时区口径锚定(与 risk sessionGate 同源)
}

// TestBtc6hFrom5m [10-22 山寨阴跌闸] BTC 6h 涨跌幅纯函数: 单位=百分点, 边界=73根, 与 risk.momPct(C5m,72) 同构。
func TestBtc6hFrom5m(t *testing.T) {
	mk := func(closes ...float64) []okx.Candle {
		out := make([]okx.Candle, len(closes))
		for i, c := range closes {
			out[i] = okx.Candle{Ts: int64(i) * 300000, Close: c}
		}
		return out
	}
	// 边界: 72 根不够(需 73 根才够 lag=72)
	if _, ok := btc6hFrom5m(mk(make([]float64, 72)...)); ok {
		t.Fatalf("72 根必须 ok=false (需要 73)")
	}
	if _, ok := btc6hFrom5m(nil); ok {
		t.Fatalf("nil 必须 ok=false")
	}
	// 73 根: 第 0 根是参照, 最后一根 = 2 倍 -> +100.00 个百分点
	c := make([]float64, 73)
	for i := range c {
		c[i] = 100
	}
	c[0] = 100
	c[72] = 200
	v, ok := btc6hFrom5m(mk(c...))
	if !ok || v < 99.99 || v > 100.01 {
		t.Fatalf("涨100%%: v=%.4f ok=%v (单位必须是百分点)", v, ok)
	}
	// 跌 10%: +0.90x
	c2 := make([]float64, 73)
	for i := range c2 {
		c2[i] = 100
	}
	c2[0] = 100
	c2[72] = 90
	v2, ok := btc6hFrom5m(mk(c2...))
	if !ok || v2 < -10.01 || v2 > -9.99 {
		t.Fatalf("跌10%%: v=%.4f ok=%v", v2, ok)
	}
	// 平盘 = 0
	c3 := make([]float64, 73)
	for i := range c3 {
		c3[i] = 50
	}
	v3, ok := btc6hFrom5m(mk(c3...))
	if !ok || v3 != 0 {
		t.Fatalf("平盘: v=%.6f ok=%v", v3, ok)
	}
	// 参照价非正 -> ok=false (防除零/坏数据)
	c4 := make([]float64, 73)
	for i := range c4 {
		c4[i] = 100
	}
	c4[0] = 0
	if _, ok := btc6hFrom5m(mk(c4...)); ok {
		t.Fatalf("参照收盘=0 必须 ok=false")
	}
}
