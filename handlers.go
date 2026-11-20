package main

import (
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"time"
	"os"
	"quant-engine/config"
	"quant-engine/engine"
	"quant-engine/okx"
	"quant-engine/signal"
	"strings"
	"sync"
)



var (
	eng        *engine.Engine
	cfg        *config.Config
	client     *okx.Client
	realClient *okx.Client
	wsManager  *engine.WSManager
	frontendWS *engine.FrontendWSServer
	lrEng      *signal.LREngine
	logBuffer  []string
	logMu      sync.Mutex
)
func handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, eng.GetStatus())
}

// handleShadow 观察模式影子账户快照(只读): 权益/浮动/保证金/累计 + 逐仓明细。
// [2026-10-29] 前端重做需要结构化数据, 免得再去正则解析 [影子账户] 日志行。
func handleShadow(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, eng.ShadowReportJSON())
}

// handlePositionsReport 账户+持仓总快照(影子/实盘同一套前端字段, 前端主数据源)。
func handlePositionsReport(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, eng.PositionsReportJSON())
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
		// [2026-09-21 P0-2] LR 模式: 币池必须恒为冠军全量 (cfg.Symbols 已被 LR 接线段
		//   替换为 pack 全量 419 币)。放在 ScanAll/Symbols 分支之后以覆盖前端选择:
		//   老逻辑(pf14前200 + scanTopN=200)会把 419 砍成 200, 后 219 币静默不评估;
		//   scanAll 又会扩成 OKX 全部 ~453 合约 — 两种都偏离训练池。
		if lrEng != nil {
			pool = cfg.Symbols
			scanTopN = 0
			keepAll = false
		}
		// [2026-09-28] UpdateSymbols 加 10s 超时: 内含 WS Stop+Start 网络调用, 堵时卡死 handleStart
		updDone := make(chan struct{}, 1)
		go func() {
			defer func() { updDone <- struct{}{} }()
			eng.UpdateSymbols(pool, keepAll)
		}()
		select {
		case <-updDone:
		case <-time.After(10 * time.Second):
			logWarn("handlers", "UpdateSymbols 10s 超时, 继续启动")
		}
		eng.SetScanTopN(scanTopN)
		logInfo("handlers", "[启动] 扫描池=%d币 scanTopN=%d (scanAll=%v)", len(pool), scanTopN, body.ScanAll)
		// 更新杠杆
		if body.Leverage != "" {
			// [2026-09-28] 加 5s 超时: 网络调用可能堵
			lvDone := make(chan struct{}, 1)
			go func() {
				defer func() { lvDone <- struct{}{} }()
				eng.SetLeverage(body.Leverage)
			}()
			select {
			case <-lvDone:
			case <-time.After(5 * time.Second):
			}
		}
		log.Printf("[启动] mode=%s leverage=%s marginMode=%s symbols=%d",
			body.Mode, body.Leverage, body.MarginMode, len(body.Symbols))

		// 根据mode切换API Key
		if body.Mode == "live" && cfg.OKXReal.APIKey != "" {
			client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
			client.SetDemo(false)
			wsManager.SetDemo(false)
			eng.SetClient(client)
			eng.SetDemoMode(false)
			// [2026-09-28] SyncBalance 加 5s 超时, 防止网络堵时卡死 handleStart
			balDone := make(chan struct{}, 1)
			go func() {
				defer func() { balDone <- struct{}{} }()
				eng.SyncBalance()
			}()
			select {
			case <-balDone:
			case <-time.After(5 * time.Second):
			}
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
			// [2026-09-21 P0-2] LR 模式: 实盘切换同样不得覆盖冠军全池 (scanTopN 已在上处置 0)
			if lrEng != nil {
				pool = cfg.Symbols
			}
			// [2026-09-28] 同样加 10s 超时
			updDone2 := make(chan struct{}, 1)
			go func() {
				defer func() { updDone2 <- struct{}{} }()
				eng.UpdateSymbols(pool, false)
			}()
			select {
			case <-updDone2:
			case <-time.After(10 * time.Second):
			}
			eng.SetScanTopN(scanTopN) // 应用相同扫描上限(全选=0扫全部)
			logInfo("handlers", "[启动] 切换到实盘Key")
		} else if body.Mode == "demo" {
			// 模拟盘：优先用demo key，没有就用real key
			if cfg.OKX.APIKey != "" {
				client = okx.NewClient(cfg.OKX.APIKey, cfg.OKX.SecretKey, cfg.OKX.Passphrase, cfg.Proxy)
				client.SetDemo(true)
				logInfo("handlers", "[启动] 切换到模拟盘Key")
			} else if cfg.OKXReal.APIKey != "" {
				client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
				client.SetDemo(true)
				logInfo("handlers", "[启动] 无模拟盘Key，用实盘Key+模拟盘模式")
			}
			wsManager.SetDemo(true) // WS行情源必须和下单账户一致
			eng.SetClient(client)
			eng.SetDemoMode(true)
			balDone2 := make(chan struct{}, 1)
			go func() {
				defer func() { balDone2 <- struct{}{} }()
				eng.SyncBalance()
			}()
			select {
			case <-balDone2:
			case <-time.After(5 * time.Second):
			}
		}
	}
	// [2026-10-29] 幂等: 已在运行且模式相同 = 直接返回成功, 不再 400。
	//   原行为: Start() 返回"引擎已在运行" -> 400 -> 前端弹"启动失败",
	//   但用户往往只是 10-20s 等待中又点了一次(updateSymbols 10s 超时拖慢), 属误报。
	if eng.IsRunning() {
		cur := "live"
		if eng.IsDemo() {
			cur = "demo"
		}
		want := body.Mode
		if want == "" {
			want = cur
		}
		if want == cur {
			writeJSON(w, map[string]interface{}{"status": "already_running", "mode": cur})
			return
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
		// [2026-09-21 P0-2] LR 模式: 此 API 也会改池 → 拒绝, 保持冠军全池
		if lrEng != nil {
			logWarn("handlers", "[LR] 忽略改池请求(%d币): LR 模式币池恒为冠军全量 %d 币", len(body.Symbols), len(cfg.Symbols))
		} else {
			// [2026-09-28] 加 10s 超时: 内含 WS Stop+Start 网络调用
			updDone := make(chan struct{}, 1)
			go func() {
				defer func() { updDone <- struct{}{} }()
				eng.UpdateSymbols(body.Symbols, body.ScanAll)
			}()
			select {
			case <-updDone:
			case <-time.After(10 * time.Second):
				logWarn("handlers", "handleUpdateSymbols 10s 超时, 继续响应")
			}
		}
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
		// [2026-09-28] SyncBalance 加 5s 超时
		balDone := make(chan struct{}, 1)
		go func() {
			defer func() { balDone <- struct{}{} }()
			eng.SyncBalance()
		}()
		select {
		case <-balDone:
		case <-time.After(5 * time.Second):
		}
		logInfo("handlers", "[模式切换] 切换到模拟盘")
	} else if body.Mode == "live" && cfg.OKXReal.APIKey != "" {
		client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
		client.SetDemo(false)
		wsManager.SetDemo(false) // WS行情源必须和下单账户一致
		eng.SetClient(client)
		eng.SetDemoMode(false)
		// [2026-09-28] SyncBalance 加 5s 超时
		balDone := make(chan struct{}, 1)
		go func() {
			defer func() { balDone <- struct{}{} }()
			eng.SyncBalance()
		}()
		select {
		case <-balDone:
		case <-time.After(5 * time.Second):
		}
		logInfo("handlers", "[模式切换] 切换到实盘")
	} else {
		writeJSON(w, map[string]interface{}{"error": "无效模式或缺少API Key"})
		return
	}

	writeJSON(w, map[string]interface{}{"status": "ok", "mode": body.Mode})
}

// === 账户 ===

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
	// [2026-11-20 P1-12] 写读同一路径: 旧实现写走 CWD 裸名、读走 exeRelative ——
	// Linux VPS(systemd cwd=≠exe 目录)下写读两个文件, API/config 修改静默丢失或回滚
	// (Windows 双击 cwd==exe 目录碰巧一致)。写失败必须告警(旧实现吞错)。
	cfgPath := exeRelative("config.json")
	if werr := os.WriteFile(cfgPath, out, 0600); werr != nil { // [2026-09-13 P0-7 审计修复] 0644->0600: 文件含实盘 secret_key/passphrase, 0644 本机其他用户可读
		log.Printf("[配置] config.json 保存失败 %s: %v", cfgPath, werr)
	}
	cfg, _ = config.Load(cfgPath)
	if cfg.OKXReal.APIKey != "" {
		client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
		client.SetDemo(false)
		wsManager.SetDemo(false) // WS行情源必须和下单账户一致
		eng.SetClient(client)
		eng.SetDemoMode(false)
		realClient = client // 余额显示也用实盘client
	}
	logInfo("handlers", "[设置] API Key已保存")
	writeJSON(w, map[string]interface{}{"status": "ok", "message": "API Key已保存，系统已切换到实盘模式"})
}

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

// exeRelative [2026-09-12 P0-8修复] 解析为可执行文件目录下的路径。
// 原代码混用: config.json / trades.db / engine.log 用「当前工作目录」,
// symbols_v6.json 却用「exe 目录」。从别的目录启动(计划任务、快捷方式起始位置、
// 或 bash 里 cd 到别处再 start) 会在那处**静默新建空库** —— 历史成交丢失、
// PF/胜率归零、读到另一份配置, 且完全无告警。
// 策略: 优先 exe 目录(已在则用), 否则回退当前目录(保持旧行为), 两者都无则落到 exe 目录。
func handleModelSymbols(w http.ResponseWriter, r *http.Request) {
	syms := loadModelPf14Symbols()
	if syms == nil {
		syms = []string{}
	}
	writeJSON(w, map[string]interface{}{"symbols": syms, "count": len(syms), "source": "symbols_v6.json"})
}

// handleWatchdogLog [2026-09-29] 代理看门狗事件 → 引擎日志流(命令行窗口+engine.log+前端面板三处同显)。
// 仅限本机 POST; 4KB 上限防滥用; 引擎侧零状态, 看门狗挂了不影响引擎。
func handleWatchdogLog(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if host != "127.0.0.1" && host != "::1" {
		http.Error(w, "forbidden", 403)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		http.Error(w, "empty", 400)
		return
	}
	log.Printf("[看门狗] %s", msg) // 走引擎统一日志: 命令行圆点+engine.log+前端广播
	w.WriteHeader(http.StatusNoContent)
}


