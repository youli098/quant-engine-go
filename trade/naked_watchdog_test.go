package trade

import (
	"testing"
	"time"
)

// TestNakedSuspects_不碰未成交的挂单
//
// 回归 07-31 的实盘事故：限价单一挂出就写 positions 记录，看门狗按 EntryTime
// 数到 15 秒就把还在盘口排队的单撤了（119 张里撤掉 20 张）。
func TestNakedSuspects_不碰未成交的挂单(t *testing.T) {
	now := time.Now()
	e := &Executor{positions: map[string]*Position{}}

	// 挂出去 60 秒还没成交的限价单 —— 交易所上没有仓位，不该被当裸奔
	e.positions["PENDING-USDT-SWAP"] = &Position{
		Symbol:    "PENDING-USDT-SWAP",
		EntryTime: now.Add(-60 * time.Second),
		Filled:    false,
	}

	got := e.nakedSuspects(now, 15*time.Second)
	if len(got) != 0 {
		t.Fatalf("未成交的挂单被误判为裸奔: %+v", got)
	}
}

func TestNakedSuspects_成交后超时才算裸奔(t *testing.T) {
	now := time.Now()
	e := &Executor{positions: map[string]*Position{}}

	// 排了 80 秒才成交，刚成交 3 秒 —— OCO 还在挂，不能平
	e.positions["JUSTFILLED-USDT-SWAP"] = &Position{
		Symbol:    "JUSTFILLED-USDT-SWAP",
		EntryTime: now.Add(-83 * time.Second),
		Filled:    true,
		FilledAt:  now.Add(-3 * time.Second),
	}
	// 成交 40 秒了还没 AlgoID —— 真裸奔，必须平
	e.positions["REALNAKED-USDT-SWAP"] = &Position{
		Symbol:    "REALNAKED-USDT-SWAP",
		EntryTime: now.Add(-45 * time.Second),
		Filled:    true,
		FilledAt:  now.Add(-40 * time.Second),
	}

	got := e.nakedSuspects(now, 15*time.Second)
	if len(got) != 1 {
		t.Fatalf("期望只挑出1个真裸奔，实际 %d 个: %+v", len(got), got)
	}
	if got[0].Symbol != "REALNAKED-USDT-SWAP" {
		t.Fatalf("挑错了对象: %s", got[0].Symbol)
	}
	// age 必须从 FilledAt 起算（40秒），不是 EntryTime（45秒）
	if got[0].Age < 39*time.Second || got[0].Age > 41*time.Second {
		t.Fatalf("裸奔时长应从成交时刻算(~40s)，实际 %v", got[0].Age)
	}
}

func TestNakedSuspects_有OCO或正在平仓的跳过(t *testing.T) {
	now := time.Now()
	e := &Executor{positions: map[string]*Position{}}

	e.positions["HASOCO-USDT-SWAP"] = &Position{
		Symbol: "HASOCO-USDT-SWAP", Filled: true,
		FilledAt: now.Add(-60 * time.Second), AlgoID: "12345",
	}
	e.positions["CLOSING-USDT-SWAP"] = &Position{
		Symbol: "CLOSING-USDT-SWAP", Filled: true,
		FilledAt: now.Add(-60 * time.Second), Closing: true,
	}

	if got := e.nakedSuspects(now, 15*time.Second); len(got) != 0 {
		t.Fatalf("有OCO/正在平仓的仓位不该被挑出: %+v", got)
	}
}

// TestNakedSuspects_重启恢复的老仓位回退EntryTime
//
// SyncFromOKX 恢复的仓位 FilledAt 可能是零值，这时必须回退用 EntryTime，
// 否则 now.Sub(零值) 会是个巨大的值，把它当成裸奔平掉也算歪打正着，
// 但如果反过来跳过它就会漏掉真裸奔。这里锁定回退行为。
func TestNakedSuspects_FilledAt零值回退EntryTime(t *testing.T) {
	now := time.Now()
	e := &Executor{positions: map[string]*Position{}}

	e.positions["RESTORED-USDT-SWAP"] = &Position{
		Symbol:    "RESTORED-USDT-SWAP",
		Filled:    true,
		FilledAt:  time.Time{}, // 零值
		EntryTime: now.Add(-5 * time.Second),
	}

	// EntryTime 只过了 5 秒 < 15 秒阈值 → 不该被挑出
	if got := e.nakedSuspects(now, 15*time.Second); len(got) != 0 {
		t.Fatalf("FilledAt零值应回退EntryTime(5s<15s)，不该判裸奔: %+v", got)
	}

	// 把 EntryTime 推到 30 秒前 → 应该被挑出
	e.positions["RESTORED-USDT-SWAP"].EntryTime = now.Add(-30 * time.Second)
	got := e.nakedSuspects(now, 15*time.Second)
	if len(got) != 1 {
		t.Fatalf("EntryTime 30s > 15s 应判裸奔，实际 %d 个", len(got))
	}
}
