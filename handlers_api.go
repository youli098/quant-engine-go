package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"quant-engine/okx"
	"quant-engine/signal"
	"runtime"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// 手动单缺省止损/止盈% (请求体 sl_pct/tp_pct 可覆盖)。
// [P0-C3] 手动单原来完全无止损(裸奔到强平); 现在必须挂 OCO, 缺省值只作手动接口的
// 安全兜底, 不是策略参数(策略参数一律来自 config/信号层)。
const (
	manualDefaultSLPct = 5.0
	manualDefaultTPPct = 10.0
)

func handleBalance(w http.ResponseWriter, r *http.Request) {
	bal, err := realClient.GetBalance()
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, bal)
}

func handleBalanceFull(w http.ResponseWriter, r *http.Request) {
	bal, err := realClient.GetBalance()
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	// 返回和Python版兼容的格式（前端直接读totalEq和details）
	writeJSON(w, map[string]interface{}{
		"totalEq": fmt.Sprintf("%.2f", bal.TotalEq),
		"details": bal.Details,
	})
}

func handlePositions(w http.ResponseWriter, r *http.Request) {
	c := realClient
	if c == nil {
		c = client
	}
	positions, err := c.GetPositions("SWAP")
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	var active []okx.Position
	for _, p := range positions {
		if p.Size != 0 {
			active = append(active, p)
		}
	}
	writeJSON(w, map[string]interface{}{"data": active})
}

func handleFunding(w http.ResponseWriter, r *http.Request) {
	// 获取资金账户余额
	bal, err := realClient.GetBalance()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	var fundingDetails []map[string]interface{}
	for _, d := range bal.Details {
		if d.Eq > 0.01 {
			fundingDetails = append(fundingDetails, map[string]interface{}{
				"ccy": d.Ccy, "eq": d.Eq, "availBal": d.AvailBal,
			})
		}
	}
	writeJSON(w, map[string]interface{}{"balances": fundingDetails})
}

func handleOrders(w http.ResponseWriter, r *http.Request) {
	orders, err := client.GetPendingLimitOrders("")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"data": orders})
}

func handleTrades(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"data": []interface{}{}})
}

func handleResync(w http.ResponseWriter, r *http.Request) {
	eng.SyncBalance()
	writeJSON(w, map[string]interface{}{"status": "ok"})
}

// === 数据 ===

func handleSymbols(w http.ResponseWriter, r *http.Request) {
	// 用实盘列表：实盘 421 个 vs 模拟盘 141 个。启动时 client 先 demo=true，
	// 7 秒后才切实盘，前端此刻拉列表只会拿到模拟盘那份 —— 用户点「全选」
	// 得到 140 个，看着像 bug 实则池子本身错了。
	// 选中后引擎 [可交易过滤] 会按当前模式再筛一遍，多选无害。
	instruments, err := client.GetInstrumentsLive("SWAP")
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	// 只返回 state=live 的可交易合约，避免前端选中下架合约后被引擎过滤掉
	tradable, _ := client.GetTradableSymbolsLive("SWAP")
	var syms []string
	for _, inst := range instruments {
		if tradable[inst.InstID] {
			syms = append(syms, inst.InstID)
		}
	}
	writeJSON(w, map[string]interface{}{"symbols": syms})
}

func handleSymbolsSpot(w http.ResponseWriter, r *http.Request) {
	instruments, err := client.GetInstruments("SPOT")
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	var syms []string
	for _, inst := range instruments {
		syms = append(syms, inst.InstID)
	}
	writeJSON(w, map[string]interface{}{"symbols": syms})
}

func handleSymbolsContract(w http.ResponseWriter, r *http.Request) {
	// [2026-08-26 修复] 之前返回OKX全量live合约(分页修复后达5560个),
	// 前端用它替换autoTrade.symbols -> UpdateSymbols(5560) -> WS订阅5560 -> 前端卡死
	// 应返回引擎实际扫描池(白名单, 278个PF>=1.4), 而非OKX全量
	syms := eng.GetSymbols()
	if len(syms) == 0 {
		// 兜底: 引擎未就绪时返回模型筛选的PF>=1.4币种
		syms = loadModelPf14Symbols()
		if len(syms) == 0 && cfg != nil {
			syms = cfg.Symbols
		}
	}
	writeJSON(w, map[string]interface{}{"symbols": syms})
}

// handleSymbolsAll 返回OKX全量可交易SWAP合约(实盘~453), 前端"全选"扫描全部币用
// 注意: 与 /api/symbols/contract(返回引擎扫描池)不同, 这里不经pf14白名单, 是OKX全量live合约
func handleSymbolsAll(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"symbols": eng.GetAllSymbols()})
}

func handleTickers(w http.ResponseWriter, r *http.Request) {
	allPrices := wsManager.GetAllPrices()
	// 只返回SWAP合约数据，排除现货
	tickers := make(map[string]interface{}, len(allPrices))
	for sym, md := range allPrices {
		if !strings.Contains(sym, "SWAP") {
			continue
		}
		tickers[sym] = map[string]interface{}{
			"instId":     sym,
			"last":       fmt.Sprintf("%.4f", md.Price),
			"price":      md.Price,
			"open":       md.Open24h,
			"high":       md.High24h,
			"low":        md.Low24h,
			"volume":     md.Vol24h,
			"change_pct": md.ChangePct,
			"ts":         fmt.Sprintf("%d", md.Timestamp.UnixMilli()),
		}
	}
	writeJSON(w, map[string]interface{}{"data": tickers})
}

func handleRealtime(w http.ResponseWriter, r *http.Request) {
	sym := strings.TrimPrefix(r.URL.Path, "/api/data/realtime/")
	md := wsManager.GetPrice(sym)
	if md == nil {
		writeJSON(w, map[string]interface{}{"error": "no data"})
		return
	}
	writeJSON(w, map[string]interface{}{
		"symbol": sym,
		"price":  md.Price,
		"high":   md.High24h,
		"low":    md.Low24h,
		"vol":    md.Vol24h,
		"ts":     md.Timestamp.UnixMilli(),
	})
}

func handleHistorical(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/data/historical/"), "?")
	sym := parts[0]
	interval := r.URL.Query().Get("interval")
	if interval == "" {
		interval = "1D"
	}
	candles, err := client.GetCandles(sym, interval, 300)
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	// 转换为前端期望的格式
	result := make([]map[string]interface{}, 0, len(candles))
	for _, c := range candles {
		result = append(result, map[string]interface{}{
			"timestamp": c.Ts,
			"open":      c.Open,
			"high":      c.High,
			"low":       c.Low,
			"close":     c.Close,
			"volume":    c.Volume,
		})
	}
	writeJSON(w, map[string]interface{}{"data": result, "count": len(result)})
}

// === 组合/监控 ===

func handlePortfolio(w http.ResponseWriter, r *http.Request) {
	// 获取余额（始终用实盘）
	tradingEq := 0.0
	bal, err := realClient.GetBalance()
	if err == nil {
		for _, d := range bal.Details {
			if d.Ccy == "USDT" {
				tradingEq = d.Eq
			}
		}
	}
	// 获取持仓
	positions, _ := client.GetPositions("SWAP")
	var items []map[string]interface{}
	for _, p := range positions {
		if p.Size == 0 {
			continue
		}
		// [口径标注 2026-10-01] lever/leverage_actual = 实值(OKX 持仓实际生效杠杆,
		// 降档后); 与 GetStatus 的 leverage(intent 设置值)是两个口径 (docs/parameters.md §5.2)。
		items = append(items, map[string]interface{}{
			"symbol":          p.Symbol,
			"side":            p.Side,
			"size":            p.Size,
			"avgPrice":        p.AvgPrice,
			"upl":             p.UnrealizedPnl,
			"lever":           p.Leverage, // 旧字段(保留兼容): 实值口径
			"leverage_actual": p.Leverage, // [口径标注] 实值 = 实际生效杠杆
		})
	}
	writeJSON(w, map[string]interface{}{
		"total_equity":   tradingEq,
		"trading_equity": tradingEq,
		"funding_equity": 0,
		"positions":      items,
		"holdings":       []interface{}{},
	})
}

func handleMonitorStats(w http.ResponseWriter, r *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	// 获取WS状态
	wsConns := 0
	wsClients := 0
	if frontendWS != nil {
		wsClients = frontendWS.ClientCount()
	}
	cachedSymbols := 0
	if wsManager != nil {
		wsConns = wsManager.GetConnectionCount()
		cachedSymbols = wsManager.GetCachedSymbolCount()
	}

	// 获取引擎状态
	running := false
	positions := 0
	if eng != nil {
		running = eng.IsRunning()
		positions = len(eng.GetExecutor().GetPositions())
	}

	writeJSON(w, map[string]interface{}{
		"memory_mb":  float64(m.Alloc) / 1024 / 1024,
		"goroutines": runtime.NumGoroutine(),
		"uptime":     time.Since(startTime).String(),
		"ws": map[string]interface{}{
			"connections":    wsConns,
			"clients":        wsClients,
			"cached_symbols": cachedSymbols,
		},
		"engine": map[string]interface{}{
			"running":            running,
			"signals":            0,
			"contract_positions": positions,
			"ws_history_symbols": 0,
		},
		"cache": map[string]interface{}{
			"okx_cache": cachedSymbols,
		},
	})
}

func handleMLStats(w http.ResponseWriter, r *http.Request) {
	if eng == nil {
		writeJSON(w, map[string]interface{}{"ml_enabled": false, "model": "none"})
		return
	}
	// ML引擎统计
	ml := eng.GetMLEngine()
	if ml == nil {
		writeJSON(w, map[string]interface{}{"ml_enabled": false, "model": "none"})
		return
	}
	stats := ml.Stats()
	// 叠加实盘交易统计(胜率/PF/笔数)
	total, wins, losses, pnl := eng.GetExecutor().GetTradeStats()
	wr := 0.0
	if total > 0 {
		wr = float64(wins) / float64(total) * 100
	}
	stats["trade_total"] = total
	stats["trade_wins"] = wins
	stats["trade_losses"] = losses
	stats["trade_win_rate"] = fmt.Sprintf("%.1f", wr)
	// [口径标注 2026-10-01] trade_pnl_pct 是历史误名: 值=累计美元盈亏(USD, GetTradeStats
	//   SUM(pnl))而不是百分比。前端已按字符串消费该键, 旧字段保留兼容(值不动)。
	//   正名键 trade_pnl_usdt 同值; 真实盈亏百分比(保证金收益率口径)见 /api/trades 明细行
	//   pnl_pct_real。三口径详见 docs/parameters.md §5.1。
	stats["trade_pnl_pct"] = fmt.Sprintf("%.2f", pnl)  // 旧字段(实为 USD 累计盈亏), 保留兼容
	stats["trade_pnl_usdt"] = fmt.Sprintf("%.2f", pnl) // 正名: 美元口径累计盈亏
	writeJSON(w, stats)
}

func handleAlerts(w http.ResponseWriter, r *http.Request) {
	if eng == nil || eng.GetMonitor() == nil {
		writeJSON(w, map[string]interface{}{"alerts": []interface{}{}, "stats": map[string]interface{}{}})
		return
	}
	mon := eng.GetMonitor()
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}
	writeJSON(w, map[string]interface{}{
		"alerts": mon.GetRecentAlerts(limit),
		"stats":  mon.GetStats(),
	})
}

func handleTradeHistory(w http.ResponseWriter, r *http.Request) {
	ex := eng.GetExecutor()
	// [2026-12-04] limit 参数化：前端「历史」视图原本 fetch /hist（后端从未注册该路由 → 404），
	//   现改走本接口并允许取到 800 笔。默认仍是 50（老页面/外部脚本零回归）。
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 && n <= 800 {
			limit = n
		}
	}
	trades := ex.GetRecentTrades(limit)
	if trades == nil {
		trades = []map[string]interface{}{}
	}
	for _, t := range trades {
		t["source"] = "live" // [2026-11-01] 前端按来源上色/筛选(实盘行)
	}
	enrichTradesFeeLeverage(trades) // 补 fee / leverage / pnl_pct_real (真实盈亏%), 旧字段不动
	// [2026-11-01] 影子成交走**独立字段**返回, 不并进 trades:
	//   老页面(app_v49.js)/外部脚本读 trades 的口径一个字都不变(零回归),
	//   而 v2 战情板自己把 trades + shadow_trades 合并按时间排序渲染。
	//   影子只读本地账本, 不查 trades.db, 不参与 /api/trades/stats。
	shadowTrades := ex.GetRecentShadowTrades(200) // 给全(账本上限 200 笔), 表头汇总才是全量口径
	if shadowTrades == nil {
		shadowTrades = []map[string]interface{}{}
	}
	writeJSON(w, map[string]interface{}{"trades": trades, "shadow_trades": shadowTrades})
}

// === /api/trades 明细行口径补全 (fee / leverage / pnl_pct_real) ===
//
// [2026-10-01 口径修复] trade.GetRecentTrades 的 SQL 不含 fee/leverage 两列, 本次改动
// 禁改 trade 包, 故在 API 层用只读连接 (mode=ro) 按 (symbol, 出场价, pnl) 补齐:
//
//	fee          — trades.fee 列; 口径不纯: 未对账行=mr_fee 费率估算(0.0005),
//	               对账真账回写行(UpdateTradeTruth)=OKX 真实费(USD 金额), 见 parameters.md §5.3
//	leverage     — trades.leverage 列 = 开仓实际生效杠杆(实值, 降档后),
//	               非 GetStatus 的 intent 口径 (parameters.md §5.2)
//	pnl_pct_real — 真实盈亏% = pnl_pct(价格口径) × leverage(实值) = 保证金收益率;
//	               老行杠杆缺失(<=0)时为 null。旧字段 pnl/pnl_pct 一律保留原值 (§5.1 三口径)。
//
// 只读、失败静默降级(字段缺席即可), 绝不写库。

var (
	feeLevOnce sync.Once
	feeLevDB   *sql.DB
)

func tradeDBReadOnly() *sql.DB {
	feeLevOnce.Do(func() {
		db, err := sql.Open("sqlite", "file:"+exeRelative("trades.db")+"?mode=ro")
		if err != nil {
			logInfo("api", "[trades补全] 打开 trades.db(只读)失败: %v", err)
			return
		}
		feeLevDB = db
	})
	return feeLevDB
}

func tradeRowKey(sym string, px, pnl float64) string {
	return sym + "|" + fmt.Sprintf("%.8f|%.4f", px, pnl)
}

func enrichTradesFeeLeverage(trades []map[string]interface{}) {
	if len(trades) == 0 {
		return
	}
	db := tradeDBReadOnly()
	if db == nil {
		return
	}
	rows, err := db.Query(`SELECT symbol, exit_price, pnl, fee, leverage FROM trades WHERE exit_price > 0`)
	if err != nil {
		logInfo("api", "[trades补全] 查询失败(降级为字段缺席): %v", err)
		return
	}
	defer rows.Close()
	type feeLev struct {
		fee float64
		lev int64
	}
	idx := make(map[string]feeLev, 256)
	for rows.Next() {
		var sym string
		var px, pnl, fee float64
		var lev sql.NullInt64
		if err := rows.Scan(&sym, &px, &pnl, &fee, &lev); err != nil {
			continue
		}
		idx[tradeRowKey(sym, px, pnl)] = feeLev{fee: fee, lev: lev.Int64}
	}
	for _, t := range trades {
		sym, _ := t["symbol"].(string)
		px, _ := t["exit_price"].(float64)
		pnlStr, _ := t["pnl"].(string)
		var pnl float64
		fmt.Sscanf(pnlStr, "%f", &pnl)
		e, ok := idx[tradeRowKey(sym, px, pnl)]
		if !ok {
			continue
		}
		t["fee"] = e.fee // 口径见上: 未对账=费率估算, 对账后=OKX 真实费(USD)
		if e.lev > 0 {
			t["leverage"] = e.lev // 实值: 开仓实际生效杠杆
			if pctStr, ok := t["pnl_pct"].(string); ok {
				var pct float64
				fmt.Sscanf(pctStr, "%f", &pct)
				// 真实 pnl_pct = 价格口径% × 实际杠杆 = 保证金收益率 (未扣费)
				t["pnl_pct_real"] = pct * float64(e.lev)
			}
		} else {
			t["pnl_pct_real"] = nil // 老行杠杆缺失, 不猜
		}
	}
}

func handleTradeStats(w http.ResponseWriter, r *http.Request) {
	total, wins, losses, pnl := eng.GetExecutor().GetTradeStats()
	wr := 0.0
	if total > 0 {
		wr = float64(wins) / float64(total) * 100
	}
	writeJSON(w, map[string]interface{}{
		"total": total, "wins": wins, "losses": losses,
		"pnl": fmt.Sprintf("%.4f", pnl), "win_rate": fmt.Sprintf("%.1f", wr),
	})
}

func handleTradeAnalysis(w http.ResponseWriter, r *http.Request) {
	stats := eng.GetExecutor().GetAdvancedStats()
	if stats == nil {
		writeJSON(w, map[string]interface{}{"error": "数据库未初始化"})
		return
	}
	writeJSON(w, stats)
}

// === 合约 ===

func handleContractInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{})
}

func handleFundingRate(w http.ResponseWriter, r *http.Request) {
	sym := r.URL.Query().Get("symbol")
	if sym == "" {
		writeJSON(w, map[string]interface{}{"error": "missing symbol"})
		return
	}
	fr, err := client.GetFundingRate(sym)
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"rate": fr.Rate, "nextRate": fr.NextRate})
}

// === 交易 ===

func handleTrade(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"error": "use /api/trade/contract"})
}

// handleTradeContract 手动合约下单。
//
// [P0-C3 修复] 原实现是裸 `client.PlaceOrder("market")`, 绕过全部防线:
//
//	不查 _posSyncUnknown(同步未知期重复开仓)、不查 e.positions(同币重复点=重复开仓)、
//	不进 maxPos 槽位计数、下单后不写 e.positions、不挂 OCO —— 手动单成交即"裸奔仓"
//	(无止损止盈, 强平前无人管), 且引擎侧完全看不见这笔仓。
//	现统一走 executor.OpenPosition 包装(与策略开仓同一条流水线), 构造 signal.Signal
//	传入: 同步未知期真仓核验 + 同币拒开 + maxPos 槽位闸 + 持仓登记(e.positions) +
//	OCO 止损止盈挂单 + 强平距离 SL 夹取, 全部生效。
func handleTradeContract(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Symbol   string  `json:"symbol"`
		Side     string  `json:"side"` // buy/sell
		Size     float64 `json:"size"` // 张数
		Leverage int     `json:"leverage"`
		SLPct    float64 `json:"sl_pct"` // 止损%; 缺省 manualDefaultSLPct
		TPPct    float64 `json:"tp_pct"` // 止盈%; 缺省 manualDefaultTPPct
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	if body.Symbol == "" || (body.Side != "buy" && body.Side != "sell") || body.Size <= 0 {
		writeJSON(w, map[string]interface{}{"error": "invalid symbol/side/size"})
		return
	}
	leverage := body.Leverage
	if leverage <= 0 {
		leverage = 10 // 与 engine.New 的杠杆入参一致(引擎默认 10x)
	}
	slPct := body.SLPct
	if slPct <= 0 {
		slPct = manualDefaultSLPct
	}
	tpPct := body.TPPct
	if tpPct <= 0 {
		tpPct = manualDefaultTPPct
	}
	// 现价: OCO 止损止盈基准 + OpenPosition 盘口偏离检查的信号价
	px, perr := client.GetTickerPrice(body.Symbol)
	if perr != nil || px <= 0 {
		writeJSON(w, map[string]interface{}{"error": fmt.Sprintf("获取现价失败, 拒单: %v", perr)})
		return
	}
	// 构造 signal.Signal(手动单无策略信号, Score/Strength 给中性值)
	sig := &signal.Signal{
		Symbol:    body.Symbol,
		Direction: body.Side,
		Price:     px,
		Score:     0.5,
		Strength:  1.0,
		SLPct:     slPct,
		TPPct:     tpPct,
		Reason:    "手动下单",
		Strategy:  "MANUAL",
	}
	// [2026-10-13] marginBudget=0: 手动单无开仓预算概念, 杠杆封顶时回落旧口径
	// (保证金恒定换算, 见 applyOpenLeverageCap), 行为与历史一致。
	out, err := eng.GetExecutor().OpenPosition(sig, leverage, body.Size, slPct, tpPct, px, 0)
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	// 记录启动后开过仓的币种: 防启动清理 goroutine 把手动单的 OCO 当残留撤掉(同 scanCycle 路径)
	eng.MarkOpenedSinceStart(body.Symbol)
	writeJSON(w, map[string]interface{}{
		"status":   "ok",
		"size":     out.Size,
		"leverage": out.Leverage,
		"sl_pct":   out.SLPct,
	})
}

// handleTransfer 资金划转
func handleTransfer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Amount    string `json:"amount"`
		Direction string `json:"direction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	from, to := "18", "6"
	if body.Direction == "trading_to_funding" {
		from, to = "6", "18"
	}
	err := client.Transfer("USDT", body.Amount, from, to)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"success": true})
}

// handleSellAll 一键平仓
func handleSellAll(w http.ResponseWriter, r *http.Request) {
	var results []map[string]interface{}
	for sym, pos := range eng.GetExecutor().GetPositions() {
		err := eng.GetExecutor().ClosePosition(sym, "一键清仓")
		status := "ok"
		if err != nil {
			status = "error"
		}
		results = append(results, map[string]interface{}{"symbol": sym, "side": pos.Side, "status": status})
	}
	writeJSON(w, map[string]interface{}{"success": true, "results": results})
}

// handleSetupStatus 检查是否已配置API Key
func handleTradeCancel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Symbol string `json:"symbol"`
		OrdId  string `json:"ordId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	result, err := client.CancelOrder(body.Symbol, body.OrdId)
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"status": "ok", "orderId": result.OrderID})
}

func handleTradeContractClose(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Symbol  string `json:"symbol"`
		PosSide string `json:"posSide"` // long/short
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	err := client.ClosePosition(body.Symbol, "isolated", body.PosSide)
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	// [2026-09-28 记账漏洞修复] 手动平仓直接打 OKX, 不走 executor 平仓链(本地记录/记账全都不经过):
	// 立即触发一次同步, 让 SyncFromOKX 的幽灵销账尽快把成交写入 trades.db
	// (补记真实盈亏或 PENDING_RECONCILE 占位行), 否则要等下一轮 30s 周期。
	go eng.GetExecutor().SyncFromOKX()
	writeJSON(w, map[string]interface{}{"status": "ok"})
}

// === 工具函数 ===

// sanitizeStackString [P2-5 Fix] 过滤堆栈中的敏感字符串（API Key/Secret/密码），防泄露到日志/stdout
