// trade/ledger_sync.go — [P0 2026-09-29] 真账同步: 把 OKX positions-history(唯一真账)写回 trades.db。
//
// 动机: trades.db 三类失真(09-29 对账 38 条差异实证):
//   ①漏单(写库丢失/崩溃) ②entry_time 记成同步/重启时间 ③pnl 少记手续费/强平罚款。
//   对账(Reconcile)只告警不治病 — 本模块负责治病: 配对后按 OKX 覆盖、漏单补录。
// 口径: 配对规则与 Reconcile 完全一致 —— 直接共用 matchOKXDB(同合约 + 平仓时刻容差内,
//   [P2 贪心配对防错配] 先价格/盈亏指纹、后时间最近), 否则"同步修好的"和"对账还在报的"会互相打架。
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
	Inserted int // OKX 有、DB 无(漏单) → 实际补录行数(唯一指纹重复被忽略不计)
	Matched int // 配对成功总数
}

// SyncTradesFromOKX 把 okxTrades 与 trades.db(平仓时间 >= since)对账并写回真账。
// account 用于补录行的 account 字段('live'/'demo'), 与 InsertTrade 既有约定一致;
// [P1-6] 配对查询同按账户隔离(WHERE account=?), 防 live 的 OKX 台账配到 demo/unknown 的 DB 行。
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
	dbTrades, err := t.LoadTradesForReconcile(since, account)
	if err != nil {
		return res, err
	}

	// [P2 贪心配对防错配] 与 Reconcile 共用配对器, 口径不可能漂移
	matched := matchOKXDB(okxTrades, dbTrades, opt)
	for i := range okxTrades {
		okx := &okxTrades[i]
		best, ok := matched[i]
		if !ok {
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
			// [P0-2 重复行风暴] exit_time 显式传 okx.UTime(真平仓时刻)。原来不传 →
			// InsertTrade 落"插入时刻", UNIQUE(symbol,entry_time,exit_time,account) 指纹每轮漂移,
			// 同一笔被反复补录(实测 832 行只剩 100 笔)。现指纹稳定 + INSERT OR IGNORE, 重跑幂等。
			// [P2 补录行 provenance 补全] 出身字段全部写死, 不留"像引擎写的"假象:
			//   version/cfg_hash='okx_sync'(不占空串"未知"桶), is_system=0(导入, 非引擎自动成交),
			//   fee=USDT 金额([P1-6] 不是费率), pnl_pct 与 pnl/价格同源同步。
			// [2026-11-23 P0] 先看有没有同笔的 PENDING 占位行: 有就"就地升级"成真账,
			//   否则同币同开仓价会留下「占位 0% + 真账」两行(UVXY id=1259/1261 实测)。
			if fixed, e := t.ResolveSupersededPending(okx.InstID, okx.OpenPx,
				okx.ClosePx, okx.RealizedPnl, pct, okx.UTime, reason); e == nil && fixed {
				log.Printf("[真账同步] 占位行已被真账取代 %s 入%.8g (不新插, 防重复行)", okx.InstID, okx.OpenPx)
				res.Inserted++
				continue
			}
			n, ierr := t.insertRecord(tradeRecord{
				Symbol: okx.InstID, Side: side,
				EntryPrice: okx.OpenPx, ExitPrice: okx.ClosePx,
				Size: 0, PnL: okx.RealizedPnl, PnlPct: pct,
				CloseReason: reason, Leverage: 0,
				FeeAmount: okx.Fee, FeeRate: nil,
				EntryTime: okx.CTime, ExitTime: okx.UTime,
				Version: "okx_sync", Account: account, CfgHash: "okx_sync", IsSystem: 0,
			})
			if ierr != nil {
				log.Printf("[真账同步] 补录失败 %s: %v", okx.InstID, ierr)
				continue
			}
			if n > 0 {
				res.Inserted++
			} else {
				// 指纹命中已有行(重跑幂等) — 留痕, 便于观察去重生效
				log.Printf("[真账同步] 补录跳过(唯一指纹已有行): %s entry=%s exit=%s", okx.InstID, okx.CTime.Format("2006-01-02 15:04:05"), okx.UTime.Format("2006-01-02 15:04:05"))
			}
			continue
		}
		res.Matched++
		db := &dbTrades[best]
		// 字段失真才动刀(阈值同 Reconcile 判差口径)
		needEntry := absDur(db.EntryTime.Sub(okx.CTime)) > opt.EntrySkewTolerance
		needPnl := abs(db.PnL-okx.RealizedPnl) > opt.PnlTolerance
		// [P1-7] 价格失真同样要修: PENDING 行/错价行配对后假价会漏进统计(exit_price>0 才算)
		needExitPx := okx.ClosePx > 0 && !pxMatch(db.ExitPrice, okx.ClosePx)
		if !needEntry && !needPnl && !needExitPx {
			continue
		}
		exitPx := okx.ClosePx
		if exitPx <= 0 {
			exitPx = db.ExitPrice // OKX 没给价 → 保留原价, 不抹 0
		}
		// [P2] pnl_pct 同步: 有开/平价就重推(与补录行同公式), 推不出保留原值, 不瞎写 0
		pct := db.PnlPct
		if okx.OpenPx > 0 {
			pct = (okx.ClosePx - okx.OpenPx) / okx.OpenPx * 100
			if okx.Direction == "short" {
				pct = -pct
			}
		}
		if uerr := t.UpdateTradeTruth(db.ID, okx.CTime, okx.UTime, okx.RealizedPnl, okx.Fee, exitPx, pct); uerr == nil {
			res.Updated++
		} else {
			log.Printf("[真账同步] 回写失败 id=%d %s: %v", db.ID, okx.InstID, uerr)
		}
	}
	return res, nil
}
