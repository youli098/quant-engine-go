package trade

import (
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// TradeDB 交易记录数据库
type TradeDB struct {
	mu sync.Mutex
	db *sql.DB
}

// NewTradeDB 创建交易数据库
func NewTradeDB(dbPath string) (*TradeDB, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	// 启用WAL模式+设置性能参数
	db.Exec("PRAGMA journal_mode=WAL")
	db.Exec("PRAGMA synchronous=NORMAL")
	db.Exec("PRAGMA cache_size=1000")
	// 创建表
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS trades (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			symbol TEXT NOT NULL,
			side TEXT NOT NULL,
			entry_price REAL,
			exit_price REAL,
			size REAL,
			pnl REAL,
			pnl_pct REAL,
			close_reason TEXT,
			entry_time DATETIME,
			exit_time DATETIME,
			leverage INTEGER,
			fee REAL,
			version TEXT DEFAULT 'unknown',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		return nil, err
	}
	// [2026-08-14 版本标识] 老库无 version 字段时补列(ALTER TABLE 兼容已有数据)
	// [2026-08-29 F-09 Fix] SQLite不支持ALTER TABLE ADD COLUMN IF NOT EXISTS，
	// 用 pragma_table_info 前置检查，避免"duplicate column name"崩溃
	var colCount int
	err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('trades') WHERE name='version'`).Scan(&colCount)
	if err != nil {
		return nil, err
	}
	if colCount == 0 {
		if _, err := db.Exec(`ALTER TABLE trades ADD COLUMN version TEXT DEFAULT 'unknown'`); err != nil {
			return nil, err
		}
	}
	// [2026-09-04 account标记] 老库补列: 区分模拟盘/实盘成交。当日引擎在两盘间漂移导致混记,
	// 实盘真实亏损 -3.79 被 db 混记成 -2.67(含模拟盘与漏记)。历史行默认 'unknown',
	// 新写入由 Executor 按下单客户端当前账户(demo/live)实时标记。
	var acctCount int
	err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('trades') WHERE name='account'`).Scan(&acctCount)
	if err != nil {
		return nil, err
	}
	if acctCount == 0 {
		if _, err := db.Exec(`ALTER TABLE trades ADD COLUMN account TEXT DEFAULT 'unknown'`); err != nil {
			return nil, err
		}
	}
	return &TradeDB{db: db}, nil
}

// InsertTrade 插入交易记录 (account: "demo"=模拟盘 / "live"=实盘, 空串按 unknown 落库)
func (t *TradeDB) InsertTrade(symbol, side string, entryPrice, exitPrice, size, pnl, pnlPct float64, closeReason string, leverage int, fee float64, entryTime time.Time, version string, account string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if version == "" {
		version = "unknown"
	}
	if account == "" {
		account = "unknown"
	}
	_, err := t.db.Exec(`
		INSERT INTO trades (symbol, side, entry_price, exit_price, size, pnl, pnl_pct, close_reason, entry_time, exit_time, leverage, fee, version, account)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, symbol, side, entryPrice, exitPrice, size, pnl, pnlPct, closeReason,
		entryTime, time.Now(), leverage, fee, version, account)
	if err != nil {
		log.Printf("[DB] 插入交易记录失败: %v", err)
	}
	return err
}

// GetTradeStats 获取交易统计
func (t *TradeDB) GetTradeStats() (total int, wins int, losses int, totalPnl float64, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	row := t.db.QueryRow(`SELECT COUNT(*), SUM(CASE WHEN pnl > 0 THEN 1 ELSE 0 END), SUM(CASE WHEN pnl <= 0 THEN 1 ELSE 0 END), COALESCE(SUM(pnl), 0) FROM trades WHERE exit_price > 0`)
	err = row.Scan(&total, &wins, &losses, &totalPnl)
	return
}

// GetRecentTrades 获取最近交易
func (t *TradeDB) GetRecentTrades(limit int) ([]map[string]interface{}, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rows, err := t.db.Query(`SELECT symbol, side, entry_price, exit_price, pnl, pnl_pct, close_reason, exit_time FROM trades WHERE exit_price > 0 ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var trades []map[string]interface{}
	for rows.Next() {
		var sym, side, reason string
		var entry, exit, pnl, pnlPct float64
		var exitTime time.Time
		if err := rows.Scan(&sym, &side, &entry, &exit, &pnl, &pnlPct, &reason, &exitTime); err != nil {
			continue
		}
		trades = append(trades, map[string]interface{}{
			"symbol": sym, "side": side, "entry_price": entry,
			"exit_price": exit, "pnl": fmt.Sprintf("%.4f", pnl),
			"pnl_pct": fmt.Sprintf("%.2f", pnlPct), "close_reason": reason,
			"exit_time": exitTime.Format("2006-01-02 15:04:05"),
		})
	}
	return trades, nil
}

// GetAdvancedStats 获取高级交易分析
func (t *TradeDB) GetAdvancedStats() (map[string]interface{}, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	result := map[string]interface{}{}

	// 基础统计
	row := t.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN pnl > 0 THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN pnl <= 0 THEN 1 ELSE 0 END),0), COALESCE(SUM(pnl), 0), COALESCE(AVG(pnl), 0), COALESCE(MAX(pnl), 0), COALESCE(MIN(pnl), 0) FROM trades WHERE exit_price > 0`)
	var total, wins, losses int
	var totalPnl, avgPnl, maxPnl, minPnl float64
	if err := row.Scan(&total, &wins, &losses, &totalPnl, &avgPnl, &maxPnl, &minPnl); err != nil {
		return nil, err
	}
	wr := 0.0
	if total > 0 {
		wr = float64(wins) / float64(total) * 100
	}
	result["total"] = total
	result["wins"] = wins
	result["losses"] = losses
	result["total_pnl"] = totalPnl
	result["avg_pnl"] = avgPnl
	result["max_pnl"] = maxPnl
	result["min_pnl"] = minPnl
	result["win_rate"] = wr

	// 盈亏比
	row2 := t.db.QueryRow(`SELECT COALESCE(AVG(CASE WHEN pnl > 0 THEN pnl END), 0), COALESCE(AVG(CASE WHEN pnl <= 0 THEN pnl END), 0) FROM trades WHERE exit_price > 0`)
	var avgWin, avgLoss float64
	row2.Scan(&avgWin, &avgLoss)
	if avgLoss != 0 {
		result["profit_factor"] = avgWin / -avgLoss
	} else {
		result["profit_factor"] = 0.0
	}

	// 按平仓原因统计
	reasonRows, _ := t.db.Query(`SELECT close_reason, COUNT(*), COALESCE(SUM(pnl),0), COALESCE(AVG(pnl),0) FROM trades WHERE exit_price > 0 GROUP BY close_reason ORDER BY SUM(pnl) DESC`)
	if reasonRows != nil {
		defer reasonRows.Close()
		var reasons []map[string]interface{}
		for reasonRows.Next() {
			var reason string
			var cnt int
			var sumPnl, avgP float64
			reasonRows.Scan(&reason, &cnt, &sumPnl, &avgP)
			reasons = append(reasons, map[string]interface{}{
				"reason": reason, "count": cnt,
				"total_pnl": sumPnl, "avg_pnl": avgP,
			})
		}
		result["by_reason"] = reasons
	}

	// 按方向统计
	sideRows, _ := t.db.Query(`SELECT side, COUNT(*), COALESCE(SUM(pnl),0), COALESCE(AVG(pnl),0) FROM trades WHERE exit_price > 0 GROUP BY side`)
	if sideRows != nil {
		defer sideRows.Close()
		sides := map[string]interface{}{}
		for sideRows.Next() {
			var side string
			var cnt int
			var sumPnl, avgP float64
			sideRows.Scan(&side, &cnt, &sumPnl, &avgP)
			sides[side] = map[string]interface{}{
				"count": cnt, "total_pnl": sumPnl, "avg_pnl": avgP,
			}
		}
		result["by_side"] = sides
	}

	// 按币种统计 TOP10
	symRows, _ := t.db.Query(`SELECT symbol, COUNT(*), COALESCE(SUM(pnl),0) FROM trades WHERE exit_price > 0 GROUP BY symbol ORDER BY SUM(pnl) DESC LIMIT 10`)
	if symRows != nil {
		defer symRows.Close()
		var symbols []map[string]interface{}
		for symRows.Next() {
			var sym string
			var cnt int
			var sumPnl float64
			symRows.Scan(&sym, &cnt, &sumPnl)
			symbols = append(symbols, map[string]interface{}{
				"symbol": sym, "count": cnt, "total_pnl": sumPnl,
			})
		}
		result["by_symbol"] = symbols
	}

	// 累计收益曲线（按时间）
	curveRows, _ := t.db.Query(`SELECT exit_time, pnl FROM trades WHERE exit_price > 0 ORDER BY id ASC`)
	if curveRows != nil {
		defer curveRows.Close()
		cumPnl := 0.0
		var curve []map[string]interface{}
		for curveRows.Next() {
			var exitTime time.Time
			var pnl float64
			curveRows.Scan(&exitTime, &pnl)
			cumPnl += pnl
			curve = append(curve, map[string]interface{}{
				"time": exitTime.Format("01-02 15:04"), "pnl": pnl, "cum_pnl": cumPnl,
			})
		}
		result["equity_curve"] = curve
	}

	// 最大连续亏损
	rows3, _ := t.db.Query(`SELECT pnl FROM trades WHERE exit_price > 0 ORDER BY id ASC`)
	if rows3 != nil {
		defer rows3.Close()
		maxStreak := 0
		curStreak := 0
		for rows3.Next() {
			var pnl float64
			rows3.Scan(&pnl)
			if pnl <= 0 {
				curStreak++
				if curStreak > maxStreak {
					maxStreak = curStreak
				}
			} else {
				curStreak = 0
			}
		}
		result["max_losing_streak"] = maxStreak
	}

	return result, nil
}

// Close 关闭数据库
func (t *TradeDB) Close() {
	t.db.Close()
}
