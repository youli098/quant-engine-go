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
	// path 建库时的 db 文件路径(原样)。[P0-B1] risk_state.json 等伴生文件必须
	// 与 trades.db 同目录, 由它推导绝对路径, 防相对路径随进程 CWD 漂移。
	path string
}

// Path 建库路径(伴生文件定位用)。
func (t *TradeDB) Path() string {
	if t == nil {
		return ""
	}
	return t.path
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
	// [2026-09-30 P0-2 重复行风暴] 表级 UNIQUE 交易指纹(symbol, entry_time, exit_time, account):
	// 同一笔成交在同账户下只允许一行。配合 INSERT OR IGNORE, 重复插入静默跳过 ——
	// 此前补录行 exit_time 一律写"插入时刻", 指纹每轮同步都漂移 → 同一笔被反复补录(实测 832 行只剩 100 笔)。
	// 老库走下方 CREATE UNIQUE INDEX 迁移(ALTER TABLE 加不了 UNIQUE 约束)。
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
			fee_rate REAL,
			version TEXT DEFAULT 'unknown',
			cfg_hash TEXT DEFAULT '',
			account TEXT DEFAULT 'unknown',
			is_system INTEGER DEFAULT 1,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (symbol, entry_time, exit_time, account)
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
	// [2026-09-30 P1-6 fee 量纲] 老库补 fee_rate 列。
	// 动机: fee 一列被写进两种量纲 —— 引擎路径落 config 费率(0.0004), 真账同步落 OKX USDT 金额(-0.05),
	// 同列混存不可求和、不可比较。现口径: fee=USDT 金额(真账口径), fee_rate=费率(小数), 各存各的。
	var feeRateCount int
	err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('trades') WHERE name='fee_rate'`).Scan(&feeRateCount)
	if err != nil {
		return nil, err
	}
	if feeRateCount == 0 {
		if _, err := db.Exec(`ALTER TABLE trades ADD COLUMN fee_rate REAL`); err != nil {
			return nil, err
		}
	}
	// [2026-11-28 P0 观测列] 补 10 个观测列。
	//
	//	动机: 此前 vol=/偏离=/滞后=/缓存龄=/p分层/峰值浮盈 全是日志文本, 每次归因
	//	(「13 笔止损有什么共同点」)都要 grep 日志 + 按 symbol+时间戳手工 join ——
	//	实测写了三版脚本才对上, 第一版还把匹配键建错(用日志小时当入场时间)得出反向结论。
	//	现口径: 一笔成交一行, 观测值直接 SQL 出数。
	//
	//	语义(与日志字段逐字对应, 换算关系写死在列名注释里, 不许口头约定):
	//	  sig_p        = 1 - score(lr_short 的模型概率 p)
	//	  sig_score    = 信号 score(=conf)
	//	  arm_pct      = 本仓 TRAIL 启动线(%浮盈), 0=全局档
	//	  vol_ratio    = 信号 bar 5m 成交额 / 前 12 根中位(同日志 vol= 字段)
	//	  dev_bp       = (信号价/最后已收盘Close − 1)*1e4(同日志 偏离= 字段)
	//	  lag_s        = 手上 5m bar 收盘到下单的秒数(同日志 滞后= 字段)
	//	  cache_age_s  = 5m 缓存上次刷新完成到下单的秒数(同日志 缓存龄= 字段)
	//	  atr_pct      = 入场时 ATR%(= Position.EntryATR)
	//	  peak_pnl_pct = 持仓期最大浮盈%(= Position.HighestPnl)
	//	  max_dd_pct   = 持仓期最大浮亏%(<=0, = Position.LowestPnl)
	//
	//	只有引擎自动开仓的单才有值(判定: pos.SigScore != 0), 恢复仓/手动仓/补录行落 NULL ——
	//	绝不写 0 冒充"无爆量/无偏离", 否则归因时 NULL 与真 0 混在一起算不出干净的分桶。
	for _, col := range []struct{ name, typ string }{
		{"sig_p", "REAL"}, {"sig_score", "REAL"}, {"arm_pct", "REAL"},
		{"vol_ratio", "REAL"}, {"dev_bp", "REAL"}, {"lag_s", "REAL"},
		{"cache_age_s", "REAL"}, {"atr_pct", "REAL"},
		{"peak_pnl_pct", "REAL"}, {"max_dd_pct", "REAL"},
	} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('trades') WHERE name=?`, col.name).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE trades ADD COLUMN ` + col.name + ` ` + col.typ); err != nil {
				return nil, err
			}
		}
	}
	// [2026-09-30 P0-2 重复行风暴] 老库补唯一指纹索引(与建表 UNIQUE 等效; ALTER TABLE 加不了 UNIQUE 约束)。
	// 库里已有重复行时建索引会失败 —— 不阻断启动, 但要喊出来: 未建成前 INSERT OR IGNORE 无去重效果,
	// 请先跑 scratch/trades_db_dedupe.py(按 symbol+entry_time 保留最新去重)再重启。
	if _, idxErr := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_trades_uniq_fp ON trades(symbol, entry_time, exit_time, account)`); idxErr != nil {
		log.Printf("[DB] 唯一指纹索引建立失败(库内存在重复行?): %v —重复行清理前去重防护不生效, 请先运行 trades_db_dedupe.py", idxErr)
	}
	return &TradeDB{db: db, path: dbPath}, nil
}

// TradeObs [2026-11-28 P0 观测列] 开仓时刻的截面/执行观测值, 平仓时随成交落 trades.db。
//
//	纯记账: 不参与任何交易决策。字段语义见 NewTradeDB 的迁移注释(与日志字段逐字对应)。
//	nil = 该笔没有观测值(恢复仓/手动仓/补录行) → 10 列全落 NULL, 不写 0 冒充。
type TradeObs struct {
	SigP      float64 // 1 - score(lr_short 的模型概率 p)
	SigScore  float64 // 信号 score(=conf)
	ArmPct    float64 // 本仓 TRAIL 启动线(%浮盈), 0=全局档
	VolRatio  float64 // 信号 bar 5m 成交额 / 前 12 根中位
	DevBp     float64 // (信号价/最后已收盘Close − 1)*1e4
	LagS      float64 // 手上 5m bar 收盘到下单的秒数
	CacheAgeS float64 // 5m 缓存上次刷新完成到下单的秒数
	AtrPct    float64 // 入场时 ATR%
	PeakPnl   float64 // 持仓期最大浮盈%
	MaxDdPnl  float64 // 持仓期最大浮亏%(<=0)
}

// tradeRecord 落库字段集 — 量纲写死在字段名上, 不再靠调用方口头约定。
type tradeRecord struct {
	Symbol, Side              string
	EntryPrice, ExitPrice     float64
	Size                      float64
	PnL, PnlPct               float64
	CloseReason               string
	Leverage                  int
	FeeAmount                 float64  // USDT 金额(OKX fee 口径, 含符号); 未知=0
	FeeRate                   *float64 // 费率(小数, 如 0.0004); 未知=nil → 落 NULL
	EntryTime, ExitTime       time.Time
	Version, Account, CfgHash string
	IsSystem                  int
	Obs                       *TradeObs // [2026-11-28 P0] 开仓观测值; nil → 10 列全 NULL
}

// obsVals 观测列的绑定参数: obs 为 nil 时 10 个 NULL(不写 0 冒充真值)。
func (r tradeRecord) obsVals() []interface{} {
	if r.Obs == nil {
		return []interface{}{nil, nil, nil, nil, nil, nil, nil, nil, nil, nil}
	}
	o := r.Obs
	return []interface{}{o.SigP, o.SigScore, o.ArmPct, o.VolRatio, o.DevBp,
		o.LagS, o.CacheAgeS, o.AtrPct, o.PeakPnl, o.MaxDdPnl}
}

// insertRecord 所有写入路径的唯一入口: INSERT OR IGNORE + UNIQUE 指纹去重。
// 返回实际写入行数(0 = 命中唯一指纹被忽略)。忽略事件是否要告警由调用方决定。
//   [2026-09-25 3-7] created_at 显式写本地时间。
//   原来走 SQLite 的 DEFAULT CURRENT_TIMESTAMP —— 那是 UTC，而 entry_time /
//   exit_time 传的是本地时间(+0800)。同一行两个时刻差 8 小时，做时间对齐分析
//   时必踩（实测教训：按 created_at 分组算日内盈亏，凌晨的仓全跑到前一天下午）。
//   现在同一行的三个时间列全部 +0800。历史行的 created_at 仍是 UTC ——
//   只有本版本(v2.1.13)之后的新行是本地时间，分析老数据时注意。
func (t *TradeDB) insertRecord(r tradeRecord) (int64, error) {
	// [2026-11-28 P0] 观测列追加在 created_at 之后 —— 前 18 列顺序不动
	//   (TestInsertTradeColumnOrder 钉着 is_system/cfg_hash 的列位)。
	args := append([]interface{}{r.Symbol, r.Side, r.EntryPrice, r.ExitPrice, r.Size, r.PnL, r.PnlPct, r.CloseReason,
		r.EntryTime, r.ExitTime, r.Leverage, r.FeeAmount, r.FeeRate, r.Version, r.Account, r.IsSystem, r.CfgHash, time.Now()},
		r.obsVals()...)
	res, err := t.db.Exec(`
		INSERT OR IGNORE INTO trades (symbol, side, entry_price, exit_price, size, pnl, pnl_pct, close_reason, entry_time, exit_time, leverage, fee, fee_rate, version, account, is_system, cfg_hash, created_at, sig_p, sig_score, arm_pct, vol_ratio, dev_bp, lag_s, cache_age_s, atr_pct, peak_pnl_pct, max_dd_pct)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// InsertTrade 插入交易记录 (account: "demo"=模拟盘 / "live"=实盘, 空串按 unknown 落库)
// cfgHash: 配置指纹(模型+阈值+risk段), 空串按空落库(老调用方兼容)
//
// exitTime: 显式平仓时间(可选; 缺省/零值 = now)。
//   [2026-09-30 P0-2 重复行风暴] 补录/对账路径必须显式传 OKX uTime —— 原实现 exit_time 一律
//   落"插入时刻", UNIQUE(symbol,entry_time,exit_time,account) 指纹每轮同步都漂移, 同一笔被反复补录。
//   显式传入时指纹权威: 重复一律 INSERT OR IGNORE 静默跳过。
//   缺省(合成 now)时指纹不权威: exit_time 是写入时刻不是真平仓时刻, 同 tick 的两笔不同成交
//   会撞指纹(同币+同 entry_time) —— 撞上时以 +1ns 消歧重试而不是吞掉成交
//   (09-28 同分钟同盈亏不同成交被去重吞掉 = 整笔丢账实证, 该口径由 entry_time_fix_test 守住)。
//
// fee: 费率(小数, 如 0.0004), 落 fee_rate 列。
//   [2026-09-30 P1-6 fee 量纲统一] fee 列只存 USDT 金额: 金额由真账同步(补录/UpdateTradeTruth)
//   按 OKX fee 回写; 引擎路径金额未知(CtVal 不在本层), fee 列落 0, 不再把费率当金额混进同一列
//   (0.0004 与 -0.05 同列不可求和)。executor.go 传的正是 config 费率, 语义在此分流。
// InsertTrade 无观测值版本(补录/对账/测试路径): 10 个观测列落 NULL。
func (t *TradeDB) InsertTrade(symbol, side string, entryPrice, exitPrice, size, pnl, pnlPct float64, closeReason string, leverage int, fee float64, entryTime time.Time, version string, account string, cfgHash string, exitTime ...time.Time) error {
	return t.InsertTradeObs(symbol, side, entryPrice, exitPrice, size, pnl, pnlPct, closeReason,
		leverage, fee, entryTime, version, account, cfgHash, nil, exitTime...)
}

// InsertTradeObs [2026-11-28 P0 观测列] 带开仓观测值的落库版本(引擎自动成交路径唯一入口)。
// obs 为 nil 时与 InsertTrade 逐位等价(观测列 NULL)。
func (t *TradeDB) InsertTradeObs(symbol, side string, entryPrice, exitPrice, size, pnl, pnlPct float64, closeReason string, leverage int, fee float64, entryTime time.Time, version string, account string, cfgHash string, obs *TradeObs, exitTime ...time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if version == "" {
		version = "unknown"
	}
	if account == "" {
		account = "unknown"
	}
	explicit := len(exitTime) > 0 && !exitTime[0].IsZero()
	exitTs := time.Now()
	if explicit {
		exitTs = exitTime[0]
	}
	rec := tradeRecord{
		Symbol: symbol, Side: side,
		EntryPrice: entryPrice, ExitPrice: exitPrice,
		Size: size, PnL: pnl, PnlPct: pnlPct,
		CloseReason: closeReason, Leverage: leverage,
		FeeAmount: 0, FeeRate: &fee,
		EntryTime: entryTime, ExitTime: exitTs,
		Version: version, Account: account, CfgHash: cfgHash, IsSystem: 1,
		Obs: obs, // [2026-11-28 P0] 观测列; nil=10 列 NULL
	}
	n, err := t.insertRecord(rec)
	if err == nil && n == 0 && !explicit {
		// 合成 exit_time 撞指纹: 同 tick 不同成交都得活, +1ns 消歧重试(展示精度无感)
		for k := 1; k <= 32 && n == 0; k++ {
			rec.ExitTime = exitTs.Add(time.Duration(k) * time.Nanosecond)
			n, err = t.insertRecord(rec)
		}
	}
	if err != nil {
		// [吞错清理] ①错误日志补上下文: symbol/side/close_reason/account
		log.Printf("[DB] 插入交易记录失败 %s %s reason=%s account=%s entry=%s: %v", symbol, side, closeReason, account, entryTime.Format("2006-01-02 15:04:05"), err)
		return err
	}
	if n == 0 {
		log.Printf("[DB] 唯一指纹重复, 插入被忽略: %s %s reason=%s account=%s entry=%s exit=%s",
			symbol, side, closeReason, account, entryTime.Format("2006-01-02 15:04:05"), exitTs.Format("2006-01-02 15:04:05"))
	}
	return nil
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
	q := `SELECT symbol, side, entry_price, exit_price, pnl, pnl_pct, close_reason, exit_time, account, version, leverage FROM trades` +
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
		var lev int
		var exitTime time.Time
		// [2026-12-04 保证金口径] 补查 leverage 列 —— 前端成交列表要用 价格% × 杠杆 换算成保证金口径
		// (与 OKX 面板一致)。此前 SQL 不含该列, 前端只能显示价格口径。
		if err := rows.Scan(&sym, &side, &entry, &exit, &pnl, &pnlPct, &reason, &exitTime, &acct, &ver, &lev); err != nil {
			continue
		}
		trades = append(trades, map[string]interface{}{
			"symbol": sym, "side": side, "entry_price": entry,
			"exit_price": exit, "pnl": fmt.Sprintf("%.4f", pnl),
			"pnl_pct": fmt.Sprintf("%.2f", pnlPct), "close_reason": reason,
			"exit_time": exitTime.Format("2006-01-02 15:04:05"),
			"account":   acct, "version": ver,
			"leverage": lev,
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
