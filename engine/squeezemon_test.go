package engine

// [2026-11-24] 挤空监测器的隔离契约测试。
//
// 这些测试存在的理由: 该组件会成为实盘的常驻代码, 但它【绝不能】影响交易。
// 任何一条契约被破坏都必须让 go test 变红, 而不是等实盘出事才发现。

import (
	"os"
	"strings"
	"testing"
)

// TestSqBookStatsWindow 60s 信号窗口 / 60~120s 基线窗口的切分必须精确。
//
//	旧实现若把基线窗口算错, "笔速是基准的几倍"这个唯一判据就不可信。
func TestSqBookStatsWindow(t *testing.T) {
	now := int64(1_700_000_000_000)
	b := &sqBook{trades: []sqTrade{
		{tsMs: now - 30_000, buy: true, usd: 100, px: 1},  // 60s 内
		{tsMs: now - 20_000, buy: false, usd: 100, px: 1}, // 60s 内
		{tsMs: now - 15_000, buy: false, usd: 100, px: 1}, // 60s 内
		{tsMs: now - 10_000, buy: false, usd: 100, px: 1}, // 60s 内
		{tsMs: now - 5_000, buy: true, usd: 50, px: 1},    // 60s 内
		{tsMs: now - 90_000, buy: true, usd: 999, px: 1},  // 基线窗口(60~120s)
		{tsMs: now - 100_000, buy: true, usd: 999, px: 1}, // 基线窗口
		{tsMs: now - 200_000, buy: true, usd: 999, px: 1}, // 超窗, 必须忽略
	}}
	ratio, rate, base, ok := b.stats(now)
	if !ok {
		t.Fatalf("应有足够样本(n>=5)")
	}
	// 60s 窗口: buy=150, sell=300 → ratio=150/450=1/3
	if want := 1.0 / 3.0; ratio < want-1e-9 || ratio > want+1e-9 {
		t.Errorf("买量占比 = %.6f, 期望 %.6f (只算 60s 内)", ratio, want)
	}
	// 5 笔 / 60s
	if want := 5.0 / 60.0; rate < want-1e-9 || rate > want+1e-9 {
		t.Errorf("笔速 = %.6f, 期望 %.6f", rate, want)
	}
	// 基线: 2 笔 / 60s (200s 前那条必须被排除)
	if want := 2.0 / 60.0; base < want-1e-9 || base > want+1e-9 {
		t.Errorf("基线笔速 = %.6f, 期望 %.6f (200s 前必须忽略)", base, want)
	}
}

// TestSqBookStatsInsufficient 样本不足时必须返回 ok=false(不写脏数据)。
func TestSqBookStatsInsufficient(t *testing.T) {
	now := int64(1_700_000_000_000)
	b := &sqBook{trades: []sqTrade{
		{tsMs: now - 1000, buy: true, usd: 10},
		{tsMs: now - 2000, buy: true, usd: 10},
	}}
	if _, _, _, ok := b.stats(now); ok {
		t.Errorf("只有 2 笔(<5)应返回 ok=false")
	}
	empty := &sqBook{}
	if _, _, _, ok := empty.stats(now); ok {
		t.Errorf("空簿应返回 ok=false")
	}
}

// TestSqueezeMonOffByDefault 未设 SQUEEZE_MON 时必须完全不启动(零连接零 goroutine)。
func TestSqueezeMonOffByDefault(t *testing.T) {
	for _, v := range []string{"", "0", "true", "yes", "2"} {
		os.Setenv("SQUEEZE_MON", v)
		if squeezeMonEnabled() {
			t.Errorf("SQUEEZE_MON=%q 不应启用(只有 \"1\" 才启用)", v)
		}
	}
	os.Setenv("SQUEEZE_MON", "1")
	if !squeezeMonEnabled() {
		t.Errorf("SQUEEZE_MON=1 应启用")
	}
	os.Unsetenv("SQUEEZE_MON")
}

// TestSqueezeMonIsReadOnly 源码级契约: 监测器不得调用任何交易方法。
//
//	这是本组件最重要的约束 —— 它是常驻代码, 一旦误调 ClosePosition 就是真金白银。
func TestSqueezeMonIsReadOnly(t *testing.T) {
	b, err := os.ReadFile("squeezemon.go")
	if err != nil {
		t.Fatalf("读 squeezemon.go: %v", err)
	}
	src := string(b)
	// 去掉注释行, 避免注释里提到方法名造成误判
	var code strings.Builder
	for _, line := range strings.Split(src, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "//") {
			continue
		}
		code.WriteString(line)
		code.WriteString("\n")
	}
	body := code.String()

	forbidden := []string{
		"ClosePosition", "OpenPosition", "SetLeverage", "PlaceOrder",
		"AddPositionMargin", "ClosePositionLimit", "ShadowExit",
		"OpenShadowPosition", "shadowClose", "retirePos",
	}
	for _, f := range forbidden {
		if strings.Contains(body, f) {
			t.Errorf("监测器调用了交易方法 %q —— 违反只读契约", f)
		}
	}
	// 必须只用只读访问器
	allowed := []string{"GetPositions()", "GetShadowPositions()", "ctValOf("}
	for _, a := range allowed {
		if !strings.Contains(body, a) {
			t.Errorf("缺少只读访问器 %q", a)
		}
	}
}

// TestSqueezeMonIndependentWS 源码级契约: 必须自建连接, 不碰 ws_manager。
func TestSqueezeMonIndependentWS(t *testing.T) {
	b, err := os.ReadFile("squeezemon.go")
	if err != nil {
		t.Fatalf("读 squeezemon.go: %v", err)
	}
	src := string(b)
	if !strings.Contains(src, `Dial("wss://ws.okx.com/ws/v5/public"`) {
		t.Errorf("必须自建独立 WS 连接(直接 Dial 公共端点)")
	}
	if strings.Contains(src, "wsManager") || strings.Contains(src, "e.ws") {
		t.Errorf("不得引用 ws_manager —— 那条有闭市币重连风暴, 必须完全隔离")
	}
	if !strings.Contains(src, `"channel": "trades"`) {
		t.Errorf("必须订阅 trades 频道")
	}
}
