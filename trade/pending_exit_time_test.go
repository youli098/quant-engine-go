package trade

import (
	"path/filepath"
	"testing"
	"time"
)

// TestSanitizePendingExitTime [2026-11-23 P0] 占位行平仓时刻合法性。
// 病根: fills 只返回「同币上一笔」成交 → exit_time 被写成上一笔平仓时刻(早于本次开仓),
// 补价按 30 分钟窗匹配交易所真账永远失败(UVXY id=1259 丢 +2.12U)。
func TestSanitizePendingExitTime(t *testing.T) {
	now := time.Date(2026, 11, 23, 21, 57, 24, 0, time.Local)
	entry := time.Date(2026, 11, 23, 19, 26, 48, 0, time.Local)

	cases := []struct {
		name string
		when time.Time
		want time.Time
	}{
		{"零值→now", time.Time{}, now},
		{"上一笔平仓(早于开仓)→now", time.Date(2026, 11, 23, 18, 48, 0, 0, time.Local), now},
		{"未来1小时→now", now.Add(time.Hour), now},
		{"正常(开仓后2小时)→保留", time.Date(2026, 11, 23, 21, 40, 0, 0, time.Local), time.Date(2026, 11, 23, 21, 40, 0, 0, time.Local)},
		{"刚好等于开仓时刻→now(不容许倒流)", entry, now},
	}
	for _, c := range cases {
		got := sanitizePendingExitTime(c.when, entry, now)
		if !got.Equal(c.want) {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// TestBackfill_脏exit_time仍能补价 校验补价的退化匹配:
// exit_time 早于 entry(非法)时不再套 30 分钟窗, 退化为「开仓之后最近的一笔平仓」。
func TestBackfill_脏exit_time仍能补价(t *testing.T) {
	db, err := NewTradeDB(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("建库: %v", err)
	}
	defer db.Close()
	entry := time.Now().Add(-90 * time.Minute).Truncate(time.Second)
	// 脏行: exit_time 写成上一笔平仓时刻(比 entry 早 38 分钟) —— 复刻 UVXY id=1259
	if err := db.InsertTrade("UVXY-USDT-SWAP", "sell", 26.24, 0, 7.6, 0, 0,
		"PENDING_RECONCILE", 4, 0.0005, entry, "test", "live", "cfg",
		entry.Add(-38*time.Minute)); err != nil {
		t.Fatalf("插 PENDING: %v", err)
	}
	// 交易所真账: 开仓 90 分钟前, 平仓 3.5 小时前? -> 取开仓后 6 分钟的平仓
	hist := []OKXPosition{{
		InstID: "UVXY-USDT-SWAP", Direction: "short", Type: "2",
		OpenPx: 26.24, ClosePx: 25.9349, RealizedPnl: 2.12,
		CTime: entry, UTime: entry.Add(6 * time.Minute),
	}}
	fixed, unmatched, detail := BackfillPendingTrades(db, hist, time.Now().Add(-48*time.Hour))
	if fixed != 1 || unmatched != 0 {
		t.Fatalf("脏 exit_time 未回填: fixed=%d unmatched=%d detail=%v", fixed, unmatched, detail)
	}
	rows, err := db.LoadTradesForReconcile(time.Now().Add(-48*time.Hour), "live")
	if err != nil || len(rows) != 1 {
		t.Fatalf("读回 rows=%d err=%v", len(rows), err)
	}
	if rows[0].ExitPrice <= 0 || rows[0].CloseReason != "backfill(pos-history)" {
		t.Fatalf("回填结果异常: exit=%.6f reason=%q", rows[0].ExitPrice, rows[0].CloseReason)
	}
}