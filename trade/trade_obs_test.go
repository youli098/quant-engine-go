package trade

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-engine/signal"
)

// obsOfAll 读回一行的 10 个观测列(全 NULL 时十个 ok 均为 false)。
func obsOfAll(t *testing.T, db *TradeDB, id int64) (v [10]float64, ok [10]bool) {
	t.Helper()
	var (
		a, b, c, d, e, f, g, h, i, j sql.NullFloat64
	)
	err := db.db.QueryRow(`SELECT sig_p, sig_score, arm_pct, vol_ratio, dev_bp, lag_s, cache_age_s, atr_pct, peak_pnl_pct, max_dd_pct FROM trades WHERE id=?`, id).
		Scan(&a, &b, &c, &d, &e, &f, &g, &h, &i, &j)
	if err != nil {
		t.Fatalf("读观测列失败: %v", err)
	}
	ns := []sql.NullFloat64{a, b, c, d, e, f, g, h, i, j}
	for k, n := range ns {
		v[k], ok[k] = n.Float64, n.Valid
	}
	return
}

func lastID(t *testing.T, db *TradeDB) int64 {
	t.Helper()
	var id int64
	if err := db.db.QueryRow(`SELECT MAX(id) FROM trades`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestInsertTradeObsWritesColumns [P0 观测列] 带观测值必须 10 列全落真值; 不带必须全 NULL。
//   铁律: 绝不写 0 冒充"无爆量/无偏离" —— 归因时 NULL 与真 0 混在一起算不出干净分桶。
func TestInsertTradeObsWritesColumns(t *testing.T) {
	dir := t.TempDir()
	db, err := NewTradeDB(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()

	obs := &TradeObs{SigP: 0.3355, SigScore: 0.6645, ArmPct: 2.5, VolRatio: 20.6,
		DevBp: 16.6, LagS: 19, CacheAgeS: 13, AtrPct: 1.4665, PeakPnl: 8.67, MaxDdPnl: -14.54}
	if err := db.InsertTradeObs("O-USDT-SWAP", "sell", 0.7279, 0.833, 42, -44.44, -14.54,
		"OCO", 4, 0.001, now, "v1", "live", "h1", obs); err != nil {
		t.Fatal(err)
	}
	v, ok := obsOfAll(t, db, lastID(t, db))
	want := [10]float64{0.3355, 0.6645, 2.5, 20.6, 16.6, 19, 13, 1.4665, 8.67, -14.54}
	for k := range want {
		if !ok[k] {
			t.Fatalf("第 %d 个观测列是 NULL, 必须落真值", k)
		}
		if diff := v[k] - want[k]; diff > 1e-9 || diff < -1e-9 {
			t.Errorf("第 %d 个观测列 got=%v want=%v", k, v[k], want[k])
		}
	}

	// 无观测值 → 10 列全 NULL(不能落 0)
	if err := db.InsertTrade("X-USDT-SWAP", "sell", 1, 2, 1, 1, 1, "t", 4, 0, now, "v1", "live", "h1"); err != nil {
		t.Fatal(err)
	}
	v2, ok2 := obsOfAll(t, db, lastID(t, db))
	for k := range ok2 {
		if ok2[k] {
			t.Errorf("无观测值时第 %d 列必须 NULL, 却落了 %v (0 会污染归因分桶)", k, v2[k])
		}
	}
}

// TestTradeObsOfMarker [P0] "本仓有观测值"的唯一标记是 SigScore!=0。
//   恢复仓/手动仓 SigScore=0 → nil → 落 NULL。
func TestTradeObsOfMarker(t *testing.T) {
	if tradeObsOf(nil) != nil {
		t.Error("nil 持仓必须返回 nil")
	}
	if tradeObsOf(&Position{Symbol: "A"}) != nil {
		t.Error("SigScore==0(恢复仓/手动仓)必须返回 nil, 否则落一堆假 0")
	}
	p := &Position{Symbol: "A", SigP: 0.3, SigScore: 0.7, TrailArmPct: 2.5, VolRatio: 3,
		DevBp: -12, LagS: 40, CacheAgeS: 8, EntryATR: 1.2, HighestPnl: 5, LowestPnl: -2}
	o := tradeObsOf(p)
	if o == nil {
		t.Fatal("SigScore!=0 必须返回观测值")
	}
	if o.SigP != 0.3 || o.SigScore != 0.7 || o.ArmPct != 2.5 || o.VolRatio != 3 ||
		o.DevBp != -12 || o.LagS != 40 || o.CacheAgeS != 8 || o.AtrPct != 1.2 ||
		o.PeakPnl != 5 || o.MaxDdPnl != -2 {
		t.Errorf("字段映射错位: %+v", *o)
	}
}

// TestSigDevBpFormula [P0] 与 engine.openLagFields 的「偏离=」同一公式, 且零值安全。
func TestSigDevBpFormula(t *testing.T) {
	if got := sigDevBp(nil); got != 0 {
		t.Errorf("nil 必须 0, got %v", got)
	}
	// RefPx=0 → 不能除零
	if got := sigDevBp(&signal.Signal{Price: 1, RefPx: 0}); got != 0 {
		t.Errorf("RefPx=0 必须 0, got %v", got)
	}
	// (1.0016/1.0 - 1)*1e4 = 16bp
	got := sigDevBp(&signal.Signal{Price: 1.0016, RefPx: 1.0})
	if got < 15.99 || got > 16.01 {
		t.Errorf("偏离公式变了: got %v want 16.0", got)
	}
}

// TestTrackExtremes [P0] 最高/最低浮盈的唯一出处。初值 0: 没浮亏过恒 0, 想多深就多深(负数)。
func TestTrackExtremes(t *testing.T) {
	p := &Position{}
	if TrackExtremes(p, 1.5) != true {
		t.Error("首次创新高必须返回 true")
	}
	if p.HighestPnl != 1.5 || p.LowestPnl != 0 {
		t.Errorf("got high=%v low=%v", p.HighestPnl, p.LowestPnl)
	}
	if TrackExtremes(p, 0.8) != false {
		t.Error("非新高必须返回 false")
	}
	if TrackExtremes(p, -3.2) != false {
		t.Error("亏损不能算新高")
	}
	if p.LowestPnl != -3.2 {
		t.Errorf("最大浮亏必须记 -3.2, got %v", p.LowestPnl)
	}
	TrackExtremes(p, -1.0)
	if p.LowestPnl != -3.2 {
		t.Errorf("最大浮亏必须单调不回退, got %v", p.LowestPnl)
	}
	if TrackExtremes(nil, 5) {
		t.Error("nil 必须返回 false")
	}
}

// TestObsColumnsMigrationIdempotent [P0] 老库补列必须幂等(重复打开不许报 duplicate column)。
func TestObsColumnsMigrationIdempotent(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "old.db")
	for i := 0; i < 3; i++ {
		db, err := NewTradeDB(p)
		if err != nil {
			t.Fatalf("第 %d 次打开失败(迁移不幂等?): %v", i+1, err)
		}
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('trades') WHERE name='max_dd_pct'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("max_dd_pct 列不存在: n=%d err=%v", n, err)
		}
		db.Close()
	}
}

// TestRecordPathsCarryObs [P0 源码契约] 两条记账路径都必须带观测值, 否则观测列静默全 NULL = 白改。
//   与 ghost_import_test 的契约断言同款写法。
func TestRecordPathsCarryObs(t *testing.T) {
	src, err := os.ReadFile("executor.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, fn := range []string{"func (e *Executor) recordTradeEx(", "func (e *Executor) recordPendingEx("} {
		i := strings.Index(s, fn)
		if i < 0 {
			t.Fatalf("找不到 %s", fn)
		}
		body := s[i : i+4000]
		if !strings.Contains(body, "tradeObsOf(pos)") {
			t.Errorf("%s 没有调用 tradeObsOf(pos) —— 观测值会静默丢失", fn)
		}
		if !strings.Contains(body, "InsertTradeObs(") {
			t.Errorf("%s 没有走 InsertTradeObs —— 观测列永远是 NULL", fn)
		}
	}
}

