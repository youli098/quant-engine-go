package engine

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// Engine 量化引擎主类
type Engine struct {
	mu                  sync.RWMutex
	running             bool
	client              *okx.Client
	frontendWS          *FrontendWSServer
	ws                  *WSManager
	sigEngine           *signal.Engine
	strategyRouter      *signal.StrategyRouter // 策略路由器(根据市场状态选策略)
	executor            *trade.Executor
	symbols             []string
	allSymbols          []string // OKX全量可交易SWAP合约(实盘~453), 前端"全选"扫描全部币用
	maxPos              int
	leverage            int
	fee                 float64
	marginPerPosPct     float64 // 每仓目标保证金占总权益比例（config: margin_per_pos_pct）
	maxAccountLeverage  float64 // 全账户名义值/权益 上限（config: max_account_leverage）
	wsCandidateLimit    int     // WS候选订阅上限(config: ws_candidate_limit, 默认120, 单IP推流安全区)
	paperBalBits        uint64  // 存储float64的bit pattern,用atomic读写(可用余额)
	totalEqBits         uint64  // 存储float64的bit pattern,用atomic读写(总权益=可用+已锁保证金)
	logs                []string
	maxLogs             int
	onLog               func(string)
	Version             string                  // [2026-08-14 版本标识] 启动后由git describe填充, 写入trades.db区分版本数据
	lastWasFull         bool                    // 仓位满日志去重: 仅状态变化时打印
	warmupCache         map[string][]okx.Candle // K线预热缓存（4H，用于regime分类和fallback）
	_warmupCacheMu      sync.RWMutex            // 缓存读写锁
	_warmupCacheTs      int64                   // 缓存最后更新时间戳
	cache5m             map[string][]okx.Candle // 5m K线缓存（入场信号用）
	lastFallbackRound   int64                   // 全局兜底冷却时间戳(Unix秒, atomic用)
	_cache5mMu          sync.RWMutex
	_cache5mTs          int64
	cache1H             map[string][]okx.Candle // 1H K线缓存（方向判断用, 与回测器 cDir=c1 同源: recentUp/Down 走1H闭合）
	_cache1HMu          sync.RWMutex
	_cache1HTs          int64
	cache15m            map[string][]okx.Candle // 15m K线缓存（方向过滤用, 回测最优DIR=15m）
	_cache15mMu         sync.RWMutex
	_cache15mTs         int64
	_instrumentsCache   []okx.Instrument // 合约规则缓存
	_instrumentsCacheTs int64            // 缓存时间戳
	_lastPosSync        int64
	_lastMainLoopBeat   int64 // 主循环心跳时间戳
	_monitorCycle       int
	_scanning           int32 // 原子标志：scanCycle是否正在运行（防止重入堆积）
	_checkingL1         int32 // 原子标志：checkL1Stops是否正在运行（防止重入堆积）
	_checkingPin        int32 // 原子标志：checkPinProtection是否正在运行（防止重入堆积）
	_broadcasting       int32 // 原子标志：broadcastPrices是否正在运行（防止重入堆积）
	_monitorStarted     int32 // 原子标志：monitorPipeline是否正在运行（防重入）
	_refreshingCache    int32 // 原子标志：refreshWarmupCache是否正在运行（防止重入堆积）
	// 【P0修复 2026-08-11】5m/1H/15m 缓存刷新各自的重入守卫。
	// 原因：主循环每 cycle%12（=24秒）无条件 `go refreshCacheGeneric` 三次，
	// 而单次刷新要为 427 个币各起一个 goroutine 全部排队在 apiSem(容量12)+
	// 公开限流桶(8.3 req/s) 上，实测一轮需 ~51 秒、三轮叠加 ~154 秒 >> 24 秒触发间隔。
	// 结果每 24 秒净积压 ~1281 个 goroutine（实测 46/秒，30 分钟涨到 6.6 万、内存 728MB）。
	// warmupCache(L398)本来就有 CAS 守卫，这三个是遗漏。
	_refreshing5m    int32                 // 原子标志：5m缓存刷新是否正在运行
	_refreshing1H    int32                 // 原子标志：1H缓存刷新是否正在运行
	_refreshing15m   int32                 // 原子标志：15m缓存刷新是否正在运行
	_scanOffset      int                   // 分批扫描偏移量
	_scanBatchSize   int                   // 每批扫描币种数
	scanTopN         int                   // [2026-09-03] 扫描池上限: 默认200(取模型列表PF前200), 0=扫描全部(前端全选按钮)
	signalCooldown   map[string]int64      // 信号冷却: 币种→下次允许重新生成信号的时间戳(Unix秒)。因杠杆刹车等未开仓的币短期不再重复EvaluateMTF(防刷屏+省算力)
	signalCooldownMu sync.RWMutex          // 保护signalCooldown并发读写(Phase1并行goroutine读 + 开仓循环写)
	lastOpenTime     time.Time             // 上次持仓同步时间
	regimeEngine     *RegimeEngine         // 市场状态分类器
	peakEquity       uint64                // 滚动7天最高权益(bit pattern, atomic)
	peakResetBits    int64                 // peak最后一次重置时间(unix秒), 满7天重置避免永久贴地板
	monitor          *Monitor              // 实时监控告警
	portfolioRisk    *PortfolioRiskManager // 组合级风险管理器
	demoMode         int32                 // 1=模拟盘 0=实盘（atomic，GetStatus 要读真实值而非写死"live"）
	apiSem           chan struct{}         // 全局API并发信号量(三个缓存刷新共享,避免叠加限流)
	apiSem5m         chan struct{}         // [P1-3 Fix] 5m缓存独立信号量(6槽)
	apiSem1H         chan struct{}         // [P1-3 Fix] 1H缓存独立信号量(6槽)
	apiSem15m        chan struct{}         // [P1-3 Fix] 15m缓存独立信号量(6槽)
	// WS价格冻结检测(方案D): Timestamp在走但Price不更新(假活跃/冻结)
	// 正常币Price每秒微小波动, lastPrice会持续更新; 冻结币Price卡死, lastChange停滞
	wsFreezeMu         sync.Mutex
	wsPriceLastValue   map[string]float64 // symbol → 上次见到的WS价格
	wsPriceLastChange  map[string]int64   // symbol → 最后价格变化unix时间戳
	openedSinceStart   map[string]bool    // 主循环启动后开过仓的币种集合（防启动goroutine误杀）
	openedSinceStartMu sync.Mutex         // 保护openedSinceStart并发读写
	recentCloses       map[string]int64   // 最近平仓的币种 → 时间戳（防幽灵仓重新导入）
	recentClosesMu     sync.Mutex         // 保护recentCloses
	// 实时数据缓存 (用于ML特征)
	realtimeDataMu sync.RWMutex
	realtimeData   map[string]struct {
		fundingRate float64
		obi         float64
	}
}

const (
	minMarginPerPos = 0.10 // 单仓最低保证金（低于此值不开仓）
	minNotional     = 5.0  // 单仓最低名义价值（低于此值不够覆盖手续费）
)

// getDynamicMaxPos 根据余额动态调整仓位数
// 每仓最低$1.5（OKX开仓实际最低门槛，含滑点后）
// 用totalEq（总权益）而非paperBal（可用余额）算仓位数
// 因为paperBal会被已锁保证金压低，导致仓位数算少了
// 下限不低于当前持仓数（防止余额下降后引擎罢工）
func (e *Engine) getDynamicMaxPos() int {
	bal := e.getTotalEq()
	if bal <= 0 {
		bal = e.getPaperBal()
	}
	// maxPos = min(上限, floor(总权益*0.95 / 1.5))
	dyn := int(bal * 0.95 / 1.5)
	if dyn > e.maxPos {
		dyn = e.maxPos
	}
	if dyn < 1 {
		dyn = 1 // 至少1仓
	}
	// ⚠️ 已删除棘轮机制：不再因当前持仓数超标就抬高上限
	// 旧逻辑 if dyn < currentPos { dyn = currentPos } 导致：
	// 持仓数超过max_positions后，上限被拉到当前值，限制形同虚设（如max=4却开了5仓）。
	// 删除后：余额下降→dyn降低→remainingSlots为负→停止开新仓，不影响已有持仓监控。
	return dyn
}

// paperBal原子读写（多goroutine安全）- 可用余额
func (e *Engine) getPaperBal() float64 {
	return math.Float64frombits(atomic.LoadUint64(&e.paperBalBits))
}
func (e *Engine) setPaperBal(v float64) {
	atomic.StoreUint64(&e.paperBalBits, math.Float64bits(v))
}

// totalEq原子读写 - 总权益(可用+已锁保证金)
func (e *Engine) getTotalEq() float64 {
	return math.Float64frombits(atomic.LoadUint64(&e.totalEqBits))
}
func (e *Engine) setTotalEq(v float64) {
	atomic.StoreUint64(&e.totalEqBits, math.Float64bits(v))
}

// New 创建引擎
func New(client *okx.Client, ws *WSManager, sigEngine *signal.Engine, executor *trade.Executor, symbols []string, maxPos, leverage int, fee float64, marginPerPosPct, maxAccountLeverage float64, wsCandidateLimit int) *Engine {
	if marginPerPosPct <= 0 {
		marginPerPosPct = 0.20
	}
	if maxAccountLeverage <= 0 {
		maxAccountLeverage = 12.0
	}
	if wsCandidateLimit <= 0 {
		wsCandidateLimit = 120
	}
	e := &Engine{
		client:             client,
		ws:                 ws,
		sigEngine:          sigEngine,
		strategyRouter:     signal.NewStrategyRouter(sigEngine),
		executor:           executor,
		symbols:            symbols,
		maxPos:             maxPos,
		leverage:           leverage,
		fee:                fee,
		marginPerPosPct:    marginPerPosPct,
		maxAccountLeverage: maxAccountLeverage,
		wsCandidateLimit:   wsCandidateLimit,
		scanTopN:           200, // [2026-09-03] 默认扫描模型列表PF前200(全选时置0扫全部)
		maxLogs:            500,
		warmupCache:        make(map[string][]okx.Candle),
		cache5m:            make(map[string][]okx.Candle),
		cache1H:            make(map[string][]okx.Candle),
		cache15m:           make(map[string][]okx.Candle),
		regimeEngine:       NewRegimeEngine(120),      // 每10分钟更新市场状态
		portfolioRisk:      NewPortfolioRiskManager(), // 组合级风险管理
		monitor:            NewMonitor(),              // 实时监控告警
		apiSem:             make(chan struct{}, 12),   // 全局API并发12(5m+1H+4H共享,防限流)
		apiSem5m:           make(chan struct{}, 6),    // [P1-3 Fix] 5m缓存独立信号量(6槽)
		apiSem1H:           make(chan struct{}, 6),    // [P1-3 Fix] 1H缓存独立信号量(6槽)
		apiSem15m:          make(chan struct{}, 6),    // [P1-3 Fix] 15m缓存独立信号量(6槽)
		wsPriceLastValue:   make(map[string]float64),
		wsPriceLastChange:  make(map[string]int64),
		signalCooldown:     make(map[string]int64),
		openedSinceStart:   make(map[string]bool),
		recentCloses:       make(map[string]int64),
		realtimeData: make(map[string]struct {
			fundingRate float64
			obi         float64
		}),
		Version: "unknown", // [2026-08-14 版本标识] 启动后由git describe填充, 写入trades.db
	}
	// [2026-09-03] 拉一次OKX全量可交易SWAP合约(实盘~453), 供前端"全选"扫描全部币
	// 不受pf14白名单限制; demo模式下 tradable过滤会砍回模拟盘(~172)
	if insts, ierr := client.GetTradableSymbolsLive("SWAP"); ierr == nil && len(insts) > 0 {
		all := make([]string, 0, len(insts))
		for s := range insts {
			all = append(all, s)
		}
		e.allSymbols = all
	} else {
		e.allSymbols = symbols // 兜底: 拉取失败用config币种
	}

	// 平仓后自动同步余额
	e.executor.SetOnCloseSync(func() { e.SyncBalance() })
	e.executor.SetOnCloseLog(func(msg string) { e.addLog(msg) })
	return e
}

// Start 启动引擎
func (e *Engine) Start() error {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return fmt.Errorf("引擎已在运行")
	}
	e.running = true
	e.mu.Unlock()

	// [2026-08-14 版本标识] 启动时探测git tag写入trades.db, 区分不同版本交易数据
	if out, err := exec.Command("git.exe", "describe", "--tags", "--always").Output(); err == nil {
		v := strings.TrimSpace(string(out))
		if v != "" {
			e.Version = v
		}
	} else if out, err2 := exec.Command("git", "describe", "--tags", "--always").Output(); err2 == nil {
		v := strings.TrimSpace(string(out))
		if v != "" {
			e.Version = v
		}
	} else {
		e.Version = "unknown"
		log.Printf("[版本] git describe失败(err=%v), 版本标识设为unknown", err)
	}
	e.executor.SetVersion(e.Version)
	log.Printf("[版本] 引擎版本标识: %s (写入trades.db)", e.Version)

	// 同步余额
	bal, err := e.client.GetBalance()
	if err != nil {
		log.Printf("[引擎] 余额查询失败: %v", err)
	} else {
		for _, d := range bal.Details {
			if d.Ccy == "USDT" {
				e.setPaperBal(d.AvailBal)
				e.setTotalEq(d.Eq) // 用USDT权益，不用全币种总权益
			}
		}
	}

	// 同步持仓（先清空本地记录，防止幽灵持仓）
	e.executor.ClearPositions()

	// [2026-08-17 修复] 主循环立即启动，所有清理/预热异步执行
	// 原逻辑：同步遍历431币撤单+撤OCO（OKX限流下需几分钟），主循环被阻塞
	posSynced := make(chan struct{})
	e.addLog("[启动] 即将启动主循环 goroutine")
	go func() {
		defer func() {
			if r := recover(); r != nil {
				buf := make([]byte, 4096)
				n := runtime.Stack(buf, false)
				log.Printf("[主循环PANIC] %v\n%s", r, buf[:n])
			}
		}()
		<-posSynced
		e.addLog("[启动] 持仓同步完成，主循环 goroutine 已启动")
		e.mainLoop()
	}()

	// 异步：取消残留挂单 + OCO + 同步持仓 + 回填algoId
	go func() {
		cancelled := 0
		for _, s := range e.symbols {
			if pend, perr := e.client.GetPendingOrders(s); perr == nil {
				for _, ord := range pend {
					if ordId, ok := ord["ordId"].(string); ok && ordId != "" {
						if _, cerr := e.client.CancelOrder(s, ordId); cerr == nil {
							cancelled++
						}
					}
				}
			}
		}
		if cancelled > 0 {
			e.addLog(fmt.Sprintf("[启动] 已取消%d个上一轮残留挂单(释放锁定保证金)", cancelled))
		}

		algoCancelled := 0
		livePosSyms := make(map[string]bool)
		livePosOK := false
		if livePos, lerr := e.client.GetPositions("SWAP"); lerr == nil {
			livePosOK = true
			for _, lp := range livePos {
				if lp.Symbol != "" {
					livePosSyms[lp.Symbol] = true
				}
			}
		}
		for _, s := range e.symbols {
			if !livePosOK {
				break
			}
			if algos, aerr := e.client.GetPendingProtectAlgos(s); aerr == nil {
				for _, algo := range algos {
					algoId, _ := algo["algoId"].(string)
					if algoId == "" {
						continue
					}
					if livePosSyms[s] {
						continue
					}
					// 【P1修复】启动后主循环新开的仓，不在livePos快照里（竞态）
					// 如果openedSinceStart里有这个币，说明是主循环刚开的，不能当孤儿删
					e.openedSinceStartMu.Lock()
					opened := e.openedSinceStart[s]
					e.openedSinceStartMu.Unlock()
					if opened {
						continue
					}
					if cerr := e.client.CancelAlgos(algoId, s); cerr == nil {
						algoCancelled++
					}
				}
			}
		}
		if algoCancelled > 0 {
			e.addLog(fmt.Sprintf("[启动] 已取消%d个上一轮残留OCO保护单(孤儿algo单)", algoCancelled))
		}

		e.executor.SyncFromOKX()
		close(posSynced) // 通知主循环可以启动了

		// [2026-08-20 P1修复] 启动对账：扫描本地 Filled&&AlgoID=="" 的仓位，
		// 先查交易所是否已有保护单(有则回填AlgoID)，没有则启动goroutine补挂OCO。
		// 跳过 SyncFromOKX 已启动 goroutine 的仓位(OCOManaging=true)。
		go func() {
			time.Sleep(2 * time.Second) // 等 SyncFromOKX goroutine 先跑一轮
			e.mu.RLock()
			var toReconcile []string
			for sym, pos := range e.executor.GetPositions() {
				if pos.Filled && pos.AlgoID == "" && !pos.OCOManaging {
					toReconcile = append(toReconcile, sym)
				}
			}
			e.mu.RUnlock()
			for _, sym := range toReconcile {
				if algos, aerr := e.client.GetPendingProtectAlgos(sym); aerr == nil && len(algos) > 0 {
					if id, ok := algos[0]["algoId"].(string); ok && id != "" {
						e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.AlgoID = id })
						continue
					}
				}
				// 交易所没保护单，启动 goroutine 补挂 OCO
				e.mu.RLock()
				pos, ok := e.executor.GetPositions()[sym]
				e.mu.RUnlock()
				if !ok {
					continue
				}
				log.Printf("[启动对账] %s 无保护单, 启动补挂OCO goroutine", sym)
				if algoID, _ := e.executor.PlaceOCOWithPrice(sym, pos.Side, pos.Size, pos.StopLoss, pos.TakeProfit); algoID != "" {
					e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.AlgoID = algoID })
					log.Printf("[启动对账] %s 补挂OCO成功 algoId=%s", sym, algoID)
				} else {
					log.Printf("[启动对账] %s 补挂OCO失败, 交看门狗", sym)
					e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.NeedsStopGuard = true })
				}
			}
		}()

		for sym := range livePosSyms {
			if algos, aerr := e.client.GetPendingProtectAlgos(sym); aerr == nil && len(algos) > 0 {
				if id, ok := algos[0]["algoId"].(string); ok && id != "" {
					e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.AlgoID = id })
				}
			}
		}
	}()

	// 异步：5m K线预热 + 分类
	e.addLog(fmt.Sprintf("[预热] 开始异步拉取%d个币种5m K线...", len(e.symbols)))
	go func() {
		var warmMu sync.Mutex
		warmed := 0
		batchSize := 10 // [2026-08-23] 20->10 降低OKX限流概率(83币预热曾掉48%)
		validSymbols := make([]string, 0)
		// [2026-08-19 Fix] 快照 e.symbols，避免迭代期间被 UpdateSymbols 修改导致越界/遗漏
		e.mu.RLock()
		warmSyms := make([]string, len(e.symbols))
		copy(warmSyms, e.symbols)
		e.mu.RUnlock()
		for i := 0; i < len(warmSyms); i += batchSize {
			end := i + batchSize
			if end > len(warmSyms) {
				end = len(warmSyms)
			}
			var wg sync.WaitGroup
			batchSyms := warmSyms[i:end]
			for _, sym := range batchSyms {
				wg.Add(1)
				go func(s string) {
					defer wg.Done()
					candles5m, err := e.client.GetCandles(s, "5m", 300)
					if err != nil || len(candles5m) == 0 {
						return // 5m 拉不到 -> 本轮不预热(后台 refresh 补齐)
					}
					// [2026-09-03] 41维落地: warmupCache 必须是4H(多周期特征 f[39]/f[40] 用)。
					// 启动即拉4H写入, 避免原"误写5m + 靠10min refreshWarmupCache纠正"的~10min错周期窗口。
					candles4H, err4 := e.client.GetCandles(s, "4H", 300)
					e._warmupCacheMu.Lock()
					if err4 == nil && len(candles4H) > 0 {
						e.warmupCache[s] = candles4H
					} else {
						// 4H 失败兜底: 写5m, 避免 hasCache=false 导致该币整轮跳过(10min后纠正)
						e.warmupCache[s] = candles5m
					}
					e._warmupCacheMu.Unlock()
					warmMu.Lock()
					warmed++
					validSymbols = append(validSymbols, s)
					warmMu.Unlock()
				}(sym)
			}
			wg.Wait()
			if i+batchSize < len(e.symbols) {
				time.Sleep(800 * time.Millisecond) // [2026-08-23] 500->800ms
			}
		}
		// [2026-08-23 修复] 预热失败不再删币。
		//
		// 旧逻辑 e.symbols = validSymbols 把 GetCandles 失败的币全当"合约不存在"删掉，
		// 但失败主因是 OKX 限流(83币并发拉K线, batchSize=20 仍会触发)，不是合约缺失。
		// 实测: 83币白名单预热后只剩43个(掉了48%)，而 WS 行情 price_cache_count=130 正常，
		// 证明那40个币是活的、只是这一次拉K线超时。
		//
		// 新逻辑: 保留全部 symbols。缺K线的币由 refreshCacheGeneric(5m/1H/15m) 后台补齐，
		// scanCycle 里 EvaluateStrategy 遇到 len(candles)<30 会自然跳过，不会误开仓。
		if len(validSymbols) < len(warmSyms) {
			e.addLog(fmt.Sprintf("[预热] %d/%d 拉到5m K线, 其余%d个由后台缓存刷新补齐(不剔除)",
				len(validSymbols), len(warmSyms), len(warmSyms)-len(validSymbols)))
		} else {
			e.addLog(fmt.Sprintf("[预热] 完成: %d/%d个币种", len(validSymbols), len(warmSyms)))
		}
		_ = warmed
	}()

	// 异步：5m缓存刷新（ML信号主路径用5m）。注意：1H 刷新在下一行重新激活（41维 f[35..38] 需要1H行情），不要因"ML路径只用5m"而停掉它。
	go e.refreshCacheGeneric("5m", e.cache5m, &e._cache5mMu, &e._cache5mTs)
	// [2026-09-03] 41维落地: 重新激活 1H 缓存填充(cache1H 此前因"ML路径不用"被停拉取,
	// 但41维 f[35..38] 需要 1H 行情)。先做一次初始填充, 后续由下方定时器每轮刷新。
	go e.refreshCacheGeneric("1H", e.cache1H, &e._cache1HMu, &e._cache1HTs)
	e.addLog("[缓存] 5m/1H/15m K线预热完成（异步后台刷新）")

	// 启动WS
	e.mu.RLock()
	allSyms := make([]string, len(e.symbols))
	copy(allSyms, e.symbols)
	e.mu.RUnlock()
	var wsSymbols []string
	for _, s := range allSyms {
		if strings.Contains(s, "SWAP") {
			wsSymbols = append(wsSymbols, s)
		} else if strings.Contains(s, "-USDT") {
			wsSymbols = append(wsSymbols, s+"-SWAP")
		} else {
			wsSymbols = append(wsSymbols, s)
		}
	}
	e.ws.Start(wsSymbols, func(sym string, md *MarketData) {
		if pos := e.executor.GetPosition(sym); pos != nil {
			// [2026-08-23 修复] 止盈/止损检查必须用防冻结的新鲜价。
			// 之前直接用 md.Price：若该币 WS ticker 停推导致价格冻结(如 ADBE 卡 277.21
			// 而 REST 现价 297.2)，会误判瞬间盈利/亏损 → "刚开仓就平仓"或"该止损不止损"。
			// 改用 freshPrice(WS 冻结检测 + REST 兜底)，与开仓路径一致。
			// onUpdate 由 go 协程调用(ws_manager.go)，REST 兜底不阻塞 WS 读循环。
			fresh := e.freshPrice(sym)
			if fresh != nil && fresh.Price > 0 {
				posCopy := *pos
				e.checkPositionPrice(&posCopy, fresh.Price)
			}
		}
	})

	// 看门狗
	go e.watchdog()

	// 内存监控
	go e.memoryMonitor()

	return nil
}

// Stop 停止引擎
func (e *Engine) Stop() {
	e.mu.Lock()
	e.running = false
	e.mu.Unlock()
	e.ws.Stop()
	e.addLog("引擎已停止")
}

// mainLoop 主循环
func (e *Engine) mainLoop() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[主循环PANIC] %v，10秒后重启主循环", r)
			time.Sleep(10 * time.Second)
			if e.running {
				go e.mainLoop()
			}
		}
	}()
	cycle := 0
	for {
		atomic.StoreInt64(&e._lastMainLoopBeat, time.Now().Unix())
		e.mu.RLock()
		if !e.running {
			e.mu.RUnlock()
			return
		}
		e.mu.RUnlock()

		cycle++

		// 扫描信号
		t0 := time.Now()
		e.scanCycle()
		scanMs := time.Since(t0).Milliseconds()

		// 监控告警检查（同步，轻量操作）
		if e.monitor != nil {
			e.monitor.SyncFromEngine(e)
			alerts := e.monitor.CheckAlerts()
			if len(alerts) > 0 {
				e.monitor.BroadcastAlerts(e.frontendWS, alerts)
			}
		}

		// 插针保护检查（异步，不阻塞主循环，CAS防重入）
		go func() {
			if !atomic.CompareAndSwapInt32(&e._checkingPin, 0, 1) {
				return // 上一轮还没跑完，跳过
			}
			defer atomic.StoreInt32(&e._checkingPin, 0)
			e.checkPinProtection()
		}()

		// 广播价格到前端WS（异步，不阻塞主循环，CAS防重入）
		go func() {
			if !atomic.CompareAndSwapInt32(&e._broadcasting, 0, 1) {
				return // 上一轮还没跑完，跳过
			}
			defer atomic.StoreInt32(&e._broadcasting, 0)
			e.broadcastPrices()
		}()
		// L1止损/止盈独立检查（异步，不阻塞主循环，CAS防重入）
		go func() {
			if !atomic.CompareAndSwapInt32(&e._checkingL1, 0, 1) {
				return // 上一轮还没跑完，跳过
			}
			defer atomic.StoreInt32(&e._checkingL1, 0)
			e.checkL1Stops()
		}()

		// [2026-08-13 B落地] 实时平仓评分器数据管线(独立goroutine, 500ms拉实时上下文)
		if atomic.CompareAndSwapInt32(&e._monitorStarted, 0, 1) {
			go func() {
				defer atomic.StoreInt32(&e._monitorStarted, 0)
				e.monitorPipeline()
			}()
		}

		// 每10分钟刷新4H K线缓存（防止信号基于旧数据计算）
		if cycle%120 == 0 {
			if atomic.CompareAndSwapInt32(&e._refreshingCache, 0, 1) {
				go func() {
					defer atomic.StoreInt32(&e._refreshingCache, 0)
					e.refreshWarmupCache()
				}()
			}
		}
		// 1H缓存每轮刷新(41维 f[35..38] 需要1H行情; 1H K线60分钟收一根, 周期足够)
		// 【P0修复】加 CAS 守卫：单轮刷新 427 币需 ~51 秒 >> 24 秒触发间隔，
		// 无守卫时上一轮没跑完新一轮又 spawn，goroutine 净积压 ~46/秒。
		if cycle%12 == 0 {
			if atomic.CompareAndSwapInt32(&e._refreshing1H, 0, 1) {
				go func() {
					defer atomic.StoreInt32(&e._refreshing1H, 0)
					e.refreshCacheGeneric("1H", e.cache1H, &e._cache1HMu, &e._cache1HTs)
				}()
			}
		}
		// if cycle%12 == 0 {
		// 	if atomic.CompareAndSwapInt32(&e._refreshing15m, 0, 1) {
		// 		go func() {
		// 			defer atomic.StoreInt32(&e._refreshing15m, 0)
		// 			e.refreshCacheGeneric("15m", e.cache15m, &e._cache15mMu, &e._cache15mTs)
		// 		}()
		// 	}
		// }
		// 5m缓存每1分钟刷新（入场信号，5m K线每5分钟收一根，不能太旧）
		if cycle%12 == 0 {
			if atomic.CompareAndSwapInt32(&e._refreshing5m, 0, 1) {
				go func() {
					defer atomic.StoreInt32(&e._refreshing5m, 0)
					e.refreshCacheGeneric("5m", e.cache5m, &e._cache5mMu, &e._cache5mTs)
				}()
			}
		}

		// [2026-08-18 Fix] 冷却/黑名单自动清理：从每10分钟改为每60秒
		// 原逻辑cycle%120（10分钟），黑名单可能超时生效（51008触发的10分钟黑名单实际可能20分钟才清理）
		// 改为每60秒清理一次，减少冷却期滞后
		// [P2-1 Fix] 信号冷却每轮清理，避免 map 膨胀（原 cycle%30 滞后）
		e.cleanExpiredCooldowns()
		if cycle%30 == 0 {
			e.executor.CleanExpired()
		}
		// 每分钟同步余额（异步，不阻塞主循环）
		if cycle%12 == 0 {
			go e.SyncBalance()
		}
		// 每30秒同步OKX持仓（cycle%15，每轮2秒×15=30秒）
		// 原2分钟(cycle%60)太慢: 用户手动平仓后引擎最多2分钟才发现并清理幽灵持仓,
		// 期间继续监控已平仓单。改为30秒: 手动平仓后最多30秒引擎即清理, 且
		// 同步类API实际用量仅OKX限额(~20次/2秒)的1-2%, 无爆限流风险。
		if cycle%15 == 0 {
			go e.executor.SyncFromOKX()
		}

		// 检查持仓超时（异步，不阻塞主循环）
		go e.executor.CheckPositions()

		// OCO裸奔看门狗：成交了但没挂上保护单的仓位强制平掉（异步）
		go e.executor.CheckNakedPositions()

		if scanMs > 5000 {
		}
		time.Sleep(2 * time.Second)
	}
}

// scanCycle 扫描一轮（分批并行版：每批100个币种，4轮覆盖全部411个）
// 选择性WS订阅候选阈值(放宽到开仓条件的~60%, 确保覆盖即将触发的币)
const (
	DEV_CANDIDATE_SHORT = 1.8 // 开仓阈值DEV_ATR_MULT*ATR约3-8%, 候选放宽到1.8%就开始盯
	DEV_CANDIDATE_LONG  = 1.8
	RSI_CANDIDATE_HIGH  = 60.0 // 开仓RSI>65(空)/>70, 候选60就开始盯
	RSI_CANDIDATE_LOW   = 40.0 // 开仓RSI<15(多)/<20, 候选40就开始盯
)

// emaLast / rsiLast: 本地计算序列末值的EMA/RSI(避免依赖signal包私有函数)
func emaLast(c []okx.Candle, p int) float64 {
	n := len(c)
	if n < p {
		return 0
	}
	closes := make([]float64, n)
	for i, x := range c {
		closes[i] = x.Close
	}
	seed := 0.0
	for i := 0; i < p; i++ {
		seed += closes[i]
	}
	seed /= float64(p)
	k := 2.0 / float64(p+1)
	e := seed
	for i := p; i < n; i++ {
		e = closes[i]*k + e*(1-k)
	}
	return e
}
func rsiLast(c []okx.Candle, p int) float64 {
	n := len(c)
	if n < p+1 {
		return 50
	}
	closes := make([]float64, n)
	for i, x := range c {
		closes[i] = x.Close
	}
	ag, al := 0.0, 0.0
	for i := 1; i <= p; i++ {
		d := closes[i] - closes[i-1]
		if d > 0 {
			ag += d
		} else {
			al -= d
		}
	}
	ag /= float64(p)
	al /= float64(p)
	for i := p + 1; i < n; i++ {
		d := closes[i] - closes[i-1]
		ag = (ag*float64(p-1) + maxf(d, 0)) / float64(p)
		al = (al*float64(p-1) + maxf(-d, 0)) / float64(p)
	}
	if al < 1e-12 {
		return 100
	}
	return 100 - 100/(1+ag/al)
}
func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func (e *Engine) scanCycle() {
	// 分批扫描：每批100个币种
	batchSize := 100
	if e._scanBatchSize > 0 {
		batchSize = e._scanBatchSize
	}
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()
	// [2026-09-03] 扫描池上限: 默认取模型列表PF前200(scanTopN=200), 0=扫描全部(前端全选)
	if e.scanTopN > 0 && len(syms) > e.scanTopN {
		syms = syms[:e.scanTopN]
	}
	total := len(syms)
	if total == 0 {
		return
	}
	start := e._scanOffset % total
	end := start + batchSize
	if end > total {
		end = total
	}
	batch := syms[start:end]
	e._scanOffset = end % total // 下一轮从这里开始

	// 仓位满了、余额不足$0.5就不扫描新信号
	// [2026-08-19 修复P2-1] 不再加 pendingCount：挂单记录已含在 positions 里，
	// 旧公式双重计数导致"仓位满"误报、有效容量瞬时减半。
	totalActive := len(e.executor.GetPositions())
	if totalActive >= e.getDynamicMaxPos() {
		if !e.lastWasFull {
			e.addLog(fmt.Sprintf("[跳过] 仓位满 %d/%d", totalActive, e.getDynamicMaxPos()))
			e.lastWasFull = true
		}
		return
	}
	if e.lastWasFull {
		e.addLog(fmt.Sprintf("[恢复] 仓位未满 %d/%d，恢复扫描", totalActive, e.getDynamicMaxPos()))
		e.lastWasFull = false
	}
	if e.getPaperBal() < 0.5 {
		return
	}

	// 预提取黑名单（一次加锁，Phase 1 goroutine不碰executor锁）
	e.executor.PrepareCooldownSnapshot()

	// Phase 1: 并行信号评估（纯缓存+CPU，不碰executor锁）
	type sigResult struct {
		sig    *signal.Signal
		symbol string
		price  float64
	}
	var mu sync.Mutex
	var candidates []sigResult
	sem := make(chan struct{}, 15)

	var wg sync.WaitGroup
	for _, sym := range batch {
		// 冷却/黑名单检查：跳过，不浪费API调用（用快照，无锁）
		if e.executor.IsCooldownFast(sym) {
			continue
		}
		// 信号冷却：该币近期因杠杆刹车等未开仓，短期不再重复EvaluateMTF（防刷屏+省算力）
		e.signalCooldownMu.RLock()
		coolUntil, cooled := e.signalCooldown[sym]
		e.signalCooldownMu.RUnlock()
		if cooled && time.Now().Unix() < coolUntil {
			continue
		}
		// 有持仓的跳过（平仓由盈利回撤/移动止损/SL/超时负责，不再做信号反转检查）
		// [2026-09-01 修复] 不用本地positions map副本,改用线程安全的GetPosition
		// 避免positions浅拷贝中的Position指针被UpdatePositionField并发修改导致的数据竞争
		if e.executor.GetPosition(sym) != nil {
			continue
		}

		wg.Add(1)
		go func(symbol string) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					buf := make([]byte, 2048)
					n := runtime.Stack(buf, false)
					log.Printf("[扫描PANIC] %s: %v\n%s", symbol, r, buf[:n])
				}
			}()

			sem <- struct{}{}
			defer func() { <-sem }()

			// 获取价格：用 freshPrice（带WS冻价检测+REST兜底），避免用冻结的WS旧价开仓导致"开完即亏"
			// 之前用裸 e.ws.GetPrice 且只判Timestamp，冻价(假活跃)会通过→用过期价开仓
			md := e.freshPrice(symbol)
			if md == nil || md.Price <= 0 || time.Since(md.Timestamp) > priceStaleMax {
				return // WS价缺失/过期：本轮跳过，等freshAllPrices兜底或WS恢复推送
			}

			// 获取K线缓存状态（4H warmupCache 已被策略路由器的 extra 参数替代，这里仅检查存在性）
			e._warmupCacheMu.RLock()
			_, hasCache := e.warmupCache[symbol]
			e._warmupCacheMu.RUnlock()
			if !hasCache {
				return // 缓存没命中直接跳过，不调REST API
			}

			// 费率检查已禁用（每8小时才结算一次，REST API调用拖慢扫描）
			// 费率风险由OCO止损单控制，不需要扫描时过滤

			// 获取实时数据 (funding rate + OBI)
			e.FetchRealtimeData(symbol)

			// 再次检查黑名单（用快照，无锁）
			if e.executor.IsCooldownFast(symbol) {
				return
			}

			// 多策略路由: 根据市场状态选择策略
			regime := e.GetRegime(symbol)
			// 读取5m/1H/15m缓存（多时间框架信号用, 15m方向过滤回测最优）
			e._cache5mMu.RLock()
			c5m := e.cache5m[symbol]
			e._cache5mMu.RUnlock()
			e._cache1HMu.RLock()
			c1H := e.cache1H[symbol]
			e._cache1HMu.RUnlock()
			e._cache15mMu.RLock()
			c15m := e.cache15m[symbol]
			e._cache15mMu.RUnlock()
			// [2026-09-03] 41维落地: 取4H行情(warmupCache)作为第4个extra, f[39]/f[40] 多周期维度用
			e._warmupCacheMu.RLock()
			c4H := e.warmupCache[symbol]
			e._warmupCacheMu.RUnlock()
			sig := e.strategyRouter.Evaluate(regime.State, symbol, md.Price, c5m, c1H, c15m, c4H)
			if sig == nil {
				return
			}

			// 5m+1H策略：信号基于5m偏离+RSI触发，不再用4H偏离度二次过滤
			// (旧4H过时检查已删除，与5m入场时间框架错配会误杀大量信号)
			currentPrice := md.Price

			// 通过所有过滤，加入候选列表
			mu.Lock()
			candidates = append(candidates, sigResult{sig: sig, symbol: symbol, price: currentPrice})
			// 信号冷却：任何生成信号的币都进5分钟冷却，避免下一轮Phase1又重复EvaluateMTF刷屏
			// （不论是否真开仓。之前只在Phase2杠杆刹车时写冷却，但每轮最多开3仓，
			//  未进开仓循环的币不写冷却→持续刷屏。这里在信号生成源头写，根治重复信号/重复开仓）
			e.signalCooldownMu.Lock()
			e.signalCooldown[symbol] = time.Now().Unix() + 900
			e.signalCooldownMu.Unlock()
			mu.Unlock()
		}(sym)
	}
	// 等待所有goroutine完成（最多120秒，防止主循环卡死）
	// [2026-08-31 修复] 原30秒在348币全量扫描时频繁超时, 放宽到120秒
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(120 * time.Second):
		e.addLog("[扫描超时] 120秒未完成，用已收集的候选继续开仓")
		// 不return，用已收集的candidates继续执行Phase 2
	}

	// Phase 2: 排序——做多/做空混合，统一按「标准化异常度」=|偏离度|/ATR% 降序
	// 不再做空优先：做多/做空按同一把尺子（相对自身波动的反常度）竞争槽位
	if len(candidates) == 0 {
		return
	}
	// 【2026-08-29 修复】O(n²)冒泡排序→O(n log n) sort.SliceStable。
	// 候选数大时(400+币扫描, 单轮可达数十~上百)冒泡排序 CPU 开销显著。
	// SliceStable 保持同分信号原有顺序(确定性), 排序键=标准化异常度=|偏离度|/ATR% 降序。
	sort.SliceStable(candidates, func(i, j int) bool {
		return normDeviation(candidates[i].sig) > normDeviation(candidates[j].sig)
	})

	// 预计算本轮要开几个仓，均分保证金（防止先到先得）
	// 打印排序后顺序（前10个）
	showN := len(candidates)
	if showN > 10 {
		showN = 10
	}
	orderStr := ""
	for i := 0; i < showN; i++ {
		orderStr += fmt.Sprintf("%s%s(%.1f%%) ", candidates[i].sig.Symbol, map[bool]string{true: "空", false: "多"}[candidates[i].sig.Direction == "sell"], candidates[i].sig.Deviation)
	}
	e.addLog(fmt.Sprintf("[排序后] %d个信号: %s", len(candidates), orderStr))
	currentActive := len(e.executor.GetPositions())
	remainingSlots := e.getDynamicMaxPos() - currentActive
	if remainingSlots <= 0 {
		return
	}
	numToOpen := len(candidates)
	if numToOpen > 3 {
		numToOpen = 3
	}
	if numToOpen > remainingSlots {
		numToOpen = remainingSlots
	}
	if numToOpen <= 0 {
		return
	}
	// 每仓目标保证金 = 总权益 × marginPerPosPct（随余额自动缩放）
	//   $113权益 × 20% = $22.6/仓   $50权益 × 20% = $10/仓   $10权益 × 20% = $2/仓
	// 旧写法 totalEquity*0.95/maxPos 也是按权益算的，但下游 calcPositionSizeFixed
	// 里的"名义值 ≤ 权益50%"上限会把它压回 $3.5，等于白算。那条上限已改成
	// 账户总杠杆刹车。
	totalEquity := e.getTotalEq()
	if totalEquity <= 0 {
		totalEquity = e.getPaperBal()
	}

	// 碎片化保护：可用余额不足以开最低保证金仓位时暂停新开仓（只平不开）
	if totalEquity > 0 && e.getPaperBal() < minMarginPerPos {
		e.addLog(fmt.Sprintf("[跳过] 可用余额$%.2f < 最低保证金$%.2f, 暂停新开仓（碎片化保护）",
			e.getPaperBal(), minMarginPerPos))
		return
	}

	targetPerPos := totalEquity * e.marginPerPosPct
	// [2026-08-17 修复] 统一用 totalEq 算每仓保证金（不再卡 paperBal）
	// 满仓时 paperBal 极低 → availPerSlot 远小于 targetPerPos → 新仓保证金缩水
	fixedMarginPerPos := targetPerPos
	e.addLog(fmt.Sprintf("[开仓预算] 本轮开%d个 每仓$%.2f (已有%d仓 总权益$%.2f)",
		numToOpen, fixedMarginPerPos, currentActive, totalEquity))

	openedThisCycle := 0
	allocatedThisCycle := 0.0 // 本轮已分配保证金累计(总杠杆刹车用)
	for _, c := range candidates {
		if openedThisCycle >= numToOpen {
			break
		}

		// 每次开仓前重新检查持仓数（防止多轮scanCycle累积超开）
		totalActive := len(e.executor.GetPositions())
		if totalActive >= e.getDynamicMaxPos() {
			break
		}

		e.addLog(fmt.Sprintf("[信号] %s %s score=%.2f dev=%.2f%% %s",
			c.sig.Symbol, c.sig.Direction, c.sig.Score, c.sig.Deviation, c.sig.Reason))

		lever := e.calcDynamicLeverage(c.sig, e.getPaperBal(), len(e.executor.GetPositions()))

		// 动态保证金分配：综合信号强度、账户余额、剩余仓位
		// 1. 信号强度: score越高分越多(基准0.5)
		scoreFactor := c.sig.Score / 0.5
		if scoreFactor < 0.5 {
			scoreFactor = 0.5
		}
		if scoreFactor > 2.0 {
			scoreFactor = 2.0
		}
		// 2. 账户余额: 余额越少越保守
		balanceFactor := 1.0
		if totalEquity < 10 {
			balanceFactor = 0.8
		} else if totalEquity > 50 {
			balanceFactor = 1.2
		}
		dynamicMargin := fixedMarginPerPos * scoreFactor * balanceFactor
		// 封顶: 单仓保证金不超过 总权益/目标仓位数×0.95（用总权益算，不卡可用余额）
		maxPerPos := totalEquity / float64(max(1, e.getDynamicMaxPos())) * 0.95
		if dynamicMargin > maxPerPos {
			dynamicMargin = maxPerPos
		}
		if dynamicMargin < minMarginPerPos {
			e.addLog(fmt.Sprintf("[跳过] %s 保证金$%.2f < 下限$%.2f, 跳过（碎片化保护）",
				c.symbol, dynamicMargin, minMarginPerPos))
			continue
		}

		// 计算张数
		size := e.calcPositionSizeFixed(c.symbol, c.price, lever, c.sig.Strength, dynamicMargin)
		if size <= 0 {
			e.addLog(fmt.Sprintf("[跳过] %s size=0 (ctVal可能不在缓存中)", c.symbol))
			continue
		}

		// 名义价值下限：低于minNotional的仓不够覆盖手续费
		minSize := minNotional / (c.price * e.ctValOf(c.symbol))
		if size < minSize {
			e.addLog(fmt.Sprintf("[跳过] %s 名义$%.0f < 下限$%.0f, 跳过（碎片化保护）",
				c.symbol, size*c.price*e.ctValOf(c.symbol), minNotional))
			continue
		}
		e.addLog(fmt.Sprintf("[保证金] %s score=%.2f→$%.2f (基准$%.2f×强度%.1f×余额%.1f)",
			c.symbol, c.sig.Score, dynamicMargin, fixedMarginPerPos, scoreFactor, balanceFactor))

		// 封顶: 单仓保证金不超过 总权益/目标仓位数×0.95。
		// 根因: 上面用totalEq算预算(dynamicMargin含scoreFactor×balanceFactor放大到1.92倍),
		// 但开仓扣的是paperBal——第一仓吃掉后后续仓availBal变小, 越开越小(多仓不均)。
		// 封顶后单仓=总权益/仓位数, 既防超开(4仓超权益)又防后续仓缩水。
		maxPerPosCap := totalEquity / float64(max(1, e.getDynamicMaxPos())) * 0.95
		if dynamicMargin > maxPerPosCap {
			e.addLog(fmt.Sprintf("[保证金] %s $%.2f 超出单仓上限$%.2f, 封顶",
				c.symbol, dynamicMargin, maxPerPosCap))
			dynamicMargin = maxPerPosCap
		}

		// 总杠杆刹车: 所有仓保证金之和 ≤ 总权益×1.0（2026-09-02 从0.98放宽到1.0:
		// 0.98时3仓已用$9.09+本次$2.18=$11.27 > $11.08×0.98=$10.86, 差$0.41开不了仓;
		// 1.0留$0余量让仓位能开满, 但仍有单笔5%风险检查兜底）
		usedMargin := e.executor.GetTotalMarginUsed() + allocatedThisCycle
		if usedMargin+dynamicMargin > totalEquity*1.0 {
			// 信号冷却：该币本轮因刹车未开仓，冷却15分钟避免每轮重复EvaluateMTF刷屏
			e.signalCooldownMu.Lock()
			e.signalCooldown[c.symbol] = time.Now().Unix() + 900
			e.signalCooldownMu.Unlock()
			e.addLog(fmt.Sprintf("[跳过] %s 总杠杆刹车: 已用$%.2f+本次$%.2f > 总权益×0.95=$%.2f",
				c.symbol, usedMargin, dynamicMargin, totalEquity*0.95))
			break
		}
		allocatedThisCycle += dynamicMargin

		// size 已在上方计算并检查过，这里直接用于风险检查

		// 单笔最大账户风险检查：美元亏损不超总权益的5%
		// ZBT实例: $8.42名义×6.1%SL=$0.51亏=7.3%账户 → 降到$0.35亏=5%账户
		// 【修复】美元风险用"保证金×SL%"算, 不用"名义值×SL%"。
		// 旧逻辑 notional×SL% 把杠杆放大了lever倍($144×5.4%=$7.86), 但阈值=权益×5%($3.28),
		// 量纲不匹配→小杠杆币(10x)全被误杀(NOW: $7.86>$3.28砍到0.5张, 保证金$6)。
		// 正确: 美元风险=保证金×SL%($15.58×5.4%=$0.84), 杠杆已扣, 不触发缩减。
		ctVal := e.ctValOf(c.symbol)
		if ctVal > 0 && c.sig.SLPct > 0 {
			marginRisk := dynamicMargin * c.sig.SLPct / 100
			notionalRisk := size * c.price * ctVal * c.sig.SLPct / 100
			maxRiskPct := 0.05 // 单笔最多亏5%账户
			maxDollarRisk := totalEquity * maxRiskPct
			if marginRisk > maxDollarRisk && maxDollarRisk > 0 {
				// 缩减size使风险降到阈值内(基于保证金风险)
				riskScale := maxDollarRisk / marginRisk
				lotSz := e.lotSzOf(c.symbol)
				origSize := size
				size = alignOrderSize(size*riskScale, lotSz)
				if size < lotSz {
					size = lotSz
				}
				e.addLog(fmt.Sprintf("[风险限额] %s 保证金风险$%.2f>阈值$%.2f(%.0f%%账户), 缩减%.0f%% %g→%g张",
					c.symbol, marginRisk, maxDollarRisk, maxRiskPct*100, riskScale*100, origSize, size))
			} else {
				e.addLog(fmt.Sprintf("[风险限额] %s 通过 保证金风险$%.2f ≤ 阈值$%.2f (名义风险$%.2f)",
					c.symbol, marginRisk, maxDollarRisk, notionalRisk))
			}
		}

		// 组合级风控：相关性、VaR、回撤检查
		// 【P0修复】peak 现在用 totalEq 维护（见 SyncBalance），这里传的 totalEq 也是
		// totalEq，口径一致。旧逻辑 peak 用 paperBal 维护（偏低），totalEq 几乎永远 ≥ peak，
		// 导致 20% 组合回撤禁开仓那条熔断器一次都没触发过（grep "禁止开仓" = 0）。
		{
			currentPos := e.executor.GetPositions()
			peak := math.Float64frombits(atomic.LoadUint64(&e.peakEquity))
			totalEq := e.getTotalEq()
			if totalEq <= 0 {
				totalEq = e.getPaperBal()
			}
			e._warmupCacheMu.RLock()
			cacheCopy := make(map[string][]okx.Candle, len(e.warmupCache))
			for k, v := range e.warmupCache {
				cacheCopy[k] = v
			}
			e._warmupCacheMu.RUnlock()

			allowed, riskReason, riskScale := e.portfolioRisk.CheckPortfolioRisk(
				c.symbol, c.sig.Direction, currentPos, cacheCopy, peak, totalEq)
			if !allowed {
				e.addLog(fmt.Sprintf("[组合风控] %s 拒绝: %s", c.symbol, riskReason))
				continue
			}
			if riskScale > 0 && riskScale < 1.0 {
				origSize := size
				lotSz := e.lotSzOf(c.symbol)
				size = alignOrderSize(size*riskScale, lotSz)
				if size < lotSz {
					size = lotSz
				}
				e.addLog(fmt.Sprintf("[组合风控] %s 仓位缩放 %.0f%% %g→%g张",
					c.symbol, riskScale*100, origSize, size))
			}
		}

		outcome, err := e.executor.OpenPosition(c.sig, lever, size, c.sig.SLPct, c.sig.TPPct, c.price)
		if err != nil {
			e.addLog(fmt.Sprintf("[开仓失败] %s: %v", c.symbol, err))
			if strings.Contains(err.Error(), "51001") {
				// [2026-08-31修复] 51001=合约不存在, 但开仓时设置杠杆/下单瞬时失败也可能带51001
				// (OKX限流/临时状态/数据延迟)。无差别24h永久拉黑会吞掉大量有效信号。
				// 改为: 作废规格缓存(下轮重拉真实状态) + 短暂拉黑10分钟, 偶发可恢复。
				e.client.InvalidateInstruments()
				e.executor.AddBlacklist(c.symbol, 10*time.Minute)
				e.addLog(fmt.Sprintf("[黑名单] %s: 51001(可能瞬时), 作废规格缓存+暂停10分钟", c.symbol))
			}
			if strings.Contains(err.Error(), "51087") {
				e.executor.AddBlacklist(c.symbol, 24*time.Hour)
				e.addLog(fmt.Sprintf("[黑名单] %s: 合约已下架", c.symbol))
			}
			if strings.Contains(err.Error(), "59102") {
				e.executor.AddBlacklist(c.symbol, 6*time.Hour)
				e.addLog(fmt.Sprintf("[黑名单] %s: 杠杆超限且降档无效", c.symbol))
			}
			if strings.Contains(err.Error(), "51155") {
				e.executor.AddBlacklist(c.symbol, 24*time.Hour)
				e.addLog(fmt.Sprintf("[黑名单] %s: 地区限制不可交易", c.symbol))
			}
			// 51121: 张数不是 lotSz 整数倍 —— 本地规格表和交易所不一致。
			// 死循环根因：AAOI 实盘 lotSz=0.01 / 模拟盘=1，切到模拟盘后仍用实盘规格
			// 算出 74.33 张，每 12 秒重试一次永远失败（实测刷了 100+ 次）。
			// 作废缓存下轮重拉正确规格；同时短暂拉黑，避免重拉期间继续空转。
			if strings.Contains(err.Error(), "51121") {
				e.client.InvalidateInstruments()
				e.executor.AddBlacklist(c.symbol, 10*time.Minute)
				e.addLog(fmt.Sprintf("[规格失效] %s 张数不符合lotSz，已作废规格缓存并暂停10分钟", c.symbol))
			}
			if strings.Contains(err.Error(), "51008") {
				// 余额不足：预算算的$22保证金在OKX端实际可用余额不够
				avail := e.getPaperBal()
				if avail <= minMarginPerPos {
					e.addLog(fmt.Sprintf("[余额不足] %s 可用余额$%.2f < 下限$%.2f, 跳过", c.symbol, avail, minMarginPerPos))
					break
				}
				// 按可用余额的 95% 算保证金，反推张数
				retryMargin := avail * 0.95
				if retryMargin < minMarginPerPos {
					e.addLog(fmt.Sprintf("[余额不足] %s 重算保证金$%.2f < 下限$%.2f, 跳过", c.symbol, retryMargin, minMarginPerPos))
					break
				}
				lotSz := e.lotSzOf(c.symbol)
				retrySize := alignOrderSize(retryMargin*float64(lever)/(c.price*e.ctValOf(c.symbol)), lotSz)
				if retrySize < lotSz {
					e.addLog(fmt.Sprintf("[余额不足] %s 可用余额只能开%.4g张(<最小%d), 跳过", c.symbol, retrySize, int(lotSz)))
					break
				}
				// 名义价值下限：低于minNotional的仓不够覆盖手续费
				if retrySize*c.price*e.ctValOf(c.symbol) < minNotional {
					e.addLog(fmt.Sprintf("[余额不足] %s 名义$%.0f < 下限$%.0f, 跳过（碎片化保护）",
						c.symbol, retrySize*c.price*e.ctValOf(c.symbol), minNotional))
					break
				}
				e.addLog(fmt.Sprintf("[余额不足] %s 可用余额$%.2f, 按可用重算→%.4g张重试", c.symbol, avail, retrySize))
				out2, err2 := e.executor.OpenPosition(c.sig, lever, retrySize, c.sig.SLPct, c.sig.TPPct, c.price)
				if err2 == nil {
					e.addLog(fmt.Sprintf("[开仓成功] %s 按可用余额重试 张数=%g 杠杆=%dx", c.symbol, out2.Size, out2.Leverage))
					openedThisCycle++
					e.SyncBalance()

					// 记录启动后开过仓的币种，防止启动goroutine误杀保护单
					e.openedSinceStartMu.Lock()
					e.openedSinceStart[c.sig.Symbol] = true
					e.openedSinceStartMu.Unlock()

					remainingSlots = e.getDynamicMaxPos() - len(e.executor.GetPositions())
					if remainingSlots > 0 {
						fixedMarginPerPos = targetPerPos
						if fixedMarginPerPos < minMarginPerPos {
							fixedMarginPerPos = minMarginPerPos
						}
					}
				} else {
					// [P2-4 Fix] 重试仍失败：设 3 分钟冷却，避免下一轮 scanCycle 又重试 → 循环空转
					e.executor.AddBlacklist(c.symbol, 3*time.Minute)
					e.addLog(fmt.Sprintf("[余额不足] %s 重试仍失败: %v，已冷却 3 分钟", c.symbol, err2))
				}
			}
			// 51004: 仓位超限，减半重试
			if strings.Contains(err.Error(), "51004") {
				lotSz := e.lotSzOf(c.symbol)
				retrySize := size
				for retry := 0; retry < 3; retry++ {
					retrySize = alignOrderSize(retrySize/2, lotSz)
					if retrySize < lotSz {
						e.addLog(fmt.Sprintf("[仓位超限] %s 最小仓位也不够，跳过", c.symbol))
						break
					}
					e.addLog(fmt.Sprintf("[重试] %s 仓位减半→%g张", c.symbol, retrySize))
					out2, err2 := e.executor.OpenPosition(c.sig, lever, retrySize, c.sig.SLPct, c.sig.TPPct, c.price)
					if err2 == nil {
						e.addLog(fmt.Sprintf("[开仓成功] %s 减仓重试 张数=%g 杠杆=%dx", c.symbol, out2.Size, out2.Leverage))
						openedThisCycle++
						e.SyncBalance()
						break
					}
					if !strings.Contains(err2.Error(), "51004") {
						e.addLog(fmt.Sprintf("[重试失败] %s: %v", c.symbol, err2))
						break
					}
				}
			}
		} else {
			// 用 outcome 的真实值：size/lever 是「意图」，OpenPosition 内部会因
			// 59102 降档同比缩小张数、按 lotSz 重新对齐、夹取止损。
			// 旧代码打意图值，导致「日志 5.43 张 vs 实际 1.93 张」的 2.8 倍误导。
			notional := outcome.Size * c.price * e.ctValOf(c.symbol)
			// [2026-09-04 措辞修正] 此处是「限价单已提交」而非「已成交」——SPK 当日因此误导排查。
			// 成交确认看后续 [OCO] 成交价= 行。
			e.addLog(fmt.Sprintf("[下单成功] %s %s 信号价=%.4f 张数=%g 杠杆=%dx SL=%.1f%% 名义值$%.2f 保证金$%.2f (限价单, 成交与否见OCO确认)",
				c.sig.Symbol, c.sig.Direction, c.sig.Price, outcome.Size,
				outcome.Leverage, outcome.SLPct, notional,
				notional/math.Max(float64(outcome.Leverage), 1)))
			openedThisCycle++
			e.lastOpenTime = time.Now()

			// 记录启动后开过仓的币种，防止启动goroutine误杀保护单
			e.openedSinceStartMu.Lock()
			e.openedSinceStart[c.sig.Symbol] = true
			e.openedSinceStartMu.Unlock()

			// 开仓后立即同步余额（OKX预扣保证金后paperBal已变）
			// 防止后续仓用旧余额计算导致分配偏大
			e.SyncBalance()
			// 用更新后的余额重新计算每仓预算
			remainingSlots = e.getDynamicMaxPos() - len(e.executor.GetPositions())
			if remainingSlots > 0 {
				// [2026-08-17 修复] 用 totalEq 替代 paperBal 计算（满仓时 paperBal 极低会压低预算）
				fixedMarginPerPos = targetPerPos
				e.addLog(fmt.Sprintf("[余额更新] 剩余%d槽 每仓$%.2f",
					remainingSlots, fixedMarginPerPos))
			}
		}
	}
}

// calcDynamicLeverage 动态杠杆计算
func (e *Engine) calcDynamicLeverage(sig *signal.Signal, balance float64, openPos int) int {
	base := 15.0
	// 余额因子：钱越少杠杆越低(防小资金归零); 大资金更敢玩(本金厚, 单笔亏1%伤不筋骨)
	balFactor := 1.0
	if balance < 3 {
		balFactor = 0.6
	} else if balance < 30 {
		balFactor = 0.8
	} else if balance >= 200 {
		balFactor = 1.2 // 大资金微升: 钱多了反而该更敢用杠杆, 而非惩罚性降杠杆
	} else {
		balFactor = 1.0
	}
	// 信号强度因子：范围[0.5, 1.5]，score越高杠杆越高
	sigFactor := 0.5 + sig.Score*1.0
	// 持仓数因子：每多1仓-10%
	posFactor := 1.0 - float64(openPos)*0.1
	if posFactor < 0.5 {
		posFactor = 0.5
	}
	// 【2026-08-29 修复】波动率因子：ATR%越高杠杆越低（波动率与杠杆负相关）。
	// 旧逻辑杠杆仅由余额/信号强度/持仓数决定，高波动币(ATR%=5%)与低波动币(ATR%=0.5%)
	// 拿到相同基础杠杆15x，高波动市况下止损被噪音击穿→爆仓风险被低估。
	// 设计：ATR%≤1%（基准点）不惩罚；ATR%>1% 线性降杠杆，阻尼 atrLeverDamp（env可配，默认0.25）。
	// 例：ATR=3%→volFactor=1.0-2.0*0.25=0.5；ATR=5%→1.0-4.0*0.25=0.0→夹到下限 atrLeverFloor(0.4)。
	volFactor := 1.0
	atrLeverDamp := envFloat("ATR_LEVER_DAMP", 0.25)
	atrLeverFloor := envFloat("ATR_LEVER_FLOOR", 0.4)
	if sig != nil && sig.AtrPct > 0 {
		if sig.AtrPct > 1.0 {
			volFactor = 1.0 - (sig.AtrPct-1.0)*atrLeverDamp
		}
		if volFactor < atrLeverFloor {
			volFactor = atrLeverFloor
		}
		if volFactor > 1.0 {
			volFactor = 1.0
		}
	}
	// 最终杠杆
	lever := base * balFactor * sigFactor * posFactor * volFactor
	// 杠杆优先，止损跟着杠杆走（不反过来用SL卡杠杆）。
	// clampSLToLiquidation 会在开仓时根据实际杠杆自适应SL宽度。
	const maxLeverHard = 15.0 // [2026-08-18] 30→15: 温和降杠杆扩SL缓冲
	if lever > maxLeverHard {
		lever = maxLeverHard
	}
	if lever < 2 {
		lever = 2
	}
	// 合约自身杠杆上限：股票类合约（MSFT/ADBE等）只有5-20x，
	// 超了 SetLeverage 报 59102，之后下单必然失败。
	if instLever := e.maxLeverOf(sig.Symbol); instLever >= 1 && float64(int(lever)) > instLever {
		lever = instLever
	}
	// [2026-09-01 修复] math.Round替代int()截断：杠杆14.9999应取15而非14
	// 避免浮点精度导致杠杆偏低→保证金占用偏高→资金效率降低
	return int(math.Round(lever))
}

// maxLeverOf 查合约允许的最大杠杆（0=查不到）
func (e *Engine) maxLeverOf(symbol string) float64 {
	lever, _ := e.instOf(symbol)
	return lever
}

// lotSzOf 查合约最小下单单位（查不到返回1=整数张）
func (e *Engine) lotSzOf(symbol string) float64 {
	_, l := e.instOf(symbol)
	if l <= 0 {
		return 1
	}
	return l
}

// instOf 从缓存取 (lever, lotSz)
func (e *Engine) instOf(symbol string) (lever, lotSz float64) {
	e._warmupCacheMu.RLock()
	insts := e._instrumentsCache
	e._warmupCacheMu.RUnlock()
	for _, i := range insts {
		if i.InstID == symbol {
			return i.Lever, i.LotSz
		}
	}
	return 0, 0
}

// ctValOf 查合约面值（算名义值用）。查不到返回0，调用方会跳过该仓。
func (e *Engine) ctValOf(symbol string) float64 {
	e._warmupCacheMu.RLock()
	insts := e._instrumentsCache
	e._warmupCacheMu.RUnlock()
	for _, i := range insts {
		if i.InstID == symbol {
			return i.CtVal
		}
	}
	return 0
}

// alignOrderSize 按 OKX 合约的最小下单单位向下对齐张数。
// 不能直接 math.Floor：部分合约的 lotSz 不是 1，直接取整会导致下单数量不合法。
func alignOrderSize(size, lotSz float64) float64 {
	if size <= 0 {
		return 0
	}
	if lotSz <= 0 {
		return math.Floor(size)
	}
	return math.Floor(size/lotSz+1e-9) * lotSz
}

// alignOrderSizeUp 按 lotSz 向上对齐（下限类计算用）。
//
// 不能用 math.Ceil：它向上取到整数，而 lotSz 可以是 0.1/0.01（股票类合约全是 0.01）。
// 实测 BEAT(lotSz=0.1, ctVal=10, 9x) 的 0.2173 张被 Ceil 拉到 1.0 张，保证金放大 4.6 倍。
func alignOrderSizeUp(size, lotSz float64) float64 {
	if size <= 0 {
		return 0
	}
	if lotSz <= 0 {
		return math.Ceil(size)
	}
	return math.Ceil(size/lotSz-1e-9) * lotSz
}

// calcPositionSizeFixed 用预计算的固定保证金计算仓位大小（Phase 2均分保证金用）
func (e *Engine) calcPositionSizeFixed(symbol string, price float64, leverage int, strength float64, fixedMargin float64) float64 {
	// 获取合约面值(缓存，加锁防并发竞争)——和calcPositionSize同样的填充逻辑
	e._warmupCacheMu.RLock()
	cacheValid := e._instrumentsCache != nil && time.Now().Unix()-e._instrumentsCacheTs <= 3600
	e._warmupCacheMu.RUnlock()
	if !cacheValid {
		e._warmupCacheMu.Lock()
		if e._instrumentsCache == nil || time.Now().Unix()-e._instrumentsCacheTs > 3600 {
			// 始终用实盘合约列表：模拟盘币池小很多，config里的币可能在模拟盘里没有
			if insts, err := e.client.GetInstrumentsLive("SWAP"); err == nil {
				e._instrumentsCache = insts
				e._instrumentsCacheTs = time.Now().Unix()
				e.addLog(fmt.Sprintf("[合约缓存] 已加载%d个SWAP合约(实盘)", len(insts)))
			} else {
				e.addLog(fmt.Sprintf("[合约缓存] 加载失败: %v", err))
			}
		}
		e._warmupCacheMu.Unlock()
	}
	e._warmupCacheMu.RLock()
	instruments := e._instrumentsCache
	e._warmupCacheMu.RUnlock()
	if instruments == nil {
		e.addLog(fmt.Sprintf("[跳过] %s 合约缓存为nil", symbol))
		return 0
	}
	ctVal := 0.0 // 找不到合约就不开仓（之前默认0.01导致保证金算错）
	lotSz := 0.0
	minSz := 0.0
	maxLmtSz := 0.0
	for _, inst := range instruments {
		if inst.InstID == symbol {
			ctVal = inst.CtVal
			lotSz = inst.LotSz
			minSz = inst.MinSz
			maxLmtSz = inst.MaxLmtSz
			break
		}
	}
	if ctVal <= 0 {
		e.addLog(fmt.Sprintf("[跳过] %s 合约不在缓存中(共%d个)", symbol, len(instruments)))
		return 0
	}
	// 诊断: 打印计算参数
	_rawSize := fixedMargin * float64(leverage) / (price * ctVal)
	e.addLog(fmt.Sprintf("[尺寸计算] %s margin=$%.2f lever=%d price=%.6f ctVal=%.2g lotSz=%.4g rawSize=%.4g minSz=%.4g",
		symbol, fixedMargin, leverage, price, ctVal, lotSz, _rawSize, minSz))
	if lotSz <= 0 {
		lotSz = 1
	}
	if minSz <= 0 {
		minSz = lotSz
	}

	marginPerPos := fixedMargin

	// 回撤缩仓：用户2026-08-15明确要求彻底移除（"回撤刹车直接去掉不要"）。
	// 该机制仅在权益>=varExemptEquity(200)时生效，小账户运行时是no-op，
	// 但代码层面不再保留任何回撤触发的缩仓/禁开仓逻辑。
	// 账户级风险交由用户自负（见SOUL/USER约束：风控可取消，用户自行承担风险）。

	if strength <= 0 {
		strength = 1.0
	}
	if strength > 1.5 {
		strength = 1.5
	}

	// 回撤缩仓保留（只会缩小，不会放大）。
	// strength 不在这里乘：调用方已经用 scoreFactor 调过保证金了，
	// 两处都乘会双重放大。
	size := marginPerPos * float64(leverage) / (price * ctVal)
	size = alignOrderSize(size, lotSz)

	// 名义值上限。
	//
	// 旧代码这里卡"总权益50%"，它是保证金变小的真凶：$113权益 → 名义值封顶$57，
	// 16x 下实占保证金只有 $57/16 = $3.56，杠杆越高保证金越少（完全反直觉）。
	// 现在改成两条真正有意义的约束：
	//   1) 保证金约束 —— 名义值 = 目标保证金 × 杠杆（这才是"每仓$20保证金"的定义）
	//   2) 账户总杠杆刹车 —— 全部持仓名义值之和不超过 权益 × maxAccountLeverage
	// 可用余额约束保留（不能超过账户真实能拿出的钱）。
	notional := size * price * ctVal
	totalEq := e.getTotalEq()
	if totalEq <= 0 {
		totalEq = e.getPaperBal()
	}
	maxNotionalByMargin := marginPerPos * float64(leverage)
	// 改用 totalEq（总权益）而非 paperBal（扣减后可用余额）：
	// 预算 fixedMargin 本就是按 totalEq 算的（Phase2 targetPerPos=totalEquity×margin_per_pos_pct），
	// 若这里再用 paperBal 卡关，前面仓开完会把可用余额吃光，后面仓被砍到$1~2（ZRO实测13张/$1.9）。
	// 改用 totalEq 后每个仓都按预算独立开，顺序不再影响单仓大小。账户总杠杆由 maxNotionalByAccount 兜底。
	maxNotionalByAvailable := totalEq * 0.95 * float64(leverage)
	// 账户总杠杆刹车：原本用 totalEq×13 - usedNotional，会随前面仓开满把后面仓砍到$1~2
	// （SYRUP实测$7.02/KSM$15.82/LQTY$15.81，全是这条砍的）。
	// 但 max_positions=4 已限制仓位数量（4仓×$22=$88 < $109，总杠杆天然不到8倍，到不了13倍），
	// 这条对小账户是过度限制。改为用 totalEq×10 的宽上限且不再扣减已用名义值——
	// 等于让每个仓都按 $22 预算独立开，顺序不影响单仓大小。数量上限由 max_positions 兜底。
	maxNotionalByAccount := totalEq * 10.0
	maxNotional := math.Min(maxNotionalByMargin,
		math.Min(maxNotionalByAvailable, maxNotionalByAccount))
	if notional > maxNotional && maxNotional > 0 {
		size = alignOrderSize(maxNotional/(price*ctVal), lotSz)
	}
	if maxNotional <= 0 {
		e.addLog(fmt.Sprintf("[跳过] %s 账户名义值上限为0(权益$%.2f)", symbol, totalEq))
		return 0
	}
	if maxLmtSz > 0 && size > maxLmtSz {
		size = alignOrderSize(maxLmtSz, lotSz)
	}

	// 保证金下限$1：仓位太小时抬到能占约$1保证金的张数。
	//
	// 两个必须遵守的约束（旧代码都违反了）：
	//  1) 向上对齐必须按 lotSz，不能用 math.Ceil 取整数
	//     —— BEAT(lotSz=0.1) 的 0.2173 张被 Ceil 拉到 1.0 张，保证金放大 4.6 倍。
	//  2) 抬完必须重新夹一次 maxNotional
	//     —— 否则这一步会把上面所有名义值上限（保证金/可用余额/账户总杠杆）全部覆盖。
	//     实测 BEAT 上限算出来只允许 $28.89，实际开到 $41.42，超限 1.4 倍。
	const minMarginTarget = 1.0
	needSizeForMinMargin := alignOrderSizeUp(minMarginTarget*float64(leverage)/(price*ctVal), lotSz)
	if needSizeForMinMargin < minSz {
		needSizeForMinMargin = minSz
	}
	if size < needSizeForMinMargin {
		needMargin := needSizeForMinMargin * price * ctVal / float64(leverage)
		availMargin := totalEq * 0.95
		needNotional := needSizeForMinMargin * price * ctVal
		// 抬到 $1 保证金不能突破名义值上限：宁可保持小仓，也不让单笔敞口失控
		if needMargin <= availMargin && (maxNotional <= 0 || needNotional <= maxNotional) {
			size = needSizeForMinMargin
		} else if needNotional > maxNotional && maxNotional > 0 {
			e.addLog(fmt.Sprintf("[仓位] %s 抬到$1保证金需名义值$%.2f>上限$%.2f，保持%.8g张",
				symbol, needNotional, maxNotional, size))
		}
	}

	// 兜底：任何路径都不允许超过名义值上限（防止后续再加逻辑时又被绕过）
	if maxNotional > 0 && size*price*ctVal > maxNotional {
		size = alignOrderSize(maxNotional/(price*ctVal), lotSz)
	}

	// 最终检查：minSz + 可用余额
	if size < minSz {
		e.addLog(fmt.Sprintf("[跳过] %s 数量%.8g低于最小下单量%.8g", symbol, size, minSz))
		return 0
	}
	finalMargin := size * price * ctVal / float64(leverage)
	availableMargin := totalEq * 0.95
	if finalMargin > availableMargin {
		e.addLog(fmt.Sprintf("[跳过] %s 所需保证金$%.4f超过可用预算$%.4f", symbol, finalMargin, availableMargin))
		return 0
	}
	return size
}

// 插针保护：价格急变时短暂暂停止损，躲过影线打掉盈利仓位。
//
// 07-30 ACH 强平事故（-3.21，占六天亏损 40%）：做空浮亏 -2.61% 时价格连续急涨，
// 保护在 09:05~09:12 触发 7 次、每次把 PinProtectedCount 重置为 3，而
// checkPositionPrice 见 Count>0 即 return —— 止损被永久豁免，一路涨到强平。
// 保护的本意是别让影线打掉盈利仓，不是让亏损仓免于止损。
const (
	pinPauseCycles    = 3   // 每次授予暂停几个检查周期
	pinMaxGrants      = 3   // 单仓累计授予上限，防连续急变把计数器反复续期
	pinMinStopDistPct = 1.0 // 距止损线不足此比例时不再授予（ACH 当时只差 0.34%）
	pinSpikePct       = 0.5 // 急变判定：与上一次报价相差超过此比例
)

// pinGrantable 判断是否该授予插针保护。price 为当前报价。
func pinGrantable(pos *trade.Position, price float64) bool {
	if pos.PinProtectedTotal >= pinMaxGrants {
		return false
	}
	// 浮亏时急变正是该止损的时刻，不保护
	pnl := price - pos.EntryPrice
	if pos.Side == "sell" {
		pnl = -pnl
	}
	if pnl <= 0 {
		return false
	}
	// 瞬时价会来回穿越，只看 pnl 符号不够，必须按到止损线的绝对距离判断
	return pos.StopLoss <= 0 ||
		math.Abs(pos.StopLoss-price)/price*100 >= pinMinStopDistPct
}

func (e *Engine) checkPinProtection() {
	prices := e.freshAllPrices()
	for sym, pos := range e.executor.GetPositions() {
		md := prices[sym]
		if md == nil || md.Price <= 0 {
			continue
		}
		if pos.PinProtectedCount > 0 {
			e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.PinProtectedCount-- })
			continue
		}
		prev := e.ws.GetPreviousPrice(sym)
		if prev <= 0 || !pinGrantable(pos, md.Price) {
			continue
		}
		change := (md.Price - prev) / prev * 100
		// 急变方向必须不利于持仓：做多急跌、做空急涨
		if (pos.Side == "buy" && change > -pinSpikePct) ||
			(pos.Side == "sell" && change < pinSpikePct) {
			continue
		}
		e.executor.UpdatePositionField(sym, func(p *trade.Position) {
			p.PinProtectedCount = pinPauseCycles
			p.PinProtectedTotal++
		})
		e.addLog(fmt.Sprintf("[插针保护] %s 急变%+.2f%% 暂停止损 (第%d/%d次)",
			sym, change, pos.PinProtectedTotal+1, pinMaxGrants))
	}
}

// checkL1Stops L1即时止损/止盈检查（持仓价格驱动）
func (e *Engine) checkL1Stops() {
	allPrices := e.freshAllPrices()
	e._monitorCycle++
	logEvery := 12

	// 【v1.34.26严谨修复】持仓币盈亏/平仓用OKX标记价格(markPx), 不信任WS缓存
	// 为什么用markPx而非ticker成交价:
	//   OKX盈亏/强平计算用标记价格, ticker公开盘成交价与模拟盘/实盘标记价可能不同,
	//   用ticker会导致显示盈亏与OKX实际结算不一致(NOW案例: 公开盘119.86 vs 模拟盘标记价120.38)。
	// 用GetPositions返回的markPx: 模拟盘读模拟盘标记价, 实盘读实盘标记价, 同源最准。
	// 性能: 循环外只调1次GetPositions(返回全部持仓), 建markPxMap, 循环内仅查map(O(1)),
	//   避免持仓N个→N次REST调用(原错写: 循环内每币调一次)。持仓≤6币×每2秒1次REST << 限额。
	// REST失败(极端: OKX异常)时, md仍nil, 下方fallback到WS缓存(allPrices[sym])。
	markPxMap := make(map[string]float64)
	if posData, err := e.client.GetPositions("SWAP"); err == nil {
		for _, p := range posData {
			if p.MarkPrice > 0 {
				markPxMap[p.Symbol] = p.MarkPrice
			}
		}
	}

	for sym, pos := range e.executor.GetPositions() {
		if pos == nil {
			continue
		}
		// pos已经是深拷贝，直接用，不再调GetPosition()
		posCopy := *pos
		var md *MarketData
		if px, ok := markPxMap[sym]; ok && px > 0 {
			md = &MarketData{Symbol: sym, Price: px, Timestamp: time.Now()}
		} else {
			md = allPrices[sym] // REST无markPx(或失败)才用WS缓存兜底
		}
		if md == nil || md.Price <= 0 {
			// WS/REST都无价格: 跳过本轮(不阻塞), OCO在OKX服务端自动止损止盈
			continue
		}
		// 每60秒输出持仓状态日志
		if e._monitorCycle%logEvery == 0 {
			pnl := 0.0
			if posCopy.Side == "buy" {
				pnl = (md.Price/posCopy.EntryPrice - 1)
			} else {
				pnl = (1 - md.Price/posCopy.EntryPrice)
			}
			holdMin := time.Since(posCopy.EntryTime).Minutes()
			e.addLog(fmt.Sprintf("[监控] %s %s 入%s 现%s 盈亏%.2f%% 最高%.2f%% 持仓%.0f分 SL=%s TP=%s",
				sym, posCopy.Side, priceStr(posCopy.EntryPrice), priceStr(md.Price), pnl*100, posCopy.HighestPnl, holdMin, priceStr(posCopy.StopLoss), priceStr(posCopy.TakeProfit)))
		}
		// 统一走checkPositionPrice（止损/止盈/盈利保护）
		e.checkPositionPrice(&posCopy, md.Price)
	}
}

// broadcastPrices 广播价格到前端WS
func (e *Engine) broadcastPrices() {
	if e.frontendWS == nil {
		return
	}
	allPrices := e.freshAllPrices()
	ticks := make(map[string]interface{}, len(allPrices))
	for sym, md := range allPrices {
		ticks[sym] = map[string]interface{}{
			"symbol":    sym,
			"price":     md.Price,
			"high24h":   md.High24h,
			"low24h":    md.Low24h,
			"vol24h":    md.Vol24h,
			"timestamp": md.Timestamp.UnixMilli(),
		}
	}
	e.frontendWS.BroadcastTick(ticks)
	// L1即时止损/止盈
}

// priceStaleMax WS价格超过该时长无更新即视为单路推送中断，改用REST兜底。
// 90s：正常ticker每1~3s推送，模拟盘公共端点常出现"连接活但停推"假活，
// 300s等待窗口过长会让信号长期基于滞后价。缩到90s加快过期发现+触发重连。
const priceStaleMax = 90 * time.Second

// fallbackCooldown 全局兜底冷却：无论多少个调用点(broadcast/scan/L1)触发，
// 20秒内只兜底一轮，避免 WS 大面积静默时每轮各补打爆限流；缩到20s让100+过期币
// 更快补完(原来60s×20个≈300s才能补完, 现在20s×60个≈几轮补完)。
const fallbackCooldown = 20 * time.Second

// freshPrice 读价格，若 WS 缓存过期则用 REST ticker 兜底刷新（同源：模拟盘走 doRequest 带 x-simulated-trading 头）。
// 根治单个 symbol 的 WS ticker 静默断流导致价格冻结的问题（如 KSM 2026-08-04 19:45 后卡 3.1480 32 分钟）。
func (e *Engine) freshPrice(symbol string) *MarketData {
	md := e.ws.GetPrice(symbol)
	if md != nil && md.Price > 0 {
		// 方案D: WS价格冻结检测
		// 正常币Price每秒微小波动, lastChange持续更新; 冻结币Price卡死, lastChange停滞。
		// 即使Timestamp在走(假活跃), Price不更新也视为断流, 需REST兜底。
		e.wsFreezeMu.Lock()
		lastVal, ok := e.wsPriceLastValue[symbol]
		if !ok || md.Price != lastVal {
			e.wsPriceLastValue[symbol] = md.Price
			e.wsPriceLastChange[symbol] = time.Now().Unix()
		}
		lastChange := e.wsPriceLastChange[symbol]
		e.wsFreezeMu.Unlock()

		priceFresh := time.Since(md.Timestamp) <= priceStaleMax
		priceMoved := time.Now().Unix()-lastChange <= int64(priceStaleMax.Seconds())
		if priceFresh && priceMoved {
			return md
		}
		// 否则进入REST兜底(下面逻辑)
	}
	// 过期/缺失/冻结 → REST 兜底
	px, err := e.client.GetTickerPrice(symbol)
	if err != nil || px <= 0 {
		// 兜底失败：保留原值（即使旧），不阻塞调用方
		if md != nil {
			// 价格兜底失败: 静默(REST失败保留旧值, 不刷屏)
			_ = err
		}
		return md
	}
	e.ws.UpdatePrice(symbol, px)
	// 方案D: REST刷新后同步冻结检测状态, 避免刚刷新又被误判冻结
	e.wsFreezeMu.Lock()
	e.wsPriceLastValue[symbol] = px
	e.wsPriceLastChange[symbol] = time.Now().Unix()
	e.wsFreezeMu.Unlock()
	if md == nil {
		// 静默(价格兜底/冻结已REST刷新, 不刷屏): e.addLog(fmt.Sprintf("[价格兜底] %s WS无数据，REST刷新=%v", symbol, px))
	} else {
		// 区分: Timestamp过期 vs 价格冻结(假活跃)
		frozen := time.Since(md.Timestamp) <= priceStaleMax // Timestamp新鲜但走下方逻辑说明Price没动
		if frozen {
			// 静默(价格兜底/冻结已REST刷新, 不刷屏): e.addLog(fmt.Sprintf("[价格冻结] %s WS价%v卡住 REST刷新=%v (差%.2f%%)", symbol, md.Price, px, (px-md.Price)/md.Price*100))
		} else {
			// 静默(价格兜底/冻结已REST刷新, 不刷屏): e.addLog(fmt.Sprintf("[价格兜底] %s WS卡%v秒(旧%v) REST刷新=%v", symbol, int(time.Since(md.Timestamp).Seconds()), md.Price, px))
		}
	}
	return e.ws.GetPrice(symbol)
}

// freshAllPrices 同 freshPrice，但批量处理所有持仓/广播所需价格。
// 单轮最多兜底 maxFallbackPerRound 个，避免 WS 大规模断流时瞬时打爆限流桶。
// 120币规模下若整批过期(100+)，20个/轮需5+轮(配合20s冷却≈100s+)才补完；
// 提到60个/轮让一轮基本覆盖绝大多数过期币，缩短滞后窗口(限流桶上限20次/2s足够)。
const maxFallbackPerRound = 60

// warmupSecs 暖机期秒数：WS Start后N秒内跳过价格兜底，等WS推送数据。
// 从20币扩到120币时，WS连接需要几秒才推送新币数据，freshAllPrices过早兜底会
// 触发REST风暴(8次限流50011+28次兜底)。暖机期内直接返回WS现有数据。
const warmupSecs = 10

func (e *Engine) freshAllPrices() map[string]*MarketData {
	// 暖机期检查：WS Start后warmupSecs秒内不兜底，等WS推送数据
	if time.Now().Unix()-atomic.LoadInt64(&e.ws.lastStartTime) < warmupSecs {
		return e.ws.GetAllPrices()
	}
	all := e.ws.GetAllPrices()
	// 当前引擎扫描/持仓币种集合（不在其中的 entry 是孤儿：已平仓/幽灵清理后残留，
	// WS 不再推送 → 永远过期。直接删掉，不 REST 兜底、不刷屏）。
	symSet := make(map[string]bool, len(e.symbols))
	for _, s := range e.symbols {
		symSet[s] = true
		symSet[strings.TrimSuffix(s, "-SWAP")] = true
	}
	// 持仓币集合（用于持仓币过期时即时REST补+优先WS重连）
	heldSyms := make(map[string]bool)
	heldBatches := make(map[int]bool)
	bsz0 := e.ws.BatchSize()
	if poss := e.executor.GetPositions(); len(poss) > 0 {
		for sym := range poss {
			heldSyms[sym] = true
			if idx := indexOfSymbol(e.symbols, sym); idx >= 0 {
				heldBatches[idx/bsz0] = true
			}
		}
	}
	expired := make([]string, 0, len(all))
	for sym, md := range all {
		// 方案D: WS价格冻结检测(和freshPrice一致)
		// Timestamp新鲜但Price卡死(假活跃)也要视为过期, 走REST兜底/重连
		e.wsFreezeMu.Lock()
		lv, lok := e.wsPriceLastValue[sym]
		if !lok || md.Price != lv {
			e.wsPriceLastValue[sym] = md.Price
			e.wsPriceLastChange[sym] = time.Now().Unix()
		}
		lastChange := e.wsPriceLastChange[sym]
		e.wsFreezeMu.Unlock()
		priceMoved := time.Now().Unix()-lastChange <= int64(priceStaleMax.Seconds())

		if md == nil || md.Price <= 0 || time.Since(md.Timestamp) > priceStaleMax || !priceMoved {
			if !symSet[sym] {
				// [2026-08-18 Fix] 持仓币即使不在扫描列表也不删：
				// 持仓币被前端过滤/下架后不在e.symbols里，但WS仍推送其价格。
				// 若当孤儿删，持仓监控永远拿不到价格 → L1止盈/插针保护失效。
				if heldSyms[sym] {
					expired = append(expired, sym)
				} else {
					// 孤儿 entry：不在当前扫描列表且非持仓币，WS 不会再推，直接删除避免刷屏
					e.ws.RemovePrice(sym)
				}
				continue
			}
			expired = append(expired, sym)
		}
	}
	if len(expired) == 0 {
		return all
	}
	// —— 过期币按batch聚合，优先用WS重连恢复（秒级、不占REST限额） ——
	// 某batch里过期币≥10%就主动close该连接触发重连，整批80币几秒恢复；
	// 持仓币所在batch无条件重连(实时性优先)，不受≥8阈值限制。
	// 剩下的零星过期币才走REST兜底（限流保护）。
	bsz := e.ws.BatchSize()
	batchExpired := make(map[int]int) // batchID -> 过期币数
	for i, s := range e.symbols {
		bid := i / bsz
		if md, ok := all[s]; ok && (md == nil || md.Price <= 0 || time.Since(md.Timestamp) > priceStaleMax) {
			batchExpired[bid]++
		}
	}
	threshold := bsz / 10 // 一批80币，≥8个过期即触发重连
	reconn := e.ws.ReconnectStaleBatch(batchExpired, threshold, heldBatches)
	if reconn > 0 {
		// 已触发重连的batch，其过期币从REST兜底列表移除（WS会恢复）
		reconnecting := make(map[int]bool)
		for bid, cnt := range batchExpired {
			if cnt >= threshold {
				reconnecting[bid] = true
			}
		}
		for bid := range heldBatches {
			reconnecting[bid] = true // 持仓batch也走WS，不重复REST
		}
		kept := expired[:0]
		for _, sym := range expired {
			idx := indexOfSymbol(e.symbols, sym)
			if idx >= 0 && reconnecting[idx/bsz] {
				continue
			}
			kept = append(kept, sym)
		}
		expired = kept
	}
	// 持仓币即时REST补：绕过全局60秒冷却，只针对几个持仓币(不撞限流)，
	// 确保持仓监控永远用实时价(几百ms级)，不等WS重连。
	for sym := range heldSyms {
		md := all[sym]
		// 方案D: 这里sym已在expired列表(含priceMoved冻结判断), 不再用Timestamp二次过滤,
		// 否则Price冻结但Timestamp新鲜的sym会被排除在REST兜底外。只检查价有效即可REST刷新。
		if md != nil && md.Price > 0 {
			if px, err := e.client.GetTickerPrice(sym); err == nil && px > 0 {
				e.ws.UpdatePrice(sym, px)
				all[sym] = &MarketData{Symbol: sym, Price: px, Timestamp: time.Now()}
			}
		}
	}
	if len(expired) == 0 {
		return all
	}
	// 全局兜底冷却：60秒内只兜底一轮，避免 WS 大面积静默时各调用点(broadcast/scan/L1)
	// 每轮各补20个 → REST 风暴打爆限流。用 atomic CAS 抢这一轮的资格。
	now := time.Now().Unix()
	last := atomic.LoadInt64(&e.lastFallbackRound)
	if now-last < int64(fallbackCooldown.Seconds()) {
		return all // 冷却中：直接返回 WS 现有数据（旧的），不做 REST 请求
	}
	if !atomic.CompareAndSwapInt64(&e.lastFallbackRound, last, now) {
		return all // 别的 goroutine 刚抢到，本论跳过
	}
	// 按过期时长排序（最久没更新的先补），单轮限流上限
	sortByStale(all, expired)
	limit := len(expired)
	if limit > maxFallbackPerRound {
		limit = maxFallbackPerRound
	}
	for i := 0; i < limit; i++ {
		sym := expired[i]
		px, err := e.client.GetTickerPrice(sym)
		if err != nil || px <= 0 {
			continue
		}
		// 差异过滤：REST 价与 WS 旧价差异 < 0.3% 视为同一价格源（模拟盘 WS/REST 偶发不一致），
		// 不写回，避免把错误价格(HOME +37%)写入缓存，也减少无意义写。
		if old := all[sym]; old != nil && old.Price > 0 {
			if math.Abs(px-old.Price)/old.Price < 0.003 {
				continue
			}
		}
		e.ws.UpdatePrice(sym, px)
	}
	if limit < len(expired) {
		// 静默: 价格兜底批量刷新已完成, 不刷屏(可通过REST心跳日志确认)
	}
	return e.ws.GetAllPrices()
}

// sortByStale 按过期时长降序排列（最久未更新的排前面先补）
func sortByStale(all map[string]*MarketData, syms []string) {
	for i := 1; i < len(syms); i++ {
		for j := i; j > 0; j-- {
			ti := staleSec(all, syms[j-1])
			tj := staleSec(all, syms[j])
			if ti < tj {
				syms[j-1], syms[j] = syms[j], syms[j-1]
			} else {
				break
			}
		}
	}
}

func staleSec(all map[string]*MarketData, sym string) float64 {
	md := all[sym]
	if md == nil {
		// [2026-09-01 修复] 返回0而非1e9：nil条目排到最后（而非最前）
		// WS大面积断流时不浪费REST配额，让真正有过期数据的币优先兜底
		return 0
	}
	return time.Since(md.Timestamp).Seconds()
}

// addLog 添加日志（onLog回调异步执行，不阻塞调用方）
func (e *Engine) addLog(msg string) {
	log.Printf("[引擎] %s", msg)
	e.mu.Lock()
	e.logs = append(e.logs, fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg))
	if len(e.logs) > e.maxLogs {
		e.logs = e.logs[len(e.logs)-e.maxLogs:]
	}
	e.mu.Unlock()
	if e.onLog != nil {
		go e.onLog(msg) // 异步推送，不阻塞scanCycle/主循环
	}
}

// GetLogs 获取日志
func (e *Engine) GetLogs() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	result := make([]string, len(e.logs))
	copy(result, e.logs)
	return result
}

// IsRunning 是否运行中
func (e *Engine) IsRunning() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.running
}

// UpdateSymbols 更新币种列表
// WSManager 返回WS管理器(诊断接口用)
func (e *Engine) WSManager() *WSManager { return e.ws }

// SymbolCount 返回当前扫描池币种数
func (e *Engine) SymbolCount() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.symbols)
}

// SetScanTopN 设置扫描池上限(默认200取模型列表PF前200, 0=扫描全部)
// [2026-09-03] 前端"全选"按钮将 scanTopN 置 0 以扫描全部模型合格币。
func (e *Engine) SetScanTopN(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.scanTopN = n
}

// IsDemo 返回是否模拟盘模式
func (e *Engine) IsDemo() bool { return atomic.LoadInt32(&e.demoMode) == 1 }

// GetSymbols 返回当前扫描池(白名单币种), 供HTTP接口读取
func (e *Engine) GetSymbols() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]string, len(e.symbols))
	copy(out, e.symbols)
	return out
}

// GetAllSymbols 返回OKX全量可交易SWAP合约(实盘~453), 供前端"全选"扫描全部币
func (e *Engine) GetAllSymbols() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]string, len(e.allSymbols))
	copy(out, e.allSymbols)
	return out
}

func (e *Engine) UpdateSymbols(symbols []string, keepAll bool) {
	// keepAll=true(前端"全选"): 扫描OKX全部可交易SWAP合约, 不受pf14白名单限制, 模型逐币自行判定
	// keepAll=false(分类/默认): 白名单=模型PF>=1.4合格币, 仅保留名单内币
	if !keepAll {
		// [2026-08-31 修复] 白名单改为模型筛选的PF>=1.4币种, 不再用e.symbols(config币)
		whitelist := make(map[string]bool)
		modelSyms := loadModelPf14SymbolsFromEngine()
		for _, s := range modelSyms {
			whitelist[s] = true
		}
		if len(whitelist) == 0 {
			// 兜底: 模型币表读取失败, 退回e.symbols
			e.mu.RLock()
			for _, s := range e.symbols {
				whitelist[s] = true
			}
			e.mu.RUnlock()
		}

		filtered := make([]string, 0, len(symbols))
		for _, s := range symbols {
			if whitelist[s] {
				filtered = append(filtered, s)
			}
		}
		if len(filtered) != len(symbols) {
			e.addLog(fmt.Sprintf("[UpdateSymbols] 过滤非白名单币种: %d→%d币", len(symbols), len(filtered)))
		}
		if len(filtered) == 0 {
			e.addLog("[UpdateSymbols] 前端传入币种全非白名单，保留原白名单")
			return
		}
		symbols = filtered
	}
	// 按当前模式过滤掉本市场没上线的合约，否则前端一更新币种就会把
	// 400+ 实盘合约灌进模拟盘扫描池，重新刷 51001。
	//
	// [2026-08-23 修复启动竞态 v2] 无条件用实盘合约列表过滤。
	//
	// v1 修法(按 e.client.IsDemo() 分支)无效: 启动时序是 client 先 demo=true、
	// 约7秒后才切实盘(日志 06:41:26 过滤 vs 06:41:33 切实盘)。UpdateSymbols 在
	// 该窗口执行时 IsDemo() 仍返回 true → 依旧走模拟盘分支 → 60币被砍到6币。
	//
	// v2: 直接用 GetTradableSymbolsLive()。实盘453合约是模拟盘172的超集，
	// 这里只负责剔除"OKX 根本没这个合约"的脏数据；模拟盘缺失的合约若真去下单
	// 会被 OKX 以 51001 拒绝并进黑名单，不需要在扫描池阶段预先砍掉。
	// okx/client.go:408 的设计注释亦为此意("多选无害")。
	tradable, terr := e.client.GetTradableSymbolsLive("SWAP")
	if terr == nil && len(tradable) > 0 {
		kept := make([]string, 0, len(symbols))
		for _, s := range symbols {
			if tradable[s] {
				kept = append(kept, s)
			}
		}
		if len(kept) > 0 {
			if len(kept) < len(symbols) {
				e.addLog(fmt.Sprintf("[可交易过滤] %d→%d个币种", len(symbols), len(kept)))
			}
			symbols = kept
		}
	}
	e.mu.Lock()
	e.symbols = symbols
	e.mu.Unlock()
	e.addLog(fmt.Sprintf("更新扫描币种: %d个", len(symbols)))
	// 重启WS以订阅新币种(无条件执行: 不依赖e.running, 避免与引擎启动竞态导致重订阅被跳过)
	// 实测: 全选423后scan_pool=423但WS仍订阅20(启动时的config值), 因e.running竞态跳过本段
	if len(symbols) > 0 {
		e.ws.Stop()
		var wsSymbols []string
		for _, s := range symbols {
			if strings.Contains(s, "SWAP") {
				wsSymbols = append(wsSymbols, s)
			} else if strings.Contains(s, "-USDT") {
				wsSymbols = append(wsSymbols, s+"-SWAP")
			} else {
				wsSymbols = append(wsSymbols, s)
			}
		}
		e.addLog(fmt.Sprintf("[WS重订阅] 用%d个币种重启WS(前扫描池%d)", len(wsSymbols), len(symbols)))
		e.ws.Start(wsSymbols, func(sym string, md *MarketData) {
			// 【根治】移除WS回调的持仓平仓检查
			_ = sym
			_ = md
		})
	}
}

// refreshCacheGeneric 通用K线缓存刷新（5m/1H/4H共用，避免3份重复代码）
func (e *Engine) refreshCacheGeneric(bar string, target map[string][]okx.Candle, mu *sync.RWMutex, ts *int64) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[%s缓存刷新PANIC] %v", bar, r)
		}
	}()
	count := 0
	var wg sync.WaitGroup
	var muCount sync.Mutex
	temp := make(map[string][]okx.Candle)

	// [P1-3 Fix] 根据 bar 类型选独立信号量，避免 5m/1H/15m 叠加时抢光共享桶
	var sem chan struct{}
	switch bar {
	case "5m":
		sem = e.apiSem5m
	case "1H":
		sem = e.apiSem1H
	case "15m":
		sem = e.apiSem15m
	default:
		sem = e.apiSem
	}

	// [2026-08-19 Fix] 一次性快照 e.symbols，避免 range 和 len 读到不同版本
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()

	for _, sym := range syms {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			sem <- struct{}{} // [P1-3 Fix] 独立信号量，单类型限流 6 并发
			defer func() { <-sem }()
			candles, err := e.client.GetCandles(s, bar, 300)
			if err == nil && len(candles) > 0 {
				muCount.Lock()
				temp[s] = candles
				count++
				muCount.Unlock()
			}
		}(sym)
	}
	wg.Wait()

	mu.Lock()
	for sym, candles := range temp {
		target[sym] = candles
	}
	mu.Unlock()
	*ts = time.Now().Unix()
	log.Printf("[%s缓存刷新] 完成: %d/%d个币种", bar, count, len(syms))
	// [2026-09-05] z1 截面/市场背景特征(34维模型): 1H 刷新后喂入截面注册表
	if bar == "1H" && len(temp) > 0 {
		signal.UpdateUniverse1H(temp)
	}
}

// refreshWarmupCache 刷新K线缓存（先收集数据，最后一次性写入，不阻塞scanCycle）
func (e *Engine) refreshWarmupCache() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[缓存刷新PANIC] %v", r)
		}
	}()
	e.addLog("[4H缓存刷新] 开始更新K线缓存...")
	count := 0
	var mu sync.Mutex
	var wg sync.WaitGroup

	// 先收集到临时map，不碰warmupCache
	tempCache := make(map[string][]okx.Candle)

	for _, sym := range e.symbols {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			e.apiSem <- struct{}{} // 共享全局信号量
			defer func() { <-e.apiSem }()
			candles, err := e.client.GetCandles(s, "4H", 300)
			if err == nil && len(candles) > 0 {
				mu.Lock()
				tempCache[s] = candles
				count++
				mu.Unlock()
			}
		}(sym)
	}
	wg.Wait()

	// 最后一次性写入warmupCache（短暂持锁，不阻塞scanCycle）
	e._warmupCacheMu.Lock()
	for sym, candles := range tempCache {
		e.warmupCache[sym] = candles
	}
	e._warmupCacheMu.Unlock()

	e._warmupCacheTs = time.Now().Unix()
	e.addLog(fmt.Sprintf("[4H缓存刷新] 完成: %d/%d个币种", count, len(e.symbols)))

	// 刷新后更新所有币种的市场状态分类
	e.ClassifyAll()
}

// SyncBalance 同步余额
func (e *Engine) SyncBalance() {
	bal, err := e.client.GetBalance()
	if err != nil {
		e.addLog(fmt.Sprintf("余额同步失败: %v", err))
		return
	}
	for _, d := range bal.Details {
		if d.Ccy == "USDT" {
			e.setPaperBal(d.AvailBal)
			// 用USDT权益(可用+已锁保证金)，不用全币种总权益
			// 模拟盘有BTC/ETH等测试币，全币种总权益会虚高到$74k
			e.setTotalEq(d.Eq)
		}
	}
	// 更新peakEquity（滚动7天窗口：超过7天重置到当前总权益, 否则只增不减）
	// 【P0修复】必须用 totalEq（总权益=可用+已锁保证金），不能用 paperBal（可用余额）。
	// 旧逻辑用 paperBal → 满仓时可用余额天然暴跌（钱被锁进保证金），系统误判为"回撤"，
	// 把后续每仓无辜缩到 60%。账户一分钱没亏却判定回撤 60%，正反馈越开越砍。
	// 改用 totalEq 后：钱只是从"可用"挪到"已锁"，总权益不变，peak 不被压低。
	currentEq := e.getTotalEq()
	if currentEq <= 0 {
		currentEq = e.getPaperBal() // fallback: 未同步时用可用余额
	}
	now := time.Now().Unix()
	resetAt := atomic.LoadInt64(&e.peakResetBits)
	if now-resetAt > 7*86400 {
		atomic.StoreUint64(&e.peakEquity, math.Float64bits(currentEq))
		atomic.StoreInt64(&e.peakResetBits, now)
	} else {
		for {
			old := atomic.LoadUint64(&e.peakEquity)
			if math.Float64frombits(old) >= currentEq {
				break
			}
			if atomic.CompareAndSwapUint64(&e.peakEquity, old, math.Float64bits(currentEq)) {
				break
			}
		}
	}
	e.addLog(fmt.Sprintf("余额已同步: $%.2f (总权益 $%.2f)", e.getPaperBal(), e.getTotalEq()))
}

// SetLeverage 设置杠杆倍数
func (e *Engine) SetLeverage(lever string) {
	var l int
	fmt.Sscanf(lever, "%d", &l)
	if l >= 1 && l <= 125 {
		e.mu.Lock()
		e.leverage = l
		e.mu.Unlock()
		e.addLog(fmt.Sprintf("杠杆设置: %dx", l))
	}
}

// SetClient 设置OKX客户端（模式切换用）
func (e *Engine) SetClient(c *okx.Client) {
	e.mu.Lock()
	e.client = c
	e.mu.Unlock()
	// 同步更新executor的client
	e.executor.SetClient(c)
}

// GetExecutor 获取交易执行器
func (e *Engine) GetExecutor() *trade.Executor {
	return e.executor
}

// GetMonitor 获取监控器
func (e *Engine) GetMonitor() *Monitor {
	return e.monitor
}

// GetFrontendWS 获取前端WS
func (e *Engine) GetFrontendWS() *FrontendWSServer {
	return e.frontendWS
}

// SetFrontendWS 设置前端服务器
func (e *Engine) SetFrontendWS(ws *FrontendWSServer) {
	e.frontendWS = ws
}

// SetOnLog 设置日志回调
func (e *Engine) SetOnLog(fn func(string)) {
	e.onLog = fn
}

// SetMLEngine 注入ML引擎, 把策略路由切到ML决策路径 (main.go 启动时调用)
func (e *Engine) SetMLEngine(ml *signal.MLEngine) {
	if ml == nil {
		return
	}
	e.strategyRouter = signal.NewStrategyRouterML(e.sigEngine, ml)
	// 注入实时数据回调
	e.strategyRouter.SetRealtimeDataProvider(e.GetRealtimeData)
	e.addLog(fmt.Sprintf("[ML] 模型已注入策略路由 (%d特征/%d分类)", ml.FeatureCount(), ml.NumClass()))
}

// GetRealtimeData 获取指定币种的实时数据 (funding rate + OBI)
func (e *Engine) GetRealtimeData(symbol string) (fundingRate float64, obi float64) {
	e.realtimeDataMu.RLock()
	defer e.realtimeDataMu.RUnlock()
	if data, ok := e.realtimeData[symbol]; ok {
		return data.fundingRate, data.obi
	}
	return 0, 0
}

// SetRealtimeData 设置实时数据
func (e *Engine) SetRealtimeData(symbol string, fundingRate float64, obi float64) {
	e.realtimeDataMu.Lock()
	defer e.realtimeDataMu.Unlock()
	e.realtimeData[symbol] = struct {
		fundingRate float64
		obi         float64
	}{fundingRate, obi}
}

// FetchRealtimeData 从OKX获取funding rate和OBI
func (e *Engine) FetchRealtimeData(symbol string) {
	// funding rate
	funding, err := e.client.GetFundingRate(symbol)
	if err == nil && funding != nil {
		// 同时获取OBI
		bids, asks, err := e.client.GetOrderBook(symbol, 5)
		var obi float64
		if err == nil && len(bids) > 0 && len(asks) > 0 {
			bidVol, askVol := 0.0, 0.0
			for _, b := range bids {
				bidVol += b
			}
			for _, a := range asks {
				askVol += a
			}
			if bidVol+askVol > 0 {
				obi = (bidVol - askVol) / (bidVol + askVol)
			}
		}
		fundingRate, _ := strconv.ParseFloat(funding.Rate, 64)
		e.SetRealtimeData(symbol, fundingRate, obi)
	}
}
func (e *Engine) GetMLEngine() *signal.MLEngine {
	if e.strategyRouter == nil {
		return nil
	}
	return e.strategyRouter.MLEngine()
}

// SetDemoMode 记录当前下单账户环境（main.go 切 Key 时调用）
func (e *Engine) SetDemoMode(demo bool) {
	var v int32
	if demo {
		v = 1
	}
	atomic.StoreInt32(&e.demoMode, v)
	// 同步到WS管理器：否则wsManager.demo永远false→连实盘WS端点(ws.okx.com)，
	// 但账户是模拟盘→推流异常(冻价/不对)→B方案持续假阳性触发重连风暴。
	// 必须在每次切模式时同步，确保wsEndpoint()返回正确的模拟盘/实盘地址。
	if e.ws != nil {
		e.ws.SetDemo(demo)
	}
}

// GetStatus 获取引擎状态
func (e *Engine) GetStatus() map[string]interface{} {
	e.mu.RLock()
	defer e.mu.RUnlock()
	// mode 必须反映真实下单账户：旧代码写死 "live"，模拟盘余额被当成实盘看，
	// 前端显示 $69 而实盘只有 $9.68。
	mode := "live"
	if atomic.LoadInt32(&e.demoMode) == 1 {
		mode = "demo"
	}
	return map[string]interface{}{
		"running":    e.running,
		"mode":       mode,
		"tradeType":  "contract",
		"leverage":   fmt.Sprintf("%d", e.leverage),
		"marginMode": "isolated",
		"balance":    e.getPaperBal(),
		"totalEq":    e.getTotalEq(),
		"positions":  len(e.executor.GetPositions()),
		"symbols":    len(e.symbols),
		"goroutines": runtime.NumGoroutine(),
		"logs":       e.logs,
	}
}

// priceStr 通用价格格式化（根据价格大小自动选择精度）
func priceStr(p float64) string {
	if p >= 1000 {
		return fmt.Sprintf("%.1f", p)
	} else if p >= 1 {
		return fmt.Sprintf("%.4f", p)
	} else if p >= 0.01 {
		return fmt.Sprintf("%.6f", p)
	} else if p >= 0.0001 {
		return fmt.Sprintf("%.8f", p)
	}
	return fmt.Sprintf("%.10f", p)
}

// watchdog 看门狗
func (e *Engine) watchdog() {
	for {
		time.Sleep(30 * time.Second)
		e.mu.RLock()
		if !e.running {
			e.mu.RUnlock()
			return
		}
		e.mu.RUnlock()
		lastBeat := atomic.LoadInt64(&e._lastMainLoopBeat)
		if lastBeat > 0 && time.Since(time.Unix(lastBeat, 0)) > 2*time.Minute {
			e.addLog("[看门狗] 主循环可能卡住，重新同步持仓")
			e.executor.SyncFromOKX()
		}
	}
}

// memoryMonitor 内存监控
func (e *Engine) memoryMonitor() {
	for {
		time.Sleep(5 * time.Minute)
		e.mu.RLock()
		if !e.running {
			e.mu.RUnlock()
			return
		}
		e.mu.RUnlock()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		memMB := float64(m.Alloc) / 1024 / 1024
		if memMB > 200 {
			e.addLog(fmt.Sprintf("[内存警告] %.0fMB > 200MB", memMB))
		}
		runtime.GC()
	}
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// monitorPipeline [2026-08-13 B落地] 实时平仓评分器数据管线(Z管线)
// 每500ms拉所有持仓币的实时上下文(未闭合5m根影线 + 近3根闭合根斜率 + OBI盘口压),
// 写入 pos.RealtimeWickHi/Lo/Mom/OBI。CheckProfitProtection 只读此缓存算分(不每tick调API)。
// 限频: K线500ms, OBI每2s(防OKX限流20次/2秒)。
// 容错: API失败跳过本轮, 不影响其他币。
func (e *Engine) monitorPipeline() {
	ticker := time.NewTicker(500 * time.Millisecond)
	obiTicker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	defer obiTicker.Stop()
	var lastOBI time.Time
	for range ticker.C {
		positions := e.executor.GetPositions()
		if len(positions) == 0 {
			continue
		}
		now := time.Now()
		doOBI := now.Sub(lastOBI) >= 2*time.Second
		for _, pos := range positions {
			sym := pos.Symbol
			// 未闭合5m根(影线) —— 通过 UpdatePositionField 写回原对象(深拷贝副本写回无效)
			if candles, err := e.client.GetCandles(sym, "5m", 1); err == nil && len(candles) > 0 {
				last := candles[0]
				rng := last.High - last.Low
				if rng > 0 {
					hi := (last.High - last.Close) / rng
					lo := (last.Close - last.Low) / rng
					e.executor.UpdatePositionField(sym, func(p *trade.Position) {
						p.RealtimeWickHi = hi
						p.RealtimeWickLo = lo
					})
				}
			}
			// 近3根闭合根斜率(从cache5m读, 避免额外API)
			e._cache5mMu.RLock()
			c5 := e.cache5m[sym]
			e._cache5mMu.RUnlock()
			if len(c5) >= 4 { // 至少3根闭合+当前
				n := len(c5)
				s1 := c5[n-3].Close - c5[n-4].Close
				s2 := c5[n-2].Close - c5[n-3].Close
				s3 := c5[n-1].Close - c5[n-2].Close
				// 做多: 连续3根跌且加速(更负)=反向强, mom负向
				var mom int
				if pos.Side == "buy" {
					if s1 < 0 && s2 < 0 && s3 < 0 && s3 <= s2 {
						mom = -1
					} else {
						mom = 0
					}
				} else {
					if s1 > 0 && s2 > 0 && s3 > 0 && s3 >= s2 {
						mom = 1
					} else {
						mom = 0
					}
				}
				e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.RealtimeMom = float64(mom) })
			}
			// OBI盘口压(每2s)
			if doOBI {
				if bids, asks, err := e.client.GetOrderBook(sym, 5); err == nil {
					// GetOrderBook 返回纯 size 数组 [s0,s1,...]（已在 client.go 提取时丢弃价格），直接累加全部元素
					var bidVol, askVol float64
					for _, b := range bids {
						bidVol += b
					}
					for _, a := range asks {
						askVol += a
					}
					if bidVol+askVol > 0 {
						obi := (bidVol - askVol) / (bidVol + askVol) // -1~1, 负=净卖压
						e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.RealtimeOBI = obi })
					}
				}
			}
			e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.RealtimeUpdated = now })
		}
		if doOBI {
			lastOBI = now
		}
	}
}

// checkPositionPrice 检查单个持仓的价格（WS回调驱动，毫秒级）
func (e *Engine) checkPositionPrice(pos *trade.Position, price float64) {
	pnl := 0.0
	if pos.Side == "buy" {
		pnl = (price/pos.EntryPrice - 1)
	} else {
		pnl = (1 - price/pos.EntryPrice)
	}

	// 正在平仓中的持仓不重复触发止损/止盈（防止并发goroutine重复调用ClosePosition）
	// [Fix10] 用executor.IsClosing()读原始position的Closing标志，而非副本（副本可能过时）
	if e.executor.IsClosing(pos.Symbol) {
		return
	}
	// 冷却中的持仓不触发（51115平仓失败后5分钟冷却，防止疯狂重试）
	if e.executor.IsInCooldown(pos.Symbol) {
		return
	}

	// 盈利回撤保护（只触发一次平仓，日志最多30秒打一次）
	if close, reason := e.executor.CheckProfitProtection(pos, price); close {
		// 读原始position标记（副本可能过时导致重复触发）
		if !e.executor.IsProfitProtectTriggered(pos.Symbol) {
			// 标记写回executor原始position（不是副本）
			e.executor.MarkProfitProtectTriggered(pos.Symbol)
			e.addLog(fmt.Sprintf("[盈利保护] %s 触发平仓 %s", pos.Symbol, reason))
			go e.executor.ClosePosition(pos.Symbol, reason)
		} else {
			now := time.Now()
			if now.Sub(pos.LastPPLog) > 30*time.Second {
				e.executor.UpdateLastPPLog(pos.Symbol)
				e.addLog(fmt.Sprintf("[盈利保护] %s 等待平仓中 %s", pos.Symbol, reason))
			}
		}
		return
	}

	// 插针保护：暂停止损以躲过影线。
	// 但价格已经越过止损线时必须放行 —— 否则连续急变会让计数器反复续期，
	// 止损被永久豁免直到强平（07-30 ACH 实亏 -3.21 就是这么来的）。
	if pos.PinProtectedCount > 0 {
		crossed := pos.StopLoss > 0 &&
			((pos.Side == "buy" && price <= pos.StopLoss) ||
				(pos.Side == "sell" && price >= pos.StopLoss))
		if !crossed {
			return
		}
		e.addLog(fmt.Sprintf("[插针保护] %s 价格已越过止损线 %.6f，放行止损",
			pos.Symbol, pos.StopLoss))
	}

	// 【v1.35.2】L1本地止损检查去掉 —— 实盘由OKX OCO保护单服务端触发，本地不再重复检查
	// 回测器通过 hitSL 判定模拟OCO效果，保持对齐

	// 止盈（零值防护：TakeProfit=0时跳过）
	// [P1-5 Fix] 止盈前先检查 OCO 是否已触发：若 OCO 已触发则仓位已不存在，ClosePosition 会报 51023
	if pos.TakeProfit > 0 && pos.Side == "buy" && price >= pos.TakeProfit {
		// 检查 OCO 状态：若已无保护单，说明 OCO 已触发，跳过本地平仓
		if algos, err := e.client.GetPendingProtectAlgos(pos.Symbol); err == nil && len(algos) == 0 && pos.AlgoID != "" {
			log.Printf("[L1止盈] %s OCO已触发(无保护单)，跳过本地止盈", pos.Symbol)
			return
		}
		e.addLog(fmt.Sprintf("[L1止盈] %s price=%.4f tp=%.4f pnl=%.2f%%", pos.Symbol, price, pos.TakeProfit, pnl*100))
		go e.executor.ClosePosition(pos.Symbol, "L1止盈")
		return
	}
	if pos.TakeProfit > 0 && pos.Side == "sell" && price <= pos.TakeProfit {
		if algos, err := e.client.GetPendingProtectAlgos(pos.Symbol); err == nil && len(algos) == 0 && pos.AlgoID != "" {
			log.Printf("[L1止盈] %s OCO已触发(无保护单)，跳过本地止盈", pos.Symbol)
			return
		}
		e.addLog(fmt.Sprintf("[L1止盈] %s price=%.4f tp=%.4f pnl=%.2f%%", pos.Symbol, price, pos.TakeProfit, pnl*100))
		go e.executor.ClosePosition(pos.Symbol, "L1止盈")
		return
	}
}

// normDeviation 标准化异常度 = |偏离度|/ATR%（相对自身波动越反常越优先）。
// ATR 取不到(atrPct==0)时回退原始偏离度绝对值，避免除零。供 scanCycle 排序复用。
func normDeviation(sig *signal.Signal) float64 {
	if sig == nil {
		return 0
	}
	abs := sig.Deviation
	if abs < 0 {
		abs = -abs
	}
	if sig.AtrPct > 0 {
		abs /= sig.AtrPct
	}
	return abs
}

// indexOfSymbol 返回symbol在slice中的下标，找不到返回-1
func indexOfSymbol(syms []string, sym string) int {
	for i, s := range syms {
		if s == sym {
			return i
		}
	}
	return -1
}

// cleanExpiredCooldowns 清理已过期的信号冷却条目（防map无限膨胀）
func (e *Engine) cleanExpiredCooldowns() {
	e.signalCooldownMu.Lock()
	defer e.signalCooldownMu.Unlock()
	now := time.Now().Unix()
	for sym, until := range e.signalCooldown {
		if now >= until {
			delete(e.signalCooldown, sym)
		}
	}
}

// loadModelPf14SymbolsFromEngine 读取模型筛选产出的 PF>=1.4 币种列表
// [2026-08-31 修复] 引擎白名单改用模型348币, 不再用e.symbols(config 200币, 与模型交集仅151)
func loadModelPf14SymbolsFromEngine() []string {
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
	// [2026-09-05] 并入 z1_pf14 分类(34维无泄漏模型 OOS 达标币, 来自 frontend/smart_coins.json):
	// 否则前端选 Z1精选 时被旧 pf14 白名单过滤到只剩交集(~33币)
	z1 := loadZ1Pf14Symbols()
	if len(z1) > 0 {
		seen := make(map[string]bool, len(parsed.Pf14)+len(z1))
		for _, s := range parsed.Pf14 {
			seen[s] = true
		}
		for _, s := range z1 {
			if !seen[s] {
				parsed.Pf14 = append(parsed.Pf14, s)
				seen[s] = true
			}
		}
	}
	return parsed.Pf14
}


// loadZ1Pf14Symbols 读取 frontend/smart_coins.json 的 z1_pf14 分类币种 (z1 模型 OOS 达标)
func loadZ1Pf14Symbols() []string {
	exePath, err := os.Executable()
	if err != nil {
		return nil
	}
	base := filepath.Dir(exePath)
	candidates := []string{
		filepath.Join(base, "frontend", "smart_coins.json"),
		filepath.Join(base, "smart_coins.json"),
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
		Categories map[string]struct {
			Coins []struct {
				Symbol string `json:"symbol"`
			} `json:"coins"`
		} `json:"categories"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}
	cat, ok := parsed.Categories["z1_pf14"]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(cat.Coins))
	for _, c := range cat.Coins {
		if c.Symbol != "" {
			out = append(out, c.Symbol)
		}
	}
	return out
}
