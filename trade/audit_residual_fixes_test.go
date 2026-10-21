package trade

// [2026-10-21 必修清单回归] 四项残余修复的行为级测试, 每个测试注释写明"旧码为什么红"。
//   ① 超时计时锚点统一(CheckPositions/nakedSuspects → resolveEntryTime 口径 + 30s TTL缓存)
//   ② 记账双计残窗统一(ClosePosition/settleFilledClose 与 pickExitFromFills 同口径挑价)
//   ③ 锁内网络IO清除(recordTradeEx/recordPendingEx 零网络, 预取随 ghostReconcile 传入)
//   ④ 幂等clOrdID断路(51004复用同ID + 15s超时 GetOrderByClOrdID 查实裁决不双开)

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"quant-engine/okx"
)

// ============================== ① 超时锚点统一 ==============================

// Test超时锚点_fills反推真实开仓时刻被采纳 [必修①回归]
// 旧码为什么红: 旧 nakedSuspects 的 age 直接用 pos.EntryTime(=SyncFromOKX 导入时刻=now),
// fills 反推得到的真实开仓时刻(3小时前)完全不被超时判定采纳 → age=0 永不超时 →
// 本用例期望 1 个裸奔嫌疑, 旧码返回 0 个, 断言必红(导入仓裸奔确认被人为推迟=晚平)。
func Test超时锚点_fills反推真实开仓时刻被采纳(t *testing.T) {
	now := time.Now()
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	var fetches int32
	e.fillsFetcher = func(symbol string, limit int) ([]okx.Fill, error) {
		atomic.AddInt32(&fetches, 1)
		return []okx.Fill{{Symbol: symbol, Side: "buy", Price: 1.0, Timestamp: now.Add(-3 * time.Hour).UnixMilli()}}, nil
	}
	e.positions = map[string]*Position{
		"T1-USDT-SWAP": {
			Symbol: "T1-USDT-SWAP", Side: "buy", EntryPrice: 1.0, Size: 1,
			EntryTime: now, EntryTimeApprox: true, Filled: true,
		},
	}
	suspects := e.nakedSuspects(now, 90*time.Second)
	if len(suspects) != 1 {
		t.Fatalf("fills反推的真实开仓时刻(3小时前)必须被超时判定采纳: 期望1个裸奔嫌疑, got %d (旧码用EntryTime=导入时刻age=0→漏判晚平)", len(suspects))
	}
	// [必修①] 30s TTL缓存: 重复判定不得每轮打API
	_ = e.nakedSuspects(now, 90*time.Second)
	_ = e.resolveEntryTime(e.positions["T1-USDT-SWAP"])
	if n := atomic.LoadInt32(&fetches); n != 1 {
		t.Fatalf("30s TTL缓存失效: 同一仓30s内应只打1次fills API, got %d", n)
	}
}

// Test超时锚点_EntryTimeApprox反推失败退回合成时刻 [必修①回归]
// 旧码为什么红(行为面): 旧 resolveEntryTime 反推失败静默退回, 与新码同; 此处钉住
// "反推失败保持现行为(用EntryTime)且不改判"的契约, 并验证负缓存不再重复打API。
func Test超时锚点_反推失败退回合成时刻(t *testing.T) {
	now := time.Now()
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	var fetches int32
	e.fillsFetcher = func(symbol string, limit int) ([]okx.Fill, error) {
		atomic.AddInt32(&fetches, 1)
		return nil, errors.New("429 rate limited")
	}
	pos := &Position{Symbol: "T2-USDT-SWAP", Side: "buy", EntryPrice: 1.0,
		EntryTime: now, EntryTimeApprox: true, Filled: true}
	got := e.resolveEntryTime(pos)
	if !got.Equal(now) {
		t.Fatalf("反推失败必须保持现行为退回 EntryTime: want %s got %s", now, got)
	}
	_ = e.resolveEntryTime(pos) // 负缓存: 不再打API
	if n := atomic.LoadInt32(&fetches); n != 1 {
		t.Fatalf("反推失败应负缓存30s, 期望1次API, got %d", n)
	}
}

// ============================== ② 记账挑价统一 ==============================

// Test记账挑价统一_多段成交恰好一行 [必修②回归]
// 旧码为什么红: ClosePosition/settleFilledClose 旧内联规则"60s窗口内第一笔反向成交"无入场下界,
// 会挑中 0.09839(上一单的平仓成交, 恰在60s窗口内且是列表首条反向), 而同步补记/reconcileByFills
// 的 pickExitFromFills 挑"入场锚之后最早反向成交"=0.0995 —— 同一笔平仓两条路径两种出价,
// 指纹含出价 → 去重失效 → trades.db 双行(盈亏双计)。统一到 selectExitForSettle 后两路径同价,
// 本用例断言"恰好一行"; 旧码无共享函数(编译红), 即便把旧内联规则搬进来跑也是 0.09839 vs 0.0995
// 两行 → 单行断言红。
func Test记账挑价统一_多段成交恰好一行(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	e.SetDB(db)

	nowMs := time.Now().UnixMilli()
	sec := int64(1000)
	fills := []okx.Fill{
		{Symbol: "M-USDT-SWAP", Side: "buy", Price: 0.09839, Timestamp: nowMs - 30*sec},   // 上一单平仓成交(反向, 在60s窗口内)
		{Symbol: "M-USDT-SWAP", Side: "sell", Price: 0.099438, Timestamp: nowMs - 25*sec}, // 本单入场
		{Symbol: "M-USDT-SWAP", Side: "buy", Price: 0.0995, Timestamp: nowMs - 20*sec},    // 本单平仓段1(部分成交)
		{Symbol: "M-USDT-SWAP", Side: "buy", Price: 0.104279, Timestamp: nowMs - 10*sec},  // 本单平仓段2
	}
	pos := &Position{Symbol: "M-USDT-SWAP", Side: "sell", EntryPrice: 0.099438, Size: 1,
		EntryTime: time.UnixMilli(nowMs - 25*sec), Leverage: 10, CtVal: 1}

	px, ts, ok := selectExitForSettle(fills, pos, nowMs)
	if !ok {
		t.Fatal("应挑到平仓成交")
	}
	if px != 0.0995 {
		t.Fatalf("必须挑入场锚后最早反向成交=0.0995, got %v (旧60s窗规则会错挑0.09839=上一单平仓成交)", px)
	}
	if ts.UnixMilli() != nowMs-20*sec {
		t.Fatalf("平仓时刻错: got %d want %d", ts.UnixMilli(), nowMs-20*sec)
	}

	// 同一笔平仓经两条路径落账(平仓链路 + 同步补记), 统一同口径挑价 → 指纹一致 → 恰好一行
	pnl := (1 - px/pos.EntryPrice) - e.fee*2
	e.recordTrade(pos, px, pnl, "平仓链路", withExitTs(ts))
	e.recordTrade(pos, px, pnl, "同步补记(同笔)", withExitTs(ts))
	total, _, _, _, err := db.GetTradeStats("")
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("同一平仓多段成交必须恰好一行, got %d 行 (旧码两路径挑价不同→指纹失配→双行双计)", total)
	}
}

// Test挑价统一_无残留60s窗内联挑价 [必修②静态回归]
// 旧码为什么红: 旧 ClosePosition/settleFilledClose 含 `now-f.Timestamp < 60000` 内联挑价循环,
// 与 pickExitFromFills 是两条规则; 统一后该模式必须清零。
func Test挑价统一_无残留60s窗内联挑价(t *testing.T) {
	src, err := os.ReadFile("executor.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "f.Side != pos.Side && now-f.Timestamp < 60000") {
		t.Fatal("残留旧'60s窗口第一笔反向成交'内联挑价: 必须统一走 selectExitForSettle(入场锚定版)")
	}
}

// ============================== ③ 锁内网络IO清除 ==============================

// extractFuncBody 提取 `sig` 起始函数的花括号体(含签名), 供 grep 式静态断言。
func extractFuncBody(src, sig string) string {
	i := strings.Index(src, sig)
	if i < 0 {
		return ""
	}
	depth := 0
	started := false
	for j := i; j < len(src); j++ {
		switch src[j] {
		case '{':
			depth++
			started = true
		case '}':
			depth--
			if started && depth == 0 {
				return src[i : j+1]
			}
		}
	}
	return src[i:]
}

// Test记账路径零网络_静态断言 [必修③回归·grep式]
// 旧码为什么红: 旧 recordTradeEx/recordPendingEx 函数体直接调 resolveEntryTime(GetFills)、
// resolveExitTimeFromFills(GetFills)、ctValOf(GetInstruments) —— 幽灵补记经 recordTradeLocked/
// recordPendingLocked 在 e.mu 持锁段内连打3次网络(冻结 executor 数十秒)。本断言直查函数体源码,
// 旧码命中这些符号 → 红; 新码记账核心只做指纹/落盘/DB(锁内只许本地磁盘)。
func Test记账路径零网络_静态断言(t *testing.T) {
	src, err := os.ReadFile("executor.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	for _, sig := range []string{"func (e *Executor) recordTradeEx(", "func (e *Executor) recordPendingEx("} {
		body := extractFuncBody(text, sig)
		if body == "" {
			t.Fatalf("未找到函数体: %s", sig)
		}
		for _, banned := range []string{
			"GetFills", "GetInstruments", "GetTickerPrice", "GetPendingOrders",
			"fetchFills(", "ctValOf(", "resolveEntryTime(", "resolveExitTimeFromFills(",
		} {
			if strings.Contains(body, banned) {
				t.Fatalf("%s 函数体含网络调用 %s: 记账核心必须零网络(预取在锁外随 opts 传入)", sig, banned)
			}
		}
	}
}

// Test记账锁内零网络_持锁补记不打API [必修③行为回归]
// 旧码为什么红: 旧 recordTradeLocked/recordPendingLocked → recordTradeEx 内部自查
// GetFills×2 + GetInstruments(幽灵补记路径实测), 本用例的 fillsFetcher 计数在旧码下不可能为0
// (旧码无注入点且真实现走 e.client; 其函数体断言见 Test记账路径零网络_静态断言 —— 旧码必红)。
// 此处钉住新契约: 持锁记账 0 次 API, 预取数据经 withPrefill 传入即落账。
func Test记账锁内零网络_持锁补记不打API(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "trades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	e.SetDB(db)
	var fetches int32
	e.fillsFetcher = func(symbol string, limit int) ([]okx.Fill, error) {
		atomic.AddInt32(&fetches, 1)
		return nil, nil
	}
	pos := &Position{Symbol: "L-USDT-SWAP", Side: "buy", EntryPrice: 1.0, Size: 1,
		EntryTime: time.Now(), Leverage: 10, CtVal: 1}
	fills := []okx.Fill{{Symbol: "L-USDT-SWAP", Side: "sell", Price: 0.99, Timestamp: time.Now().UnixMilli()}}
	e.mu.Lock()
	e.recordTradeLocked(pos, 0.99, -0.01, "幽灵补记(持锁)", withPrefill(fills, true), withExitTs(time.Now()))
	e.recordPendingLocked(pos, "幽灵补记(持锁,价未知)", withPrefill(fills, true))
	e.mu.Unlock()
	if n := atomic.LoadInt32(&fetches); n != 0 {
		t.Fatalf("持锁记账路径打API %d 次, 必须0次(旧码GetFills×2+GetInstruments在锁内)", n)
	}
	total, _, _, _, err := db.GetTradeStats("")
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("持锁补记应落账1行(带预取fills), got %d", total)
	}
}

// ============================== ④ 幂等clOrdID断路 ==============================

// Test幂等断路_超时但实已成交不双开 [必修④回归]
// 旧码为什么红: 旧 OpenPosition 内联下单 15s 超时直接 return "下单超时15s" 错误, 无 clOrdID、
// 无查单裁决 —— 请求超时≠没下单, 上层重试/下一轮信号会再下一笔(新订单)→双开。本用例 mock OKX:
// 下单实际已成交但响应超时(GetOrderByClOrdID 查实 exists&&filled), 断言 (a)按成功登记并拿到
// 真实 ordId (b)全程只下过1次单。旧码: executeEntryOrder 不存在(编译红); 内联逻辑在超时后
// 报错, "成功登记+仅1次下单"两条断言都不可满足。
func Test幂等断路_超时但实已成交不双开(t *testing.T) {
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	e.orderPlaceTimeout = 30 * time.Millisecond
	var places int32
	e.placeIOCWithID = func(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error) {
		atomic.AddInt32(&places, 1)
		time.Sleep(200 * time.Millisecond) // 响应超时, 但单已成交
		return &okx.OrderResult{OrderID: "OKX-REAL"}, nil
	}
	e.orderByClOrdID = func(instID, clOrdID string) (bool, bool, string, error) {
		return true, true, "1", nil // 查实: 已成交
	}
	e.fillsFetcher = func(symbol string, limit int) ([]okx.Fill, error) {
		return []okx.Fill{{Symbol: symbol, Side: "buy", Price: 1.0, OrderID: "OKX-REAL", Timestamp: time.Now().UnixMilli()}}, nil
	}
	rescale := func(limit float64) (string, float64, bool, error) { return "", 0, false, nil }
	req := entryOrderReq{instID: "T-USDT-SWAP", side: "buy", ordType: "limit", sz: "1", px: "1.0"}
	res, _, _, err := e.executeEntryOrder("cid-1", req, rescale)
	if err != nil {
		t.Fatalf("超时但查实已成交必须按成功继续登记, 不许报错更不许重下: %v", err)
	}
	if res == nil || res.OrderID != "OKX-REAL" {
		t.Fatalf("应带真实ordId正常登记(placeOCO依赖ordId匹配fills), got %+v", res)
	}
	if n := atomic.LoadInt32(&places); n != 1 {
		t.Fatalf("双开: 下单%d次, 必须恰好1次(超时≠没下单, 同clOrdID也不许盲目重下)", n)
	}
}

// Test幂等断路_51004缩张重试复用同clOrdID [必修④回归]
// 旧码为什么红: 旧 51004 缩张重试直接重发 PlaceOrderIOC(无 clOrdID) —— 若原单实际已收到
// (响应丢失), 重发即双开; 现契约: 同ID重发被 OKX 拒绝=原单已收到的信号。本用例断言两次
// 下单携带完全相同的 clOrdID; 旧码无 clOrdID 概念(编译红)。
func Test幂等断路_51004缩张重试复用同ClOrdID(t *testing.T) {
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	e.orderPlaceTimeout = 2 * time.Second
	var mu sync.Mutex
	var ids []string
	var n int32
	e.placeIOCWithID = func(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error) {
		mu.Lock()
		ids = append(ids, clOrdID)
		mu.Unlock()
		if atomic.AddInt32(&n, 1) == 1 {
			return nil, fmt.Errorf("51004: Position more than 200,000(contracts) after leverage adjustment")
		}
		return &okx.OrderResult{OrderID: "OK2"}, nil
	}
	var rescaled float64
	rescale := func(limit float64) (string, float64, bool, error) {
		rescaled = limit
		return "19", 19, true, nil
	}
	req := entryOrderReq{instID: "T-USDT-SWAP", side: "buy", ordType: "limit", sz: "20", px: "1.0"}
	res, szStr, size, err := e.executeEntryOrder("cid-2", req, rescale)
	if err != nil {
		t.Fatalf("51004缩张重试应成功: %v", err)
	}
	if res == nil || res.OrderID != "OK2" || szStr != "19" || size != 19 {
		t.Fatalf("缩张结果错: res=%+v szStr=%s size=%v", res, szStr, size)
	}
	if rescaled != 200000 {
		t.Fatalf("rescale 应收到OKX上限200000, got %v", rescaled)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 2 || ids[0] != "cid-2" || ids[1] != "cid-2" {
		t.Fatalf("51004缩张重试必须复用同一clOrdID(OKX幂等去重), got %v", ids)
	}
}

// Test幂等断路_查单未知态保守不重下 [必修④回归]
// 旧码为什么红: 旧码超时后无查单概念; 若补上重试而查单失败仍重下, "超时但实已成交"就双开。
// 契约: err!=nil=未知态 → 保守报错绝不重下。断言只下过1次单 + 返回错误。
func Test幂等断路_查单未知态保守不重下(t *testing.T) {
	e := NewExecutor(nil, 5, 0.0005, 1, 2, 120, 120, 0.5)
	e.orderPlaceTimeout = 20 * time.Millisecond
	var places int32
	e.placeIOCWithID = func(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error) {
		atomic.AddInt32(&places, 1)
		time.Sleep(200 * time.Millisecond)
		return &okx.OrderResult{OrderID: "LATE"}, nil
	}
	e.orderByClOrdID = func(instID, clOrdID string) (bool, bool, string, error) {
		return false, false, "", errors.New("query timeout")
	}
	rescale := func(limit float64) (string, float64, bool, error) { return "", 0, false, nil }
	req := entryOrderReq{instID: "T-USDT-SWAP", side: "buy", ordType: "limit", sz: "1", px: "1.0"}
	_, _, _, err := e.executeEntryOrder("cid-3", req, rescale)
	if err == nil {
		t.Fatal("查单未知态必须保守报错(不猜、不重下)")
	}
	if n := atomic.LoadInt32(&places); n != 1 {
		t.Fatalf("未知态绝不重下(防双开): 下单%d次, 必须1次", n)
	}
}

// Test幂等断路_clOrdID唯一 [必修④基础]
func Test幂等断路_ClOrdID唯一(t *testing.T) {
	a, b := newClOrdID(), newClOrdID()
	if a == "" || a == b {
		t.Fatalf("每个逻辑单 clOrdID 必须唯一: %q %q", a, b)
	}
}
