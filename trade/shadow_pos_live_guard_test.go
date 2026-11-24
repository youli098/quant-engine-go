package trade

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// [2026-11-19 P0 实盘幻影仓] 实盘启动时绝不能把 shadow_state 里的影子仓装进 e.shadowPos。
//
// 现场: config observe_only 由 true 改 false 后重启, 日志立刻出现
//   [满仓评估] 仓位满 4/4, 本轮只评估不开仓(B1对齐回放)
//   [监控] SOXS/MINIMAX/UVXY/BOT ... 持仓各 200+ 分钟
// 而 OKX 账户 positions=0 / pending=0 —— 4 个幻影仓把床位占满, 实盘一笔都开不出来;
// 更危险的是监控/超时平仓会拿它们去对交易所发真单。
//
// 根因: shadowAcctLocked() 里的「影子持仓跨重启恢复」块只判 shadowPosRestored,
// 不判 observeOnly。本测试钉死两侧: 实盘不装、观察模式必须照旧装。
func TestShadowPosRestoreOnlyInObserveMode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHADOW_STATE_DIR", dir)

	base := shadowStateJSON{
		StartEquity: 1000, Equity: 1200, Peak: 1300, Closed: 5,
		Positions: []shadowPosJSON{{
			Symbol: "SOXS-USDT-SWAP", Side: "sell", Entry: 55.11, Size: 10, CtVal: 1,
			SL: 61.72, TP: 11.64, Margin: 250, Lev: 4, HoldMin: 360,
			FilledAt: time.Now().Unix(),
		}},
	}
	b, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	path := filepath.Join(dir, "shadow_state.live.json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}

	// ① 实盘模式: 不得装回
	SetObserveOnly(false)
	e := NewExecutor(nil, 4, 0.0005, 12, 72, 360, 360, 1.5)
	e.mu.Lock()
	e.shadowAcctLocked()
	nLive := len(e.shadowPos)
	e.mu.Unlock()
	if nLive != 0 {
		t.Fatalf("实盘模式装回了 %d 个影子仓(应为 0) — 床位会被幻影占满且对交易所发真单", nLive)
	}

	// ② 观察模式: 必须照旧装回(不能把功能改没了)
	SetObserveOnly(true)
	defer SetObserveOnly(true)
	e2 := NewExecutor(nil, 4, 0.0005, 12, 72, 360, 360, 1.5)
	e2.mu.Lock()
	e2.shadowAcctLocked()
	nObs := len(e2.shadowPos)
	e2.mu.Unlock()
	if nObs != 1 {
		t.Fatalf("观察模式应装回 1 个影子仓, 实际 %d — 影子腿跨重启续跑被破坏了", nObs)
	}
	if p := e2.shadowPos["SOXS-USDT-SWAP"]; p == nil || !p.Shadow || p.EntryPrice != 55.11 {
		t.Fatalf("装回的影子仓字段不对: %+v", p)
	}
}