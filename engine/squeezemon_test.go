package engine

// [2026-11-24] 挤空监测器的隔离契约测试。
//
// 这些测试存在的理由: 该组件会成为实盘的常驻代码, 但它【绝不能】影响交易。
// 任何一条契约被破坏都必须让 go test 变红, 而不是等实盘出事才发现。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mkTrades 造 10 笔 60s 内成交(6 买 4 卖, 各 100U) + 3 笔基线窗口成交。
func mkTrades(now int64) []sqTrade {
	return []sqTrade{
		{tsMs: now - 300_000, buy: true, usd: 999, px: 1}, // 超窗(120s 外), 必须忽略
		{tsMs: now - 100_000, buy: true, usd: 100, px: 1}, // 基线窗口
		{tsMs: now - 90_000, buy: true, usd: 100, px: 1},  // 基线窗口
		{tsMs: now - 80_000, buy: true, usd: 100, px: 1},  // 基线窗口
		{tsMs: now - 50_000, buy: true, usd: 100, px: 1},  // 60s 内
		{tsMs: now - 45_000, buy: true, usd: 100, px: 1},
		{tsMs: now - 40_000, buy: true, usd: 100, px: 1},
		{tsMs: now - 35_000, buy: true, usd: 100, px: 1},
		{tsMs: now - 30_000, buy: true, usd: 100, px: 1},
		{tsMs: now - 25_000, buy: true, usd: 100, px: 1},
		{tsMs: now - 20_000, buy: false, usd: 100, px: 1},
		{tsMs: now - 15_000, buy: false, usd: 100, px: 1},
		{tsMs: now - 10_000, buy: false, usd: 100, px: 1},
		{tsMs: now - 5_000, buy: false, usd: 100, px: 1},
	}
}

// TestSqBookStatsWindow 60s 信号窗口 / 60~120s 基线窗口的切分必须精确。
//
//	基线窗口算错, "笔速是基准的几倍"这个唯一判据就不可信。
func TestSqBookStatsWindow(t *testing.T) {
	now := int64(1_700_000_000_000)
	b := &sqBook{trades: mkTrades(now)}
	ratio, rate, base, n, turnover, _, ok := b.stats(now)
	if !ok {
		t.Fatalf("应有足够样本(10 笔 / 1000U)")
	}
	if n != 10 {
		t.Errorf("60s 内笔数 = %d, 期望 10", n)
	}
	if turnover < 999 || turnover > 1001 {
		t.Errorf("60s 内成交额 = %.1f, 期望 1000 (300s 前那条 999U 必须排除)", turnover)
	}
	// buy=600, sell=400 → 0.6
	if ratio < 0.6-1e-9 || ratio > 0.6+1e-9 {
		t.Errorf("买量占比 = %.6f, 期望 0.6", ratio)
	}
	if want := 10.0 / 60.0; rate < want-1e-9 || rate > want+1e-9 {
		t.Errorf("笔速 = %.6f, 期望 %.6f", rate, want)
	}
	// 基线: 3 笔 / 60s
	if want := 3.0 / 60.0; base < want-1e-9 || base > want+1e-9 {
		t.Errorf("基线笔速 = %.6f, 期望 %.6f", base, want)
	}
}

// TestSqBookStatsThinMarket 薄盘必须被拒绝 —— 每分钟几笔的"买量占比 1.00"毫无意义。
//
//	实测样本: PROS 20:52:53 只有 9 笔/60s 却显示占比 1.0000。
func TestSqBookStatsThinMarket(t *testing.T) {
	now := int64(1_700_000_000_000)
	// 9 笔全买, 但 < 10 笔门槛
	var few []sqTrade
	for i := 0; i < 9; i++ {
		few = append(few, sqTrade{tsMs: now - int64(i+1)*3000, buy: true, usd: 100, px: 1})
	}
	if r, _, _, _, _, _, ok := (&sqBook{trades: few}).stats(now); ok {
		t.Errorf("9 笔(<10) 应被拒绝")
	} else if r <= 0 {
		t.Errorf("薄盘也必须返回真实占比(全买应为 1.0), 不能抹成 %.2f —— 快照行要的就是这个值", r)
	}
	// 笔数够但成交额不足
	var tiny []sqTrade
	for i := 0; i < 12; i++ {
		tiny = append(tiny, sqTrade{tsMs: now - int64(i+1)*3000, buy: true, usd: 10, px: 1})
	}
	if _, _, _, _, _, _, ok := (&sqBook{trades: tiny}).stats(now); ok {
		t.Errorf("12 笔但只 120U(<500) 应被拒绝")
	}
	// 空簿
	if _, _, _, _, _, _, ok := (&sqBook{}).stats(now); ok {
		t.Errorf("空簿应被拒绝")
	}
}

// TestSqBookStatsOutOfOrder 队尾出现一条乱序旧成交时, 窗口不能被整体丢弃。
//
//	旧实现用 break, 这条用例会直接失败(ok=false)。OKX 批量推送不保证批内有序。
func TestSqBookStatsOutOfOrder(t *testing.T) {
	now := int64(1_700_000_000_000)
	tr := mkTrades(now)
	tr = append(tr, sqTrade{tsMs: now - 400_000, buy: true, usd: 999, px: 1}) // 乱序极旧单压队尾
	ratio, _, _, n, _, _, ok := (&sqBook{trades: tr}).stats(now)
	if !ok {
		t.Fatalf("乱序旧成交不应让整窗失效")
	}
	if n != 10 {
		t.Errorf("笔数 = %d, 期望 10", n)
	}
	if ratio < 0.6-1e-9 || ratio > 0.6+1e-9 {
		t.Errorf("买量占比 = %.6f, 期望 0.6", ratio)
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
	// 去掉注释行, 避免注释里提到方法名造成误判
	var code strings.Builder
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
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
	for _, a := range []string{"GetPositions()", "GetShadowPositions()", "ctValOf("} {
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
	if strings.Contains(src, "wsManager") {
		t.Errorf("不得引用 ws_manager —— 那条有闭市币重连风暴, 必须完全隔离")
	}
	if !strings.Contains(src, `"channel": "trades"`) {
		t.Errorf("必须订阅 trades 频道")
	}
	// [2026-11-24] OKX 的 pong 是文本帧, 必须在读循环里续期, 否则每 60s 断一次
	if !strings.Contains(src, "conn.SetReadDeadline(time.Now().Add(60 * time.Second))") {
		t.Errorf("读循环缺少读超时续期 —— OKX 的文本 pong 不触发 SetPongHandler, 会每 60s 断线")
	}
}

// TestSqueezeSnapshotBeforeThreshold 快照行必须记录在 −3% 门槛【之前】。
//
//	这是快照存在的唯一理由: 提供"没亏到 3% 时"的对照组。
//	一旦有人把快照挪到 `if pnl > -3.0 { continue }` 之后, 对照组就消失了 —— 测试变红。
func TestSqueezeSnapshotBeforeThreshold(t *testing.T) {
	b, err := os.ReadFile("squeezemon.go")
	if err != nil {
		t.Fatalf("读 squeezemon.go: %v", err)
	}
	src := string(b)
	iSnap := strings.Index(src, `"snap"`)
	iThresh := strings.Index(src, "if pnl > -3.0 {")
	if iSnap < 0 {
		t.Fatalf("找不到快照写入点(\"snap\")")
	}
	if iThresh < 0 {
		t.Fatalf("找不到 −3%% 门槛")
	}
	if iSnap > iThresh {
		t.Errorf("快照行在 −3%% 门槛之后 —— 对照组数据会全部丢失(只看亏损单)")
	}
	// CSV 必须区分两类行
	if !strings.Contains(src, "ts,symbol,side_tag,kind,") {
		t.Errorf("CSV 表头缺 kind 列 —— 事件行与快照行无法区分")
	}
	if !strings.Contains(src, `s.writeCSV(now, p.sym, tag, "event"`) {
		t.Errorf("事件行未标 kind=event")
	}
	// 无成交时占比必须给哨兵值, 不能记 0 冒充"全是卖"
	if !strings.Contains(src, "ratioOut = -1") {
		t.Errorf("无成交时未写哨兵 -1 —— 0 会被误读成'100%% 卖盘'")
	}
}

// TestWriteCSVColumnCount CSV 的列数必须与表头完全一致(13 列)。
//
//	上产时踩过: writeCSV 加了 kind 参数但 Fprintf 格式串没同步,
//	结果表头 13 列、数据 12 列 —— 分析脚本整列错位, 且不会报错。
func TestWriteCSVColumnCount(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sq.csv")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("建临时 CSV: %v", err)
	}
	s := &squeezeMon{csv: f}
	// 13 个字段: ts,symbol,side_tag,kind,pnl,buy_ratio,rate,base_rate,mult,sustained,price,n,turnover
	s.writeCSV(1700000000000, "PROS-USDT-SWAP", "live", "snap", -7.555, 0.42, 1.5, 3.0, 0.5, 90, 0.6805, 9, 1257)
	f.Close()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回 CSV: %v", err)
	}
	line := strings.TrimSpace(string(b))
	fields := strings.Split(line, ",")
	if len(fields) != 13 {
		t.Fatalf("CSV 列数 = %d, 期望 13 (表头也是 13 列) —— 写读已错位。实际行: %s", len(fields), line)
	}
	if fields[3] != "snap" {
		t.Errorf("第 4 列应为 kind=snap, 实际 %q", fields[3])
	}
	if fields[11] != "9" || fields[12] != "1257" {
		t.Errorf("末两列应为 n_trades=9 / turnover=1257, 实际 %q / %q", fields[11], fields[12])
	}
}

// TestCSVHeaderMatchesWriter 表头列数必须与 writeCSV 的字段数一致。
func TestCSVHeaderMatchesWriter(t *testing.T) {
	b, err := os.ReadFile("squeezemon.go")
	if err != nil {
		t.Fatalf("读 squeezemon.go: %v", err)
	}
	src := string(b)
	i := strings.Index(src, `f.WriteString("ts,symbol,`)
	if i < 0 {
		t.Fatalf("找不到 CSV 表头")
	}
	seg := src[i+len(`f.WriteString("`) : i+len(`f.WriteString("`)+300]
	hdr := seg[:strings.Index(seg, `
`)]
	if got := len(strings.Split(hdr, ",")); got != 13 {
		t.Errorf("表头列数 = %d, 期望 13: %s", got, hdr)
	}
}

// TestSqueezeBurstBeforeThreshold 爆量事件必须也记录在 −3% 门槛之前。
//
//	理由同快照: 01:40 那根 $198k 的瀑布发生在浮亏 −8% 附近, 但挤空(价格涨)时浮亏可能
//	还没到 3%, 若爆量行被门槛挡住就漏掉了"上涨方向的爆量"。
func TestSqueezeBurstBeforeThreshold(t *testing.T) {
	b, err := os.ReadFile("squeezemon.go")
	if err != nil {
		t.Fatalf("读 squeezemon.go: %v", err)
	}
	src := string(b)
	iBurst := strings.Index(src, `"burst"`)
	iThresh := strings.Index(src, "if pnl > -3.0 {")
	if iBurst < 0 {
		t.Fatalf("找不到爆量写入点(\"burst\")")
	}
	if iBurst > iThresh {
		t.Errorf("爆量行在 −3%% 门槛之后 —— 上涨方向的爆量会被漏掉")
	}
	if !strings.Contains(src, "sqBurstMult") || !strings.Contains(src, "sqBurstMin") {
		t.Errorf("缺少爆量判定参数(倍数/绝对额)")
	}
	if !strings.Contains(src, "sqBurstCdMs") {
		t.Errorf("缺少爆量冷却 —— 爆发期间每 5 秒一行会刷屏")
	}
}

// TestSafeDiv 除法保护: 基准为零时不能产生 Inf/NaN(会污染 CSV)。
func TestSafeDiv(t *testing.T) {
	if v := safeDiv(100, 0); v != 0 {
		t.Errorf("safeDiv(100,0) = %v, 期望 0", v)
	}
	if v := safeDiv(100, -1); v != 0 {
		t.Errorf("safeDiv(100,-1) = %v, 期望 0", v)
	}
	if v := safeDiv(100, 50); v != 2 {
		t.Errorf("safeDiv(100,50) = %v, 期望 2", v)
	}
}
