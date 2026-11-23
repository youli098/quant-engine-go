// trade/poshistory_backfill.go — [2026-11-21 P0 记账] PENDING_RECONCILE 补价链路。
//
// 事故: 11-21 三笔平仓（AT 11:31:58 / DATA 12:03:57 / SAPIEN 12:08:05, 合计 +9.17U 毛利）
// 在平仓后 1-2 秒查 OKX fills 全部为空（交易所落库延迟）→ exit_price=0 写 PENDING_RECONCILE。
// 当时唯一的补救是 24h 周期的对账 hook，且 DB 的 exit_time 被写成"上一笔同币平仓时刻"
// （SAPIEN 差 62 分钟）会让配对失败 → 当日统计少算 28%，要等次日才可能修好。
//
// 本文件两条链路, 都以 OKX positions-history（唯一真账）为准:
//
//	① reconcileByPosHistory —— 平仓当场兜底: fills 空 → 立刻查 positions-history 补价
//	② BackfillPendingTrades  —— 定时兜底: 每 10 分钟扫 PENDING 行回填
//
// 锚定口径: openAvgPx ≈ EntryPrice（相对差 ≤1.5%）。不依赖 exit_time —— 它在这个事故里
// 本身就是错的。同币不同仓的开仓价差通常 >3%，1.5% 足以切开。
package trade

import (
	"fmt"
	"math"
	"time"

	"quant-engine/okx"
)

const (
	// posHistEntryTolPct openAvgPx 与 EntryPrice 的相对差上限(%)。
	posHistEntryTolPct = 1.5
	// pendingMatchWindow PENDING 行配对允许的平仓时刻偏差。DB 的 exit_time 可能是
	// "上一笔同币平仓时刻"（11-21 SAPIEN 差 62 分钟），窗口须够宽。
	pendingMatchWindow = 3 * time.Hour
)

// pickPosHistoryMatch 从 positions-history 挑本仓对应的那条（纯函数, 可单测）。
// 过滤: 同合约 + openAvgPx≈EntryPrice + 平仓不早于开仓; 多命中取平仓时刻最近的一条。
func pickPosHistoryMatch(hist []okx.PosHistory, pos *Position) (okx.PosHistory, bool) {
	var best okx.PosHistory
	if pos == nil || pos.Symbol == "" || pos.EntryPrice <= 0 {
		return best, false // 无入场价 = 无法锚定, 绝不猜
	}
	entryMs := int64(0)
	if !pos.EntryTime.IsZero() {
		entryMs = pos.EntryTime.UnixMilli()
	}
	found := false
	for _, h := range hist {
		if h.CloseAvgPx <= 0 || h.OpenAvgPx <= 0 {
			continue
		}
		if h.InstID != "" && h.InstID != pos.Symbol {
			continue
		}
		if math.Abs(h.OpenAvgPx-pos.EntryPrice)/pos.EntryPrice > posHistEntryTolPct/100.0 {
			continue
		}
		if entryMs > 0 && h.UTimeMs < entryMs {
			continue // 平仓早于开仓 = 上一轮的仓, 不能拿
		}
		if !found || h.UTimeMs > best.UTimeMs {
			best, found = h, true
		}
	}
	return best, found
}

// reconcileByPosHistory 平仓当场兜底: fills 未落库时用真账补真实平仓均价。
func (e *Executor) reconcileByPosHistory(pos *Position) (float64, time.Time, bool) {
	if e == nil || e.client == nil || pos == nil {
		return 0, time.Time{}, false
	}
	hist, err := e.client.GetPositionsHistory(pos.Symbol, 20)
	if err != nil {
		logWarn("executor", "[补价] %s positions-history 查询失败: %v", pos.Symbol, err)
		return 0, time.Time{}, false
	}
	h, ok := pickPosHistoryMatch(hist, pos)
	if !ok {
		return 0, time.Time{}, false
	}
	return h.CloseAvgPx, time.UnixMilli(h.UTimeMs), true
}

// PendingTrade trades.db 里待对账的平仓行（只读投影）。
type PendingTrade struct {
	ID         int64
	Symbol     string
	Side       string
	Account    string
	EntryPrice float64
	EntryTime  time.Time
	ExitTime   time.Time
}

// CountPendingTrades 窗口内待对账行数（0 = 不必拉 OKX, 定时任务直接返回）。
func (t *TradeDB) CountPendingTrades(since time.Time) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var n int
	err := t.db.QueryRow(`SELECT COUNT(*) FROM trades
		WHERE close_reason='PENDING_RECONCILE' AND (exit_time IS NULL OR exit_time >= ?)`, since).Scan(&n)
	return n, err
}

// LoadPendingTrades 窗口内的待对账行。
// exit_time 可能是 NULL（InsertTrade 没带 when）→ 必须放行, 否则永远补不到。
func (t *TradeDB) LoadPendingTrades(since time.Time) ([]PendingTrade, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rows, err := t.db.Query(`SELECT id, symbol, COALESCE(side,''), COALESCE(account,''),
		COALESCE(entry_price,0), entry_time, exit_time FROM trades
		WHERE close_reason='PENDING_RECONCILE' AND (exit_time IS NULL OR exit_time >= ?)
		ORDER BY id`, since)
	if err != nil {
		return nil, fmt.Errorf("查询 PENDING 行失败: %w", err)
	}
	defer rows.Close()
	var out []PendingTrade
	for rows.Next() {
		var p PendingTrade
		var entryRaw, exitRaw interface{}
		if err := rows.Scan(&p.ID, &p.Symbol, &p.Side, &p.Account, &p.EntryPrice, &entryRaw, &exitRaw); err != nil {
			return nil, fmt.Errorf("扫描 PENDING 行失败: %w", err)
		}
		p.EntryTime = coerceSQLTime(entryRaw)
		p.ExitTime = coerceSQLTime(exitRaw)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ResolvePending 用真账回填一行。
// WHERE 仍带 close_reason='PENDING_RECONCILE' —— 幂等且不覆盖别人已补好的行。
func (t *TradeDB) ResolvePending(id int64, exitPx, pnl, pnlPct float64, exitTime time.Time, reason string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	res, err := t.db.Exec(`UPDATE trades SET exit_price=?, pnl=?, pnl_pct=?, exit_time=?, close_reason=?
		WHERE id=? AND close_reason='PENDING_RECONCILE'`, exitPx, pnl, pnlPct, exitTime, reason, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("行 %d 已不是 PENDING(可能被其他路径补过)", id)
	}
	return nil
}

// BackfillPendingTrades 用已拉取的 positions-history 回填 PENDING 行（纯逻辑, 可单测）。
// 返回 (回填数, 未匹配数, 明细)。一条 OKX 记录只配一行(used 标记), 防多行抢同一笔。
func BackfillPendingTrades(t *TradeDB, hist []OKXPosition, since time.Time) (fixed, unmatched int, detail []string) {
	if t == nil {
		return 0, 0, nil
	}
	pending, err := t.LoadPendingTrades(since)
	if err != nil {
		return 0, 1, []string{fmt.Sprintf("查询 PENDING 失败: %v", err)}
	}
	if len(pending) == 0 {
		return 0, 0, nil
	}
	used := make([]bool, len(hist))
	for _, r := range pending {
		bestI := -1
		var bestDx time.Duration
		for i := range hist {
			h := &hist[i]
			if used[i] || h.ClosePx <= 0 || h.OpenPx <= 0 || h.InstID != r.Symbol {
				continue
			}
			if r.EntryPrice <= 0 || math.Abs(h.OpenPx-r.EntryPrice)/r.EntryPrice > posHistEntryTolPct/100.0 {
				continue
			}
			if !r.EntryTime.IsZero() && h.UTime.Before(r.EntryTime) {
				continue
			}
			// [2026-11-23 P0] exit_time 非法(占位行误写成同币「上一笔」的平仓时刻, 早于本次开仓)
			//   时不能再用时间窗匹配 —— 否则交易所真账永远差几小时、每次判"未匹配"。
			//   实测 UVXY id=1259: exit_time 18:48 / 真账 22:02。此时退化为
			//   「开仓之后最近的一笔平仓」(dx = 距开仓时长, 越小越优先)。
			timeValid := !r.ExitTime.IsZero() && (r.EntryTime.IsZero() || r.ExitTime.After(r.EntryTime))
			var dx time.Duration
			if timeValid {
				dx = h.UTime.Sub(r.ExitTime)
				if dx < 0 {
					dx = -dx
				}
				if dx > pendingMatchWindow {
					continue
				}
			} else {
				dx = h.UTime.Sub(r.EntryTime)
			}
			if bestI < 0 || dx < bestDx {
				bestI, bestDx = i, dx
			}
		}
		if bestI < 0 {
			unmatched++
			continue
		}
		h := hist[bestI]
		used[bestI] = true
		pct := 0.0
		if h.OpenPx > 0 {
			pct = (h.ClosePx - h.OpenPx) / h.OpenPx * 100
			if h.Direction == "short" {
				pct = -pct
			}
		}
		reason := "backfill(pos-history)"
		if h.IsLiquidation() {
			reason = "backfill(强平)"
		}
		if err := t.ResolvePending(r.ID, h.ClosePx, h.RealizedPnl, pct, h.UTime, reason); err != nil {
			detail = append(detail, fmt.Sprintf("id=%d %s 回填失败: %v", r.ID, r.Symbol, err))
			continue
		}
		fixed++
		detail = append(detail, fmt.Sprintf("id=%d %s 入%.8g 出%.8g 净%+.4fU 平仓%s",
			r.ID, r.Symbol, r.EntryPrice, h.ClosePx, h.RealizedPnl, h.UTime.Format("01-02 15:04:05")))
	}
	return fixed, unmatched, detail
}

// coerceSQLTime 把 sqlite 驱动返回的时间列转成 time.Time（NULL/异常 → 零值）。
func coerceSQLTime(v interface{}) time.Time {
	switch x := v.(type) {
	case time.Time:
		return x
	case string:
		for _, layout := range []string{
			"2006-01-02 15:04:05.999999999-07:00",
			"2006-01-02 15:04:05.999999999 -0700 MST",
			"2006-01-02 15:04:05",
			time.RFC3339Nano,
		} {
			if t, err := time.Parse(layout, x); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

// ResolveSupersededPending [2026-11-23 P0] 真账补录时把同笔 PENDING 占位行"就地升级", 不再新插一行。
//
// 病根: ledger_sync 的漏单补录用 UNIQUE(symbol,entry_time,exit_time,account) 指纹去重,
// 而占位行的 exit_time 是错的(上一笔时刻) → 指纹不同 → 新插一行真账,
// 于是同一笔留下「占位 0% + 真账」两行(实测 2026-11-23 UVXY id=1259 + id=1261):
// 笔数虚高 1 行、统计里永久挂一个 0%。
//
// 匹配口径: 同合约 + 开仓价 ±1.5%(与补价同一容差) + 仍是 PENDING。命中则用真账字段覆盖它。
func (t *TradeDB) ResolveSupersededPending(symbol string, entryPx float64, exitPx, pnl, pnlPct float64,
	exitTime time.Time, reason string) (bool, error) {
	if t == nil || entryPx <= 0 {
		return false, nil
	}
	lo, hi := entryPx*0.985, entryPx*1.015
	t.mu.Lock()
	var id int64
	err := t.db.QueryRow(`SELECT id FROM trades
		WHERE close_reason='PENDING_RECONCILE' AND symbol=? AND entry_price BETWEEN ? AND ?
		ORDER BY id LIMIT 1`, symbol, lo, hi).Scan(&id)
	t.mu.Unlock()
	if err != nil {
		return false, nil // sql.ErrNoRows = 没有占位行, 走正常补录
	}
	if e := t.ResolvePending(id, exitPx, pnl, pnlPct, exitTime, reason); e != nil {
		return false, e
	}
	return true, nil
}
