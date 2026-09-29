// trade/ledger_sync.go — [P0 2026-09-29] 真账同步: 把 OKX positions-history(唯一真账)写回 trades.db。
//
// 动机: trades.db 三类失真(09-29 对账 38 条差异实证):
//   ①漏单(写库丢失/崩溃) ②entry_time 记成同步/重启时间 ③pnl 少记手续费/强平罚款。
//   对账(Reconcile)只告警不治病 — 本模块负责治病: 配对后按 OKX 覆盖、漏单补录。
// 口径: 配对规则与 Reconcile 完全一致(symbolEq + 平仓时刻最近邻 MatchTolerance 内),
//   否则"同步修好的"和"对账还在报的"会互相打架。
// 铁律: 只增改、永不删除 — OKX API 偶发缺页不能反向抹掉本地已有的账。
package trade

import (
	"fmt"
	"log"
	"time"
)

// SyncResult 同步结果计数(日志/告警用)
type SyncResult struct {
	Updated int // 配对成功但字段失真 → 按 OKX 覆盖的行数
	Inserted int // OKX 有、DB 无(漏单) → 补录行数
	Matched int // 配对成功总数
}

// SyncTradesFromOKX 把 okxTrades 与 trades.db(平仓时间 >= since)对账并写回真账。
// account 用于补录行的 account 字段('live'/'demo'), 与 InsertTrade 既有约定一致。
func SyncTradesFromOKX(t *TradeDB, okxTrades []OKXPosition, since time.Time,
	opt ReconcileOptions, account string) (SyncResult, error) {
	var res SyncResult
	if t == nil {
		return res, fmt.Errorf("tradeDB nil")
	}
	if opt.MatchTolerance <= 0 {
		opt = DefaultReconcileOptions()
	}
	if account == "" {
		account = "unknown"
	}
	dbTrades, err := t.LoadTradesForReconcile(since)
	if err != nil {
		return res, err
	}

	used := make([]bool, len(dbTrades))
	for i := range okxTrades {
		okx := &okxTrades[i]
		// 与 Reconcile 同口径: 平仓时刻最近邻, 超出 MatchTolerance 视为无配对
		best, bestDt := -1, opt.MatchTolerance
		for j := range dbTrades {
			if used[j] || !symbolEq(dbTrades[j].Symbol, okx.InstID) {
				continue
			}
			if dt := absDur(dbTrades[j].ExitTime.Sub(okx.UTime)); dt <= bestDt {
				best, bestDt = j, dt
			}
		}
		if best < 0 {
			// 漏单补录: 用 OKX 真字段。size=0(OKX 平仓历史无合约张数, 不编造),
			// pnl_pct 由开/平价推(推不出就 0, 不猜)。
			side := "buy"
			if okx.Direction == "short" {
				side = "sell"
			}
			reason := "okx_sync"
			if okx.IsLiquidation() {
				reason = "okx_sync(强平)"
			}
			pct := 0.0
			if okx.OpenPx > 0 {
				pct = (okx.ClosePx - okx.OpenPx) / okx.OpenPx * 100
				if okx.Direction == "short" {
					pct = -pct
				}
			}
			if ierr := t.InsertTrade(okx.InstID, side, okx.OpenPx, okx.ClosePx, 0,
				okx.RealizedPnl, pct, reason, 0, okx.Fee, okx.CTime,
				"okx_sync", account, ""); ierr == nil {
				res.Inserted++
			}
			continue
		}
		used[best] = true
		res.Matched++
		db := &dbTrades[best]
		// 字段失真才动刀(阈值同 Reconcile 判差口径)
		needEntry := absDur(db.EntryTime.Sub(okx.CTime)) > opt.EntrySkewTolerance
		needPnl := abs(db.PnL-okx.RealizedPnl) > opt.PnlTolerance
		if !needEntry && !needPnl {
			continue
		}
		if uerr := t.UpdateTradeTruth(db.ID, okx.CTime, okx.UTime, okx.RealizedPnl, okx.Fee); uerr == nil {
			res.Updated++
		} else {
			log.Printf("[真账同步] 回写失败 id=%d %s: %v", db.ID, okx.InstID, uerr)
		}
	}
	return res, nil
}
