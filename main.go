package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	osSignal "os/signal"
	"path/filepath"
	"quant-engine/config"
	"quant-engine/engine"
	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	eng        *engine.Engine
	cfg        *config.Config
	client     *okx.Client // 交易客户端（demo/real）
	realClient *okx.Client // 实盘客户端（仪表盘余额专用）
	wsManager  *engine.WSManager
	frontendWS *engine.FrontendWSServer
	logBuffer  []string
	logMu      sync.Mutex
)

func main() {
	// 崩溃日志：捕获所有panic写入文件
	logFile, _ := os.OpenFile("engine.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if logFile != nil {
		log.SetOutput(io.MultiWriter(os.Stdout, logFile))
		defer logFile.Close()
	}

	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 4096)
			n := runtime.Stack(buf, false)
			// [P2-5 Fix] 过滤堆栈中的敏感字符串（API Key/Secret/密码），防泄露到日志/stdout
			sanitized := sanitizeStackString(string(buf[:n]))
			errMsg := fmt.Sprintf("[PANIC] %v\n%s\n", r, sanitized)
			log.Printf(errMsg)
			if logFile != nil {
				logFile.WriteString(errMsg)
			}
			fmt.Println(errMsg)
		}
	}()

	// 信号处理：优雅退出（不直接os.Exit,让defer执行）
	sigCh := make(chan os.Signal, 1)
	quitCh := make(chan struct{})
	osSignal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Printf("[信号] 收到退出信号，正在停止...")
		if eng != nil {
			eng.Stop()
		}
		close(quitCh)
	}()
	// main函数结束时quitCh被读取,defer正常执行

	log.Printf("[启动] 引擎启动中...")

	var err error
	cfg, err = config.Load("config.json")
	if err != nil {
		log.Fatalf("配置加载失败: %v", err)
	}

	client = okx.NewClient(cfg.OKX.APIKey, cfg.OKX.SecretKey, cfg.OKX.Passphrase, cfg.Proxy)
	client.SetDemo(true) // 默认模拟盘，防止初始化时查到实盘持仓

	// 实盘客户端（仪表盘余额始终显示实盘）
	if cfg.OKXReal.APIKey != "" {
		realClient = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
		realClient.SetDemo(false)
	} else {
		realClient = client
	}
	wsManager = engine.NewWSManager(cfg.Proxy)
	sigEngine := signal.NewEngine(cfg.MRDevThreshold, cfg.MRSLPct, cfg.MRTPPct, cfg.MRFee,
		cfg.SlAtrMult, cfg.SlAtrMultLong, cfg.TpAtrMult, cfg.DevAtrMult, cfg.DevAtrMultShort,
		cfg.AtrFloorLong, cfg.AtrFloorShort, cfg.SlFloorPct)
	sigEngine.SetClient(client)   // [2026-08-13 B2] 注入 OKX client 供 OBI 实时因子使用(默认 LONG_OBI_MIN=0 关闭)
	sigEngine.SetOIClient(client) // [2026-08-13 测量期] 注入 OKX client 供 OI/多空比因子(仅打日志不拦截)
	executor := trade.NewExecutor(client, cfg.MaxPositions, cfg.MRFee, cfg.MRSLPct, cfg.MRTPPct, cfg.MRMaxHoldMinLong, cfg.MRMaxHoldMinShort, cfg.MaxSpreadPct)

	// 初始化交易记录数据库
	tradeDB, err := trade.NewTradeDB("trades.db")
	if err != nil {
		log.Printf("[警告] trades.db初始化失败: %v", err)
	} else {
		executor.SetDB(tradeDB)
		defer tradeDB.Close()
	}
	eng = engine.New(client, wsManager, sigEngine, executor, cfg.Symbols, cfg.MaxPositions, 10, cfg.MRFee,
		cfg.MarginPerPosPct, cfg.MaxAccountLeverage, int(cfg.WSCandidateLimit))
	eng.SetDemoMode(true) // 与 L79 的 client.SetDemo(true) 保持一致

	// === [2026-08-26] 回退到 v6 模型 (35特征/3分类) ===
	// 严谨OOS对比: v38 全面不如 v6 (in-sample 全输; OOS v38 PF=3.01/76.2%/53币 vs v6 PF=4.74/83.0%/278币)
	const mlModelPath = "scripts/ml_v6_results/model_v6.json"
	const mlThreshPath = "scripts/ml_v6_results/thresholds_go.json"
	const mlMaxRetry = 10
	var mlEng *signal.MLEngine
	for attempt := 1; attempt <= mlMaxRetry; attempt++ {
		loaded, err := signal.LoadMLEngine(mlModelPath)
		if err != nil {
			log.Printf("[ML] 模型加载失败 (第%d/%d次): %v", attempt, mlMaxRetry, err)
		} else if terr := loaded.LoadPerCoinThresholds(mlThreshPath); terr != nil {
			log.Printf("[ML] per-coin阈值加载失败 (第%d/%d次): %v", attempt, mlMaxRetry, terr)
		} else {
			mlEng = loaded
			break
		}
		backoff := time.Duration(attempt) * time.Second
		if backoff > 10*time.Second {
			backoff = 10 * time.Second
		}
		log.Printf("[ML] %v 后重试...", backoff)
		time.Sleep(backoff)
	}
	if mlEng == nil {
		log.Fatalf("[ML] 致命错误: 重试%d次仍无法加载v6模型, 拒绝以旧MR策略启动。\n"+
			"  请检查文件是否存在且完整:\n    %s\n    %s",
			mlMaxRetry, mlModelPath, mlThreshPath)
	}
	eng.SetMLEngine(mlEng)
	log.Printf("[ML] %s模型加载成功: %d特征 → 策略路由已切到ML决策", mlEng.Version(), mlEng.FeatureCount())

	// 启动前端WebSocket（挂到主mux上，同一个端口8081）
	frontendWS = engine.NewFrontendWSServer("")
	eng.SetFrontendWS(frontendWS)

	// 设置日志回调：日志实时推送到前端WS
	eng.SetOnLog(func(msg string) {
		frontendWS.BroadcastLog(msg)
	})

	// 启动价格广播到前端WS（独立于引擎）
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[广播PANIC] %v", r)
			}
		}()
		for {
			select {
			case <-quitCh:
				return
			default:
			}
			time.Sleep(1 * time.Second)
			allPrices := wsManager.GetAllPrices()
			if len(allPrices) > 0 {
				ticks := make(map[string]interface{}, len(allPrices))
				for sym, md := range allPrices {
					ticks[sym] = map[string]interface{}{
						"symbol":       sym,
						"price":        md.Price,
						"open_24h":     md.Open24h,
						"high_24h":     md.High24h,
						"low_24h":      md.Low24h,
						"volume_24h":   md.Vol24h,
						"change_pct":   md.ChangePct,
						"turnover_24h": md.Turnover24h,
						"timestamp":    md.Timestamp.UnixMilli(),
					}
				}
				frontendWS.BroadcastTick(ticks)
			}
		}
	}()

	mux := http.NewServeMux()

	// 引擎控制
	mux.HandleFunc("/api/autotrade/status", handleStatus)
	mux.HandleFunc("/api/autotrade/start", handleStart)
	mux.HandleFunc("/api/autotrade/stop", handleStop)
	mux.HandleFunc("/api/autotrade/log", handleLog)
	mux.HandleFunc("/api/autotrade/scan", handleScan)
	mux.HandleFunc("/api/autotrade/signals", handleSignals)
	mux.HandleFunc("/api/autotrade/update-symbols", handleUpdateSymbols)
	mux.HandleFunc("/api/autotrade/switch-mode", handleSwitchMode)
	// 诊断接口: 暴露WS价格缓存币数 + 引擎扫描池币数(验证推送完整性用, 常驻)
	mux.HandleFunc("/api/debug/cache-count", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{
			"price_cache_count": eng.WSManager().GetCachedSymbolCount(),
			"scan_pool_count":   eng.SymbolCount(),
			"mode":              map[bool]string{true: "demo", false: "live"}[eng.IsDemo()],
		})
	})

	// 账户
	mux.HandleFunc("/api/account/balance", handleBalance)
	mux.HandleFunc("/api/account/balance/full", handleBalanceFull)
	mux.HandleFunc("/api/account/positions", handlePositions)
	mux.HandleFunc("/api/account/funding", handleFunding)
	mux.HandleFunc("/api/account/orders", handleOrders)
	mux.HandleFunc("/api/account/trades", handleTrades)
	mux.HandleFunc("/api/account/resync", handleResync)

	// 数据
	mux.HandleFunc("/api/symbols", handleSymbols)
	mux.HandleFunc("/api/symbols/spot", handleSymbolsSpot)
	mux.HandleFunc("/api/symbols/contract", handleSymbolsContract)
	mux.HandleFunc("/api/data/tickers", handleTickers)
	mux.HandleFunc("/api/data/realtime/", handleRealtime)
	mux.HandleFunc("/api/data/historical/", handleHistorical)

	// 组合/监控/ML
	mux.HandleFunc("/api/portfolio", handlePortfolio)
	mux.HandleFunc("/api/monitor/stats", handleMonitorStats)
	mux.HandleFunc("/api/ml/stats", handleMLStats)
	mux.HandleFunc("/api/model/symbols", handleModelSymbols) // [2026-09-03] 暴露模型PF>=1.4权威名单(=symbols_v6.json pf14, 200币), 前端分类取top200用
	mux.HandleFunc("/api/symbols/all", handleSymbolsAll)      // [2026-09-03] OKX全量可交易SWAP合约(~453), 前端"全选"扫描全部币
	mux.HandleFunc("/api/alerts", handleAlerts)
	mux.HandleFunc("/api/trades", handleTradeHistory)
	mux.HandleFunc("/api/trades/stats", handleTradeStats)
	mux.HandleFunc("/api/trades/analysis", handleTradeAnalysis)

	// 合约
	mux.HandleFunc("/api/contract/info", handleContractInfo)
	mux.HandleFunc("/api/contract/funding-rate", handleFundingRate)

	// 交易
	mux.HandleFunc("/api/trade", handleTrade)
	mux.HandleFunc("/api/trade/contract", handleTradeContract)
	mux.HandleFunc("/api/setup/status", handleSetupStatus)
	mux.HandleFunc("/api/setup/keys", handleSetupKeys)
	mux.HandleFunc("/api/trade/cancel", handleTradeCancel)
	mux.HandleFunc("/api/trade/contract/close", handleTradeContractClose)
	mux.HandleFunc("/api/account/transfer", handleTransfer)
	mux.HandleFunc("/api/account/sell-all", handleSellAll)

	// 静态文件（禁用缓存）
	fs := http.FileServer(http.Dir("./frontend"))
	mux.HandleFunc("/ws", frontendWS.Handler())
	mux.Handle("/", noCacheMiddleware(fs))

	addr := ":8081"
	log.Printf("HTTP服务器启动 %s", addr)
	log.Printf("前端页面: http://localhost:8081")
	log.Printf("WebSocket: ws://localhost:8081/ws")

	// 自动打开浏览器
	go func() {
		time.Sleep(500 * time.Millisecond)
		openBrowser("http://localhost:8081")
	}()
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("HTTP服务器失败: %v", err)
	}
}

// openBrowser 自动打开浏览器
func openBrowser(url string) {
	var cmd string
	var args []string
	cmd = "cmd"
	args = []string{"/c", "start", url}
	exec.Command(cmd, args...).Start()
}

// === 引擎控制 ===

func handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, eng.GetStatus())
}

func handleStart(w http.ResponseWriter, r *http.Request) {
	// 解析前端参数
	var body struct {
		Mode       string   `json:"mode"`
		Symbols    []string `json:"symbols"`
		ScanAll    bool     `json:"scanAll"` // [2026-09-03] 前端"全选"按钮置true=扫描全部模型合格币(scanTopN=0)
		Leverage   string   `json:"leverage"`
		MarginMode string   `json:"marginMode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	{
		// [2026-09-03] 扫描池解析:
		// - 默认(无symbols无scanAll): 模型PF>=1.4列表前200(scanTopN=200)
		// - 分类(pf14等): 前端传symbols子集, 白名单过滤(本就在名单内)
		// - 全选(scanAll=true): OKX全部可交易SWAP合约(实盘~453), 不过pf14白名单, scanTopN=0 扫全部
		modelSyms := loadModelPf14Symbols()
		scanTopN := 200
		pool := modelSyms
		if len(pool) == 0 {
			pool = cfg.Symbols
		}
		keepAll := false
		if body.ScanAll {
			if all := eng.GetAllSymbols(); len(all) > 0 {
				pool = all
			} else if len(body.Symbols) > 0 {
				pool = body.Symbols
			}
			scanTopN = 0
			keepAll = true
		} else if len(body.Symbols) > 0 {
			pool = body.Symbols
		}
		eng.UpdateSymbols(pool, keepAll)
		eng.SetScanTopN(scanTopN)
		log.Printf("[启动] 扫描池=%d币 scanTopN=%d (scanAll=%v)", len(pool), scanTopN, body.ScanAll)
		// 更新杠杆
		if body.Leverage != "" {
			eng.SetLeverage(body.Leverage)
		}
		log.Printf("[启动] mode=%s leverage=%s marginMode=%s symbols=%d",
			body.Mode, body.Leverage, body.MarginMode, len(body.Symbols))

		// 根据mode切换API Key
		if body.Mode == "live" && cfg.OKXReal.APIKey != "" {
			client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
			client.SetDemo(false)
			wsManager.SetDemo(false) // WS行情源必须和下单账户一致
			eng.SetClient(client)
			eng.SetDemoMode(false)
			eng.SyncBalance()
			// 切换实盘key后重新过滤币种（实盘live合约远多于模拟盘，之前用模拟盘client过滤会误杀）
			// [2026-09-05 修复] 优先用前端选择的币种(body.Symbols, 如Z1精选98):
			//   之前这里强制重置为pf14的200币, 把前端的分类选择覆盖掉了
			pool := body.Symbols
			if len(pool) == 0 {
				if ms := loadModelPf14Symbols(); len(ms) > 0 {
					pool = ms
				} else {
					pool = cfg.Symbols
				}
			}
			eng.UpdateSymbols(pool, false)
			eng.SetScanTopN(scanTopN) // 应用相同扫描上限(全选=0扫全部)
			log.Printf("[启动] 切换到实盘Key")
		} else if body.Mode == "demo" {
			// 模拟盘：优先用demo key，没有就用real key
			if cfg.OKX.APIKey != "" {
				client = okx.NewClient(cfg.OKX.APIKey, cfg.OKX.SecretKey, cfg.OKX.Passphrase, cfg.Proxy)
				client.SetDemo(true)
				log.Printf("[启动] 切换到模拟盘Key")
			} else if cfg.OKXReal.APIKey != "" {
				client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
				client.SetDemo(true)
				log.Printf("[启动] 无模拟盘Key，用实盘Key+模拟盘模式")
			}
			wsManager.SetDemo(true) // WS行情源必须和下单账户一致
			eng.SetClient(client)
			eng.SetDemoMode(true)
			eng.SyncBalance()
		}
	}
	if err := eng.Start(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"status": "started"})
}

func handleStop(w http.ResponseWriter, r *http.Request) {
	eng.Stop()
	writeJSON(w, map[string]interface{}{"status": "stopped"})
}

func handleLog(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"logs": eng.GetLogs()})
}

func handleScan(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"scanning": eng.IsRunning()})
}

func handleSignals(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"signals": []interface{}{}})
}

func handleUpdateSymbols(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Symbols []string `json:"symbols"`
		ScanAll bool     `json:"scanAll"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err == nil && len(body.Symbols) > 0 {
		eng.UpdateSymbols(body.Symbols, body.ScanAll)
	}
	writeJSON(w, map[string]interface{}{"status": "ok", "count": len(body.Symbols)})
}

func handleSwitchMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"` // "demo" or "live"
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}

	// 停止引擎
	if eng.IsRunning() {
		eng.Stop()
	}

	// 切换API Key
	if body.Mode == "demo" && cfg.OKX.APIKey != "" {
		client = okx.NewClient(cfg.OKX.APIKey, cfg.OKX.SecretKey, cfg.OKX.Passphrase, cfg.Proxy)
		client.SetDemo(true)
		wsManager.SetDemo(true) // WS行情源必须和下单账户一致
		eng.SetClient(client)
		eng.SetDemoMode(true)
		eng.SyncBalance()
		log.Printf("[模式切换] 切换到模拟盘")
	} else if body.Mode == "live" && cfg.OKXReal.APIKey != "" {
		client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
		client.SetDemo(false)
		wsManager.SetDemo(false) // WS行情源必须和下单账户一致
		eng.SetClient(client)
		eng.SetDemoMode(false)
		eng.SyncBalance()
		log.Printf("[模式切换] 切换到实盘")
	} else {
		writeJSON(w, map[string]interface{}{"error": "无效模式或缺少API Key"})
		return
	}

	writeJSON(w, map[string]interface{}{"status": "ok", "mode": body.Mode})
}

// === 账户 ===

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
		items = append(items, map[string]interface{}{
			"symbol":   p.Symbol,
			"side":     p.Side,
			"size":     p.Size,
			"avgPrice": p.AvgPrice,
			"upl":      p.UnrealizedPnl,
			"lever":    p.Leverage,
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
	stats["trade_pnl_pct"] = fmt.Sprintf("%.2f", pnl)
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
	trades := eng.GetExecutor().GetRecentTrades(50)
	if trades == nil {
		trades = []map[string]interface{}{}
	}
	writeJSON(w, map[string]interface{}{"trades": trades})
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

func handleTradeContract(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Symbol   string  `json:"symbol"`
		Side     string  `json:"side"` // buy/sell
		Size     float64 `json:"size"`
		Leverage int     `json:"leverage"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	// 设置杠杆
	if body.Leverage > 0 {
		client.SetLeverage(body.Symbol, fmt.Sprintf("%d", body.Leverage), "isolated")
	}
	// 下单
	szStr := fmt.Sprintf("%.0f", body.Size)
	result, err := client.PlaceOrder(body.Symbol, body.Side, "", "market", szStr, "")
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"status": "ok", "orderId": result.OrderID})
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
func handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	hasReal := cfg.OKXReal.APIKey != ""
	hasDemo := cfg.OKX.APIKey != ""
	writeJSON(w, map[string]interface{}{
		"needs_setup": !hasReal,
		"has_real":    hasReal,
		"has_demo":    hasDemo,
	})
}

// handleSetupKeys 保存用户填写的API Key
func handleSetupKeys(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RealAPIKey     string `json:"real_api_key"`
		RealSecretKey  string `json:"real_secret_key"`
		RealPassphrase string `json:"real_passphrase"`
		DemoAPIKey     string `json:"demo_api_key"`
		DemoSecretKey  string `json:"demo_secret_key"`
		DemoPassphrase string `json:"demo_passphrase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	if body.RealAPIKey == "" || body.RealSecretKey == "" || body.RealPassphrase == "" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": "实盘API Key、Secret Key、Passphrase必填"})
		return
	}
	configData, err := os.ReadFile("config.json")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]interface{}{"error": "读取配置文件失败"})
		return
	}
	var configMap map[string]interface{}
	if err := json.Unmarshal(configData, &configMap); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]interface{}{"error": "配置文件解析失败: " + err.Error()})
		return
	}
	if configMap["okx_real"] == nil {
		configMap["okx_real"] = map[string]interface{}{}
	}
	real := configMap["okx_real"].(map[string]interface{})
	real["api_key"] = body.RealAPIKey
	real["secret_key"] = body.RealSecretKey
	real["passphrase"] = body.RealPassphrase
	real["demo"] = false
	if body.DemoAPIKey != "" {
		if configMap["okx"] == nil {
			configMap["okx"] = map[string]interface{}{}
		}
		demo := configMap["okx"].(map[string]interface{})
		demo["api_key"] = body.DemoAPIKey
		demo["secret_key"] = body.DemoSecretKey
		demo["passphrase"] = body.DemoPassphrase
		demo["demo"] = true
	}
	out, _ := json.MarshalIndent(configMap, "", "  ")
	os.WriteFile("config.json", out, 0644)
	cfg, _ = config.Load("config.json")
	if cfg.OKXReal.APIKey != "" {
		client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
		client.SetDemo(false)
		wsManager.SetDemo(false) // WS行情源必须和下单账户一致
		eng.SetClient(client)
		eng.SetDemoMode(false)
		realClient = client // 余额显示也用实盘client
	}
	log.Printf("[设置] API Key已保存")
	writeJSON(w, map[string]interface{}{"status": "ok", "message": "API Key已保存，系统已切换到实盘模式"})
}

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
	writeJSON(w, map[string]interface{}{"status": "ok"})
}

// === 工具函数 ===

// sanitizeStackString [P2-5 Fix] 过滤堆栈中的敏感字符串（API Key/Secret/密码），防泄露到日志/stdout
func sanitizeStackString(stack string) string {
	replacer := strings.NewReplacer(
		"apiKey", "***",
		"secretKey", "***",
		"passphrase", "***",
		"OK-ACCESS-KEY", "***",
		"OK-ACCESS-SIGN", "***",
		"OK-ACCESS-PASSPHRASE", "***",
	)
	return replacer.Replace(stack)
}

func writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	json.NewEncoder(w).Encode(data)
}

// noCacheMiddleware 禁用静态文件缓存
func noCacheMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		next.ServeHTTP(w, r)
	})
}

var startTime = time.Now()

// loadModelPf14Symbols 读取模型筛选产出的 PF>=1.4 币种列表 (scripts/ml_v6_results/symbols_v6.json)
// [2026-08-31 修复] 引擎白名单改用模型348币, 不再用config硬编码200币(与模型交集仅151导致砍币)
func loadModelPf14Symbols() []string {
	// 从可执行文件所在目录回溯到 scripts/ml_v6_results/symbols_v6.json
	exePath, err := os.Executable()
	if err != nil {
		return nil
	}
	base := filepath.Dir(exePath) // quant-engine-go/
	candidates := []string{
		filepath.Join(base, "scripts", "ml_v6_results", "symbols_v6.json"),
		filepath.Join(base, "ml_v6_results", "symbols_v6.json"),
	}
	var data []byte
	for _, p := range candidates {
		if d, e := os.ReadFile(p); e == nil {
			data = d
			break
		}
	}
	if data == nil {
		return nil
	}
	var parsed struct {
		Pf14 []string `json:"pf14"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}
	return parsed.Pf14
}

// handleModelSymbols 暴露模型筛选的 PF>=1.4 权威币种列表(=symbols_v6.json pf14, 当前200币)。
// [2026-09-03] 前端"pf14/ML分类"从此拉取, 保证与后端扫描池一致(单一数据源), 不再读旧的 smart_coins.json(117币)。
func handleModelSymbols(w http.ResponseWriter, r *http.Request) {
	syms := loadModelPf14Symbols()
	if syms == nil {
		syms = []string{}
	}
	writeJSON(w, map[string]interface{}{"symbols": syms, "count": len(syms), "source": "symbols_v6.json"})
}
