package trade

import (
	"testing"
	"time"

	"quant-engine/okx"
)

// TestPickExitFromFills_10-11事故回放 [2026-10-11 P0] 用当天真实成交回放:
// 12:13 旧单平仓成交 0.09839(buy) / 12:17 本单入场 0.099438(sell) / 12:27 本单止损 0.104279(buy)。
// 旧实现取"最早反向成交"=0.09839(旧单的), 把 -10.25U 记成 +0.97% 盈利 → 连亏清零 → 冷却失效。
// 新实现必须锚定本单入场成交之后 → 0.104279。
func TestPickExitFromFills_1011事故回放(t *testing.T) {
	base := time.Date(2026, 10, 11, 4, 0, 0, 0, time.UTC).UnixMilli() // 北京12:00
	min := int64(60000)
	fills := []okx.Fill{
		{Symbol: "MAGIC-USDT-SWAP", Side: "buy", Price: 0.09839, Timestamp: base + 13*min},  // 12:13 旧单平仓
		{Symbol: "MAGIC-USDT-SWAP", Side: "sell", Price: 0.099438, Timestamp: base + 17*min}, // 12:17 本单入场
		{Symbol: "MAGIC-USDT-SWAP", Side: "buy", Price: 0.104279, Timestamp: base + 27*min},  // 12:27 本单止损
	}
	// 同步路径的 tmp.Position: EntryTime 缺失(旧 bug 的根源), 只有入价
	pos := &Position{Symbol: "MAGIC-USDT-SWAP", Side: "sell", EntryPrice: 0.099438}
	px, ts, ok := pickExitFromFills(fills, pos, base+30*min)
	if !ok {
		t.Fatal("应挑到平仓成交")
	}
	if px != 0.104279 {
		t.Fatalf("平仓价错: got=%v want=0.104279 (旧bug会返回0.09839)", px)
	}
	if ts != base+27*min {
		t.Fatalf("平仓时刻错: got=%d want=%d", ts, base+27*min)
	}
	// 分批成交: 入场两笔(部分成交+补成交), 锚应取最后同向
	fills2 := append([]okx.Fill{
		{Symbol: "MAGIC-USDT-SWAP", Side: "sell", Price: 0.099430, Timestamp: base + 17*min},
	}, fills...)
	px2, _, ok2 := pickExitFromFills(fills2, pos, base+30*min)
	if !ok2 || px2 != 0.104279 {
		t.Fatalf("分批成交锚定失败: px=%v ok=%v", px2, ok2)
	}
}

// TestPickExitFromFills_无锚failSafe 锚不到且无 EntryTime → 不猜(宁可 PENDING 不记假账)。
func TestPickExitFromFills_无锚failSafe(t *testing.T) {
	base := time.Now().UnixMilli()
	fills := []okx.Fill{
		{Symbol: "X-USDT-SWAP", Side: "buy", Price: 1.0, Timestamp: base - 3600000}, // 只有旧单平仓成交
	}
	pos := &Position{Symbol: "X-USDT-SWAP", Side: "sell", EntryPrice: 2.0} // 入价与成交都对不上锚
	if _, _, ok := pickExitFromFills(fills, pos, base); ok {
		t.Fatal("无锚应 fail-safe 返回 false")
	}
	// EntryTime 兜底下界生效: 有 EntryTime 时按其取最早反向(偏离在±20%内)
	pos.EntryTime = time.UnixMilli(base - 7200000)
	pos.EntryPrice = 1.05 // 与成交价1.0偏离-4.8%, 过偏离过滤
	px, _, ok := pickExitFromFills(fills, pos, base)
	if !ok || px != 1.0 {
		t.Fatalf("EntryTime 兜底应挑到: px=%v ok=%v", px, ok)
	}
}

// TestPickExitFromFills_偏离过滤 荒谬成交价(>20%偏离)不许入账。
func TestPickExitFromFills_偏离过滤(t *testing.T) {
	base := time.Now().UnixMilli()
	fills := []okx.Fill{
		{Symbol: "X-USDT-SWAP", Side: "sell", Price: 1.0, Timestamp: base - 120000}, // 锚
		{Symbol: "X-USDT-SWAP", Side: "buy", Price: 1.5, Timestamp: base - 60000},   // +50% 荒谬价
	}
	pos := &Position{Symbol: "X-USDT-SWAP", Side: "sell", EntryPrice: 1.0}
	if _, _, ok := pickExitFromFills(fills, pos, base); ok {
		t.Fatal("偏离>20% 的成交价必须拒收")
	}
}

// TestImportFallbackStopsPct [2026-10-11 P0-2尾] 双源全失时兜底几何必须是策略上限族
// (SL=8%/TP=24%), 严禁退回默认 2%/3% 假几何(TIA假止损/MAGIC假止盈事故)。
func TestImportFallbackStopsPct(t *testing.T) {
	sl, tp := importFallbackStopsPct()
	if sl != 8.0 || tp != 24.0 {
		t.Fatalf("兜底几何被改: SL=%v TP=%v (应为8/24)", sl, tp)
	}
	if sl <= 3.0 || tp <= 5.0 {
		t.Fatalf("兜底几何疑似退回假默认(2/3): SL=%v TP=%v", sl, tp)
	}
}
