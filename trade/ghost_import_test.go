package trade

import (
	"os"
	"strings"
	"testing"
	"time"
)

// 幽灵仓重建防线（2026-11-20 PROS 实盘事故）。
//
// 事故链：TRAIL 21:09:37 触发平仓 → 市价单成交、本地仓删除 → 21:09:38 SyncFromOKX 读到
// OKX 的滞后持仓快照（仓已平、交易所列表未刷新）→ 走「新持仓导入」分支重建 555 张，
// 并真挂了一笔 OCO（algoId 4116383203137028096），靠两轮查无此仓才清掉，存活 67 秒。
// 根因：recentCloses 只在平仓全流程结束后才写，秒级窗口内过滤形同虚设。
// 修法：登记前移到 Closing=true 同一时刻（noteCloseIntent）。

// TestNoteCloseIntent_BlocksGhostImport 平仓发起即登记 → 同步侧立刻拒绝重建。
func TestNoteCloseIntent_BlocksGhostImport(t *testing.T) {
	e := &Executor{recentCloses: map[string]int64{}}
	if e.ghostImportBlocked("PROS-USDT-SWAP") {
		t.Fatal("未平仓时不得拦导入")
	}
	e.noteCloseIntent("PROS-USDT-SWAP")
	if !e.ghostImportBlocked("PROS-USDT-SWAP") {
		t.Fatal("平仓发起后 5 分钟内必须拦同步重建（否则复现 PROS 幽灵仓）")
	}
	// 别的币不受影响（过滤必须按 symbol 精确）
	if e.ghostImportBlocked("OKTA-USDT-SWAP") {
		t.Fatal("不得波及其他币种")
	}
}

// TestGhostImportBlocked_WindowExpiry 窗口按 5 分钟失效（与旧内联口径一致）。
func TestGhostImportBlocked_WindowExpiry(t *testing.T) {
	e := &Executor{recentCloses: map[string]int64{}}

	e.recentCloses["A"] = time.Now().Add(-ghostImportWindow + 30*time.Second).Unix() // 4.5 分钟前
	if !e.ghostImportBlocked("A") {
		t.Fatal("窗口内应拦")
	}

	e.recentCloses["B"] = time.Now().Add(-ghostImportWindow - 30*time.Second).Unix() // 5.5 分钟前
	if e.ghostImportBlocked("B") {
		t.Fatal("窗口外必须放行，否则引擎重启/手动平仓后 5 分钟外的真实仓永远恢复不了")
	}
}

// TestGhostImportBlocked_EmptyAndNil 空表 / nil executor / 空 symbol 全部安全放行。
func TestGhostImportBlocked_EmptyAndNil(t *testing.T) {
	e := &Executor{}
	if e.ghostImportBlocked("X") {
		t.Fatal("无记录应放行")
	}
	if e.ghostImportBlocked("") {
		t.Fatal("空 symbol 应放行")
	}
	var nilE *Executor
	if nilE.ghostImportBlocked("X") {
		t.Fatal("nil executor 应放行而不是 panic")
	}
	nilE.noteCloseIntent("X") // 不得 panic
}

// TestNoteCloseIntent_NilMapSafe 不经 NewExecutor 构造的实例（含单测/老代码路径）也要能登记。
func TestNoteCloseIntent_NilMapSafe(t *testing.T) {
	e := &Executor{} // recentCloses 未初始化
	e.noteCloseIntent("CAP-USDT-SWAP")
	if !e.ghostImportBlocked("CAP-USDT-SWAP") {
		t.Fatal("nil map 时应自动初始化后登记")
	}
}

// TestCloseIntentWiredAtClosingFlag 契约：两个平仓入口都必须在置 Closing 后立即登记。
//
// 这条断言防的是"函数留着但调用被删"的静默回归 —— 单测 noteCloseIntent 本身通过，
// 而生产路径压根没调它，等于没修（11-07 p分层 TRAIL 就是这么静默失效过一次）。
func TestCloseIntentWiredAtClosingFlag(t *testing.T) {
	src, err := os.ReadFile("executor.go")
	if err != nil {
		t.Fatalf("读 executor.go: %v", err)
	}
	s := string(src)
	const needle = "pos.Closing = true"
	const call = "e.noteCloseIntent(symbol)"

	idx := 0
	n := 0
	for {
		i := strings.Index(s[idx:], needle)
		if i < 0 {
			break
		}
		pos := idx + i
		n++
		// 置位后 300 字符窗口内必须出现登记调用（中间只有 e.mu.Unlock() 与注释）
		end := pos + 300
		if end > len(s) {
			end = len(s)
		}
		if !strings.Contains(s[pos:end], call) {
			t.Fatalf("%q 之后 300 字符内缺少 %s（第 %d 处，偏移 %d）—— 平仓发起未登记 = 幽灵仓防线失效",
				needle, call, n, pos)
		}
		idx = pos + len(needle)
	}
	if n != 2 {
		t.Fatalf("预期 2 处平仓入口（ClosePosition / ClosePositionLimit），实际找到 %d 处；"+
			"若新增入口请同步接线并更新本断言", n)
	}
}