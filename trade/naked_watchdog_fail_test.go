package trade

import (
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// 1-2 裸奔保护：查询保护单「持续失败」不再被静默吞掉
// ---------------------------------------------------------------------------
//
// 背景（为什么要这几个测试）：
// 旧代码 CheckNakedPositions 里 GetPendingProtectAlgos 返回 err 时直接 continue，
// 没有任何计数。于是只要这个接口持续报错（限流/网关抽风），该仓位就
// 「永远查、永远跳过、永远不被保护也永远不被平」——静默裸奔。
// 实测裸奔 6 笔亏 $9.34，占全部真实盈利的 61%。

// TestBumpNakedQueryFail_累计次数与首次失败时刻
func TestBumpNakedQueryFail_累计次数与首次失败时刻(t *testing.T) {
	now := time.Now()
	p := &Position{Symbol: "X-USDT-SWAP"}

	f1, e1 := bumpNakedQueryFail(p, now)
	if f1 != 1 || e1 != 0 {
		t.Fatalf("第1次: 期望(1, 0)，实际(%d, %v)", f1, e1)
	}
	first := p.NakedQueryFailSince
	if first.IsZero() || !first.Equal(now) {
		t.Fatalf("首次失败时刻应记为 %v，实际 %v", now, first)
	}

	// 30 秒后再失败两次：次数累加，首次时刻不能变
	f2, _ := bumpNakedQueryFail(p, now.Add(30*time.Second))
	f3, e3 := bumpNakedQueryFail(p, now.Add(70*time.Second))
	if f2 != 2 || f3 != 3 {
		t.Fatalf("次数应累加到 3，实际 %d/%d", f2, f3)
	}
	if !p.NakedQueryFailSince.Equal(now) {
		t.Fatalf("首次失败时刻被改写了: %v", p.NakedQueryFailSince)
	}
	if e3 < 69*time.Second || e3 > 71*time.Second {
		t.Fatalf("持续时长应为 ~70s，实际 %v", e3)
	}
}

// TestShouldEscalateQueryFailure_次数与时长双条件
//
// 只看次数不行：主循环最快 2 秒一轮，3 轮才 6 秒，限流还没恢复就强平了。
// 只看时长也不行：慢轮一轮 50 秒，可能只是偶发抖动。必须两个条件同时满足。
func TestShouldEscalateQueryFailure_次数与时长双条件(t *testing.T) {
	cases := []struct {
		name    string
		fails   int
		elapsed time.Duration
		want    bool
	}{
		{"次数不够(2次/120s)", 2, 120 * time.Second, false},
		{"时长不够(3次/59s)", nakedQueryFailMax, 59 * time.Second, false},
		{"双达标(3次/60s)", nakedQueryFailMax, 60 * time.Second, true},
		{"双达标(5次/600s)", 5, 600 * time.Second, true},
		{"零次", 0, 0, false},
	}
	for _, c := range cases {
		if got := shouldEscalateQueryFailure(c.fails, c.elapsed); got != c.want {
			t.Fatalf("%s: 期望 %v，实际 %v", c.name, c.want, got)
		}
	}
}

// TestNakedSuspects_NeedsStopGuard走紧急阈值
//
// NeedsStopGuard 是「本地 3 次重试 + 1 次延迟重试全部挂不上保护单」的标记。
// 旧代码全库只写不读（grep 无任何读取点），是死标记；现在必须在
// nakedSuspects 里被读取，让这类仓位跳过常规 timeout。
func TestNakedSuspects_NeedsStopGuard走紧急阈值(t *testing.T) {
	now := time.Now()
	e := &Executor{positions: map[string]*Position{}}

	// 成交 8 秒、有 NeedsStopGuard → 走 5 秒紧急阈值，必须被挑出且 Urgent=true
	e.positions["URGENT-USDT-SWAP"] = &Position{
		Symbol: "URGENT-USDT-SWAP", Filled: true,
		FilledAt: now.Add(-8 * time.Second), NeedsStopGuard: true,
	}
	// 同样成交 8 秒、无标记 → 30 秒阈值未到，不该被挑出
	e.positions["NORMAL-USDT-SWAP"] = &Position{
		Symbol: "NORMAL-USDT-SWAP", Filled: true,
		FilledAt: now.Add(-8 * time.Second),
	}

	got := e.nakedSuspects(now, 30*time.Second)
	if len(got) != 1 {
		t.Fatalf("期望只挑出1个紧急仓位，实际 %d 个: %+v", len(got), got)
	}
	if got[0].Symbol != "URGENT-USDT-SWAP" {
		t.Fatalf("挑错对象(应为带NeedsStopGuard的那个): %s", got[0].Symbol)
	}
	if !got[0].Urgent {
		t.Fatalf("NeedsStopGuard 仓位应标记 Urgent=true")
	}
}

// TestNakedSuspects_紧急阈值仍受Filled约束
//
// 防止「紧急」被滥用成绕过所有保护：未成交、正在挂单、正在平仓的仓位
// 即便带 NeedsStopGuard 也不能被平。
func TestNakedSuspects_紧急阈值仍受Filled约束(t *testing.T) {
	now := time.Now()
	e := &Executor{positions: map[string]*Position{}}

	e.positions["A"] = &Position{Symbol: "A", Filled: false, FilledAt: now.Add(-600 * time.Second), NeedsStopGuard: true}
	e.positions["B"] = &Position{Symbol: "B", Filled: true, FilledAt: now.Add(-600 * time.Second), NeedsStopGuard: true, OCOManaging: true}
	e.positions["C"] = &Position{Symbol: "C", Filled: true, FilledAt: now.Add(-600 * time.Second), NeedsStopGuard: true, Closing: true}
	e.positions["D"] = &Position{Symbol: "D", Filled: true, FilledAt: now.Add(-600 * time.Second), NeedsStopGuard: true, AlgoID: "abc"}

	if got := e.nakedSuspects(now, 30*time.Second); len(got) != 0 {
		t.Fatalf("未成交/挂单中/平仓中/已有OCO 的仓位即便紧急也不该被挑出: %+v", got)
	}
}
