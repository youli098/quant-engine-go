package trade

import (
	"strings"
	"testing"
	"time"

	"quant-engine/signal"
)

// TestPosSyncUnknown_RejectOpen 同步未知期必须 fail-closed 拒开(防超配额/重复)。
//
//	事故(2026-10-22): 06:52:11 重启 → GetPositions 20s 超时(06:53:06 强制放行开仓闸)
//	→ 本地 e.positions 空表 → LongCount=0 让 risk.max_long_pos=2 形同虚设
//	→ 06:53:22 MAGIC 第三个多单开出(名义$639) → 06:53:26 同步才发现已有 SOPH/GRVT 两仓。
//	旧实现只查"同币是否已有仓"(a114449 的 EWZ 二仓修法), 挡不住配额失效的多开。
func TestPosSyncUnknown_RejectOpen(t *testing.T) {
	mk := func() *Executor {
		return &Executor{
			positions: map[string]*Position{},
			cooldowns: map[string]time.Time{},
			blacklist: map[string]time.Time{},
			maxPos:    4,
		}
	}
	sig := &signal.Signal{Symbol: "MAGIC-USDT-SWAP", Direction: "buy", SLPct: 5.6, TPPct: 8.4}

	// ① 未知窗口内: 必须拒开, 且错误语义明确, 早退仍回填意图值
	e := mk()
	e.SetPosSyncUnknown(true)
	out, err := e.OpenPosition(sig, 7, 6654, 5.6, 8.4, 100, 0)
	if err == nil {
		t.Fatal("同步未知期必须拒开, 实际放行")
	}
	if !strings.Contains(err.Error(), "同步未知期") {
		t.Fatalf("错误必须是同步未知期语义(排障依赖它), 实际: %v", err)
	}
	if out.Size != 6654 || out.Leverage != 7 || out.SLPct != 5.6 {
		t.Fatalf("早退必须回填意图值 {6654 7 5.6}, 实际 %+v", out)
	}
	// ② 关窗后: 不得再报同步未知期(用满仓早退证明已走过该检查; 不触发网络调用)
	e.SetPosSyncUnknown(false)
	e.maxPos = 1
	e.positions["OCCUPY-USDT-SWAP"] = &Position{Symbol: "OCCUPY-USDT-SWAP", Filled: true}
	_, err2 := e.OpenPosition(sig, 7, 6654, 5.6, 8.4, 100, 0)
	if err2 == nil {
		t.Fatal("满仓状态应早退报错")
	}
	if strings.Contains(err2.Error(), "同步未知期") {
		t.Fatalf("关窗后仍报同步未知期 = 永久拒开风险: %v", err2)
	}
	if !strings.Contains(err2.Error(), "满") {
		t.Fatalf("关窗后应走到正常满仓检查, 实际: %v", err2)
	}
}

// TestPosSyncUnknown_CounterAndReset 窗口计时/计数状态机: 重复置 true 不重置起点, 关窗清零。
func TestPosSyncUnknown_CounterAndReset(t *testing.T) {
	e := &Executor{}
	e.SetPosSyncUnknown(true)
	at1 := _posSyncUnknownAt
	if at1 == 0 {
		t.Fatal("置 true 必须记录窗口起点")
	}
	time.Sleep(2 * time.Millisecond)
	e.SetPosSyncUnknown(true) // 重复置位不应刷新起点(否则时长永远算不准)
	if _posSyncUnknownAt != at1 {
		t.Fatal("重复 SetPosSyncUnknown(true) 不应重置窗口起点")
	}
	e.SetPosSyncUnknown(false)
	if _posSyncUnknownAt != 0 {
		t.Fatal("关窗必须清零起点")
	}
}