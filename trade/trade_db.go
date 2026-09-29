package trade

import (
	"database/sql"
	"fmt"
	"log"
	"math"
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
			cfg_hash TEXT DEFAULT '',
			is_system INTEGER DEFAULT 1,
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
	// [2026-09-14 配置指纹] 老库补列。
	// 动机: version 只等于 git describe(纯代码版本), 而本项目"模型/阈值运行时读, 换模型只需重启",
	//   所以换 model_v6.json / 改 thresholds_go.json / 改 config.json 的 risk 段都**不产生新版本号**。
	//   实测: 82 个 version 值里只有 21 个含 live 交易、只有 2 个 live>=20 笔,
	//   且 v1.63.3-109-g516c28e 跨 09-13~09-14 把多种口径混在一组("拉最后一个版本号看PF"不可行)。
	//   => 加 cfg_hash = sha256(model + thresholds + risk段)[:12], 分析一律 GROUP BY version, cfg_hash。
	var cfgCount int
	err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('trades') WHERE name='cfg_hash'`).Scan(&cfgCount)
	if err != nil {
		return nil, err
	}
	if cfgCount == 0 {
		if _, err := db.Exec(`ALTER TABLE trades ADD COLUMN cfg_hash TEXT DEFAULT ''`); err != nil {
			return nil, err
		}
	}
	// [2026-09-21 is_system 补列] InsertTrade 写 is_system(1=引擎自动成交)但建表/迁移漏了该列,
	//   新库(test TempDir/换机部署)插入会静默失败("no column named is_system") —
	//   生产库已手工补列故未暴露。老库迁移同款套路; 语义: 1=引擎写入(现状唯一取值), 预留 0=人工/导入。
	var sysCount int
	err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('trades') WHERE name='is_system'`).Scan(&sysCount)
	if err != nil {
		return nil, err
	}
	if sysCount == 0 {
		if _, err := db.Exec(`ALTER TABLE trades ADD COLUMN is_system INTEGER DEFAULT 1`); err != nil {
			return nil, err
		}
	}
	return &TradeDB{db: db}, nil
}

// InsertTrade 插入交易记录 (account: "demo"=模拟盘 / "live"=实盘, 空串按 unknown 落库)
// cfgHash: 配置指纹(模型+阈值+risk段), 空串按空落库(老调用方兼容)
func (t *TradeDB) InsertTrade(symbol, side string, entryPrice, exitPrice, size, pnl, pnlPct float64, closeReason string, leverage int, fee float64, entryTime time.Time, version string, account string, cfgHash string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if version == "" {
		version = "unknown"
	}
	if account == "" {
		account = "unknown"
	}
	// [2026-09-25 3-7] created_at 显式写本地时间。
	//   原来走 SQLite 的 DEFAULT CURRENT_TIMESTAMP —— 那是 UTC，而 entry_time /
	//   exit_time 传的是本地时间(+0800)。同一行两个时刻差 8 小时，做时间对齐分析
	//   时必踩（实测教训：按 created_at 分组算日内盈亏，凌晨的仓全跑到前一天下午）。
	//   现在同一行的三个时间列全部 +0800。历史行的 created_at 仍是 UTC ——
	//   只有本版本(v2.1.13)之后的新行是本地时间，分析老数据时注意。
	_, err := t.db.Exec(`
		INSERT INTO trades (symbol, side, entry_price, exit_price, size, pnl, pnl_pct, close_reason, entry_time, exit_time, leverage, fee, version, account, is_system, cfg_hash, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, symbol, side, entryPrice, exitPrice, size, pnl, pnlPct, closeReason,
		entryTime, time.Now(), leverage, fee, version, account, 1, cfgHash, time.Now())
	if err != nil {
		// [吞错清理] ①错误日志补上下文: symbol/side/close_reason/account
		log.Printf("[DB] 插入交易记录失败 %s %s reason=%s account=%s entry=%s: %v", symbol, side, closeReason, account, entryTime.Format("2006-01-02 15:04:05"), err)
	}
	return err
}

// statsFilter WHERE 片段 + 绑定参数: exit_price>0 为历史有效成交; account 空串=不过滤(兼容旧调用).
// [2026-09-16] 原实现无 account 过滤 → demo/live/unknown 混算, 「实盘 PF」不可信。
// [审计#6] account 改 ? 占位参数化, 杜绝 SQL 注入(原字符串拼接可被 "x' OR '1'='1" 绕过)。
func statsFilter(account string) (where string, args []interface{}) {
	if account == "" {
		return " WHERE exit_price > 0", nil
	}
	return " WHERE exit_price > 0 AND account = ?", []interface{}{account}
}

// GetTradeStats 获取交易统计. account: "live"/"demo"/""(全部, 仅内部诊断用)
func (t *TradeDB) GetTradeStats(account string) (total int, wins int, losses int, totalPnl float64, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	where, args := statsFilter(account)
	// COALESCE: 过滤无命中时 SUM 为 NULL, Scan 进 int 会报错(参数化注入串正是 0 命中场景)
	q := `SELECT COUNT(*), COALESCE(SUM(CASE WHEN pnl > 0 THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN pnl <= 0 THEN 1 ELSE 0 END),0), COALESCE(SUM(pnl), 0) FROM trades` + where
	row := t.db.QueryRow(q, args...)
	err = row.Scan(&total, &wins, &losses, &totalPnl)
	return
}

// GetRecentTrades 获取最近交易 (account 空串=全部)
func (t *TradeDB) GetRecentTrades(limit int, account string) ([]map[string]interface{}, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	where, args := statsFilter(account)
	q := `SELECT symbol, side, entry_price, exit_price, pnl, pnl_pct, close_reason, exit_time, account, version FROM trades` +
		where + ` ORDER BY id DESC LIMIT ?`
	rows, err := t.db.Query(q, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var trades []map[string]interface{}
	for rows.Next() {
		var sym, side, reason, acct, ver string
		var entry, exit, pnl, pnlPct float64
		var exitTime time.Time
		if err := rows.Scan(&sym, &side, &entry, &exit, &pnl, &pnlPct, &reason, &exitTime, &acct, &ver); err != nil {
			continue
		}
		trades = append(trades, map[string]interface{}{
			"symbol": sym, "side": side, "entry_price": entry,
			"exit_price": exit, "pnl": fmt.Sprintf("%.4f", pnl),
			"pnl_pct": fmt.Sprintf("%.2f", pnlPct), "close_reason": reason,
			"exit_time": exitTime.Format("2006-01-02 15:04:05"),
			"account":   acct, "version": ver,
		})
	}
	return trades, nil
}

// GetAdvancedStats 获取高级交易分析. account: "live"/"demo"/""(全部)
// [2026-09-16] 两处修正:
//  1. 全部查询加 account 过滤 — 原实现 demo+live+unknown 混算
//  2. profit_factor 改为标准定义 SUM(pnl>0)/-SUM(pnl<=0);
//     原 avgWin/-avgLoss 是盈亏比(payoff ratio), WR>50% 时系统性低估 PF
func (t *TradeDB) GetAdvancedStats(account string) (map[string]interface{}, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	result := map[string]interface{}{}
	filt, args := statsFilter(account)
	result["account_filter"] = account

	// 基础统计
	row := t.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN pnl > 0 THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN pnl <= 0 THEN 1 ELSE 0 END),0), COALESCE(SUM(pnl), 0), COALESCE(AVG(pnl), 0), COALESCE(MAX(pnl), 0), COALESCE(MIN(pnl), 0) FROM trades`+filt, args...)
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

	// 标准 PF = 总盈利 / 总亏损绝对值; 同时保留盈亏比(payoff)供对照
	row2 := t.db.QueryRow(`SELECT COALESCE(SUM(CASE WHEN pnl > 0 THEN pnl ELSE 0 END), 0), COALESCE(SUM(CASE WHEN pnl < 0 THEN pnl ELSE 0 END), 0), COALESCE(AVG(CASE WHEN pnl > 0 THEN pnl END), 0), COALESCE(AVG(CASE WHEN pnl <= 0 THEN pnl END), 0) FROM trades`+filt, args...)
	var sumWin, sumLoss, avgWin, avgLoss float64
	// [审计#18] 原 row2.Scan 未检查 err, 失败会静默落入 0 值分支
	if err := row2.Scan(&sumWin, &sumLoss, &avgWin, &avgLoss); err != nil {
		return nil, err
	}
	if sumLoss < 0 {
		result["profit_factor"] = sumWin / -sumLoss
	} else if sumWin > 0 {
		result["profit_factor"] = math.Inf(1)
	} else {
		result["profit_factor"] = 0.0
	}
	if avgLoss != 0 {
		result["payoff_ratio"] = avgWin / -avgLoss
	} else {
		result["payoff_ratio"] = 0.0
	}

	// 按平仓原因统计
	reasonRows, qErr := t.db.Query(`SELECT close_reason, COUNT(*), COALESCE(SUM(pnl),0), COALESCE(AVG(pnl),0) FROM trades`+filt+` GROUP BY close_reason ORDER BY SUM(pnl) DESC`, args...)
	if qErr != nil {
		// [吞错清理] 统计查询失败此前被静默丢弃(该节统计缺失无痕迹), 补上下文(操作名/账户)
		logWarn("trade_db", "[DB] %s 查询失败(account=%q): %v", "按平仓原因统计", account, qErr)
	}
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
	sideRows, qErr := t.db.Query(`SELECT side, COUNT(*), COALESCE(SUM(pnl),0), COALESCE(AVG(pnl),0) FROM trades`+filt+` GROUP BY side`, args...)
	if qErr != nil {
		// [吞错清理] 统计查询失败此前被静默丢弃(该节统计缺失无痕迹), 补上下文(操作名/账户)
		logWarn("trade_db", "[DB] %s 查询失败(account=%q): %v", "按方向统计", account, qErr)
	}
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
	symRows, qErr := t.db.Query(`SELECT symbol, COUNT(*), COALESCE(SUM(pnl),0) FROM trades`+filt+` GROUP BY symbol ORDER BY SUM(pnl) DESC LIMIT 10`, args...)
	if qErr != nil {
		// [吞错清理] 统计查询失败此前被静默丢弃(该节统计缺失无痕迹), 补上下文(操作名/账户)
		logWarn("trade_db", "[DB] %s 查询失败(account=%q): %v", "按币种TOP10", account, qErr)
	}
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
	curveRows, qErr := t.db.Query(`SELECT exit_time, pnl FROM trades`+filt+` ORDER BY id ASC`, args...)
	if qErr != nil {
		// [吞错清理] 统计查询失败此前被静默丢弃(该节统计缺失无痕迹), 补上下文(操作名/账户)
		logWarn("trade_db", "[DB] %s 查询失败(account=%q): %v", "累计收益曲线", account, qErr)
	}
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
	rows3, qErr := t.db.Query(`SELECT pnl FROM trades`+filt+` ORDER BY id ASC`, args...)
	if qErr != nil {
		// [吞错清理] 统计查询失败此前被静默丢弃(该节统计缺失无痕迹), 补上下文(操作名/账户)
		logWarn("trade_db", "[DB] %s 查询失败(account=%q): %v", "最大连亏损", account, qErr)
	}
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
