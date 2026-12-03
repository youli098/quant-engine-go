package engine

import (
	"math"
	"os"
	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
	"strconv"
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
	audit           *AuditLogger // 交易审计日志
	mu              sync.RWMutex
	running         bool
	client          *okx.Client
	frontendWS      *FrontendWSServer
	ws              *WSManager
	sigEngine       *signal.Engine
	strategyRouter  *signal.StrategyRouter // 策略路由器(根据市场状态选策略)
	v2Bridge        *V2Bridge              // [架构接线] v2 可插拔策略桥; 非 nil 时优先于 strategyRouter.Evaluate
	executor        *trade.Executor
	symbols         []string
	allSymbols      []string // OKX全量可交易SWAP合约(实盘~453), 前端"全选"扫描全部币用
	maxPos          int
	maxPosCrypto    int // [2026-12-03] 加密超额床位上限(0=关闭); 美股仍受 maxPos 限制
	leverage        int
	fee             float64
	marginPerPosPct float64 // [P1-5 已弃用] 原每仓目标保证金占总权益比例（config: margin_per_pos_pct）。
	//   [P2-⑥ 2026-10-21 口径修正] 现役真实 sizing 口径 = 权益×0.5×scoreFactor×balanceFactor,
	//   再被"权益/槽数×0.95"单仓封顶钳制(engine_scan.go maxPerPos) —— **不是** StakePct 0.10
	//   (account.stake_pct 只是 config 声明值, 未参与现役计算)。本字段不再参与计算, 仅为兼容保留。
	maxAccountLeverage  float64 // 全账户名义值/权益 上限（config: max_account_leverage）
	wsCandidateLimit    int     // WS候选订阅上限(config: ws_candidate_limit, 默认120, 单IP推流安全区)
	paperBalBits        uint64  // 存储float64的bit pattern,用atomic读写(可用余额)
	totalEqBits         uint64  // 存储float64的bit pattern,用atomic读写(总权益=可用+已锁保证金)
	logs                []string
	maxLogs             int
	onLog               func(string)
	Version             string                  // [2026-08-14 版本标识] 启动后由git describe填充, 写入trades.db区分版本数据
	cfgHash             string                  // [2026-09-14 配置指纹] 模型+阈值+risk段的sha256前12位, 见 SetCfgHash
	lastWasFull         bool                    // 仓位满日志去重: 仅状态变化时打印
	warmupCache         map[string][]okx.Candle // K线预热缓存（4H，用于regime分类和fallback）
	_warmupCacheMu      sync.RWMutex            // 缓存读写锁
	_warmupCacheTs      int64                   // 缓存最后更新时间戳
	cache5m             map[string][]okx.Candle // 5m K线缓存（入场信号用）
	lastFallbackRound   int64                   // 全局兜底冷却时间戳(Unix秒, atomic用)
	_cache5mMu          sync.RWMutex
	_cache5mTs          int64
	cache1H             map[string][]okx.Candle // 1H K线缓存（方向判断用, 与回测器 cDir=c1 同源: recentUp/Down 走1H闭合）
	btcTrend            btcTrendBook            // [G1] BTC 30天因果趋势簿 (btc_trend.go)
	btc6h               btc6hBook               // [10-22] BTC 6h 涨跌幅簿 (longCrashGate 用)
	btc24h              btc6hBook               // [10-29] BTC 24h 涨跌幅簿 (extreme_dip_long 用)
	coinTrend           coinTrendBook           // [S3] 每币30天因果趋势簿 (coin_trend.go)
	_cache1HMu          sync.RWMutex
	_cache1HTs          int64
	cache15m            map[string][]okx.Candle // 15m K线缓存（方向过滤用, 回测最优DIR=15m）
	_cache15mMu         sync.RWMutex
	_cache15mTs         int64
	_instrumentsCache   []okx.Instrument // 合约规则缓存
	_instrumentsCacheTs int64            // 缓存时间戳
	// [2026-09-13 清理] 原 _lastPosSync 字段已删: 全项目从未读写过, 且与主循环局部变量
	//   lastPosSync 几乎同名, 是上一轮定时器改造半成品的误写来源。定时器基准一律用局部变量。
	_lastMainLoopBeat int64 // 主循环心跳时间戳
	_scanPriceSkip    atomic.Int64
	_scan4hSkip       atomic.Int64
	// [2026-09-25 #16] 原 _scanStaleSkip 把 5m 过期与 4H 过期混在一个数里,
	//   5m 拉取出问题时(如拉不满120根)会被 4H 的正常滞后淹没, 排查时无法区分。
	_scan5mStale atomic.Int64 // 5m缓存不足120根或滞后>max5mLagMs(12min)跳过数
	_scan4hStale atomic.Int64 // 4H缓存滞后>max4HLagMs(6h)跳过数
	_scanEval    atomic.Int64
	// [2026-09-25 #16] 扫描漏斗补齐: 此前冷却/信号冷却/持仓三类跳过只算不报(或完全不算),
	//   "为什么没信号"里最大的一块原因不可见。
	_scanCool       atomic.Int64 // 执行器冷却/黑名单跳过数(IsCooldownFast)
	_scanSigCool    atomic.Int64 // 信号冷却跳过数(signalCooldown, 如杠杆刹车后180s)
	_scanHold       atomic.Int64 // 已持仓跳过数
	_scanSig        atomic.Int64 // 过线信号数(评估后 sig!=nil)
	_zeroCandLogAt  atomic.Int64 // [2026-09-25 #16] 0候选节流日志时间戳(Unix秒), 5分钟一条
	_monitorCycle   int
	_lastMonitorLog time.Time // [2026-09-08] 持仓心跳改为30秒时间驱动(原价格驱动周期不定, 用户看不清持仓状态)
	_lastBalLog     time.Time // [2026-09-28] 余额日志节流30秒(与持仓监控同频)
	_budgetLogKey   string    // [2026-09-25 3-13] 开仓预算日志去重键
	_budgetLogAt    time.Time // [2026-09-25 3-13] 开仓预算日志上次时间
	_scanning       int32     // 原子标志：scanCycle是否正在运行（防止重入堆积）
	_checkingL1     int32     // 原子标志：checkL1Stops是否正在运行（防止重入堆积）
	_checkingPin    int32     // 原子标志：checkPinProtection是否正在运行（防止重入堆积）
	_broadcasting   int32     // 原子标志：broadcastPrices是否正在运行（防止重入堆积）
	// [2026-09-13 P0] 初始持仓是否已从OKX导入本地记录。
	// 未置1前 scanCycle 一律不开新仓 —— 否则会拿"已有0仓"去算开仓额度, 与OKX上已有仓位叠加超CAP。
	_initialPosSynced   int32
	_syncingBalance     int32 // [2026-09-13] 原子标志：SyncBalance 是否正在运行（防止慢轮时堆积）
	_syncingPos         int32 // [2026-09-13 P1-2 审计修复] SyncFromOKX 防重入（慢轮堆积会并发写持仓）
	_checkingPosTimeout int32 // [2026-09-25 3-8] CheckPositions 防重入（每候选一次网络请求，堆积=打爆限流）
	_checkingNaked      int32 // [2026-09-25 3-8] CheckNakedPositions 防重入（同上）
	_refreshingCache    int32 // 原子标志：refreshWarmupCache是否正在运行（防止重入堆积）
	// 【P0修复 2026-08-11】5m/1H/15m 缓存刷新各自的重入守卫。
	// 原因：主循环每 cycle%12（=24秒）无条件 `go refreshCacheGeneric` 三次，
	// 而单次刷新要为 427 个币各起一个 goroutine 全部排队在 apiSem(容量12)+
	// 公开限流桶(8.3 req/s) 上，实测一轮需 ~51 秒、三轮叠加 ~154 秒 >> 24 秒触发间隔。
	// 结果每 24 秒净积压 ~1281 个 goroutine（实测 46/秒，30 分钟涨到 6.6 万、内存 728MB）。
	// warmupCache(L398)本来就有 CAS 守卫，这三个是遗漏。
	_refreshing5m  int32 // 原子标志：5m缓存刷新是否正在运行
	_refreshing1H  int32 // 原子标志：1H缓存刷新是否正在运行
	_refreshing15m int32 // 原子标志：15m缓存刷新是否正在运行
	// [2026-09-26 P0] 4H 初始预热优先闸门: 置1期间 5m/1H 刷新让路, 4H 独占公开限速桶。
	//   根因: 5m(冷启动~2095请求×5页/币)+1H(~419)+4H(~369) 同时抢 publicLimit(8.3 req/s),
	//   4H 轻量请求被 5m 重请求饿死, 实测 9 分钟才就绪(4H 只需 ~44 秒)。
	//   拉得快的(4H单页/币)往前排, 拉得慢的(5m五页/币)往后排。
	_warmup4HPending int32
	_scanOffset      int                   // 分批扫描偏移量
	_scanBatchSize   int                   // 每批扫描币种数
	scanTopN         int                   // [2026-09-03] 扫描池上限: 默认200(取模型列表PF前200), 0=扫描全部(前端全选按钮)
	signalCooldown   map[string]int64      // 信号冷却: 币种→下次允许重新生成信号的时间戳(Unix秒)。因杠杆刹车等未开仓的币短期不再重复EvaluateMTF(防刷屏+省算力)
	signalCooldownMu sync.RWMutex          // 保护signalCooldown并发读写(Phase1并行goroutine读 + 开仓循环写)
	_no4HLogAt       map[string]int64      // [2026-09-16] 无4H缓存跳过日志限流: 币种→上次打印unix秒
	_no4HMu          sync.Mutex            // 保护_no4HLogAt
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
	apiSem4H         chan struct{}         // [加速] 4H缓存独立信号量(12槽, 对齐5m)
	apiSem15m        chan struct{}         // [P1-3 Fix] 15m缓存独立信号量(6槽)
	// WS价格冻结检测(方案D): Timestamp在走但Price不更新(假活跃/冻结)
	// 正常币Price每秒微小波动, lastPrice会持续更新; 冻结币Price卡死, lastChange停滞
	wsFreezeMu         sync.Mutex
	wsPriceLastValue   map[string]float64 // symbol → 上次见到的WS价格
	wsPriceLastChange  map[string]int64   // symbol → 最后价格变化unix时间戳
	wsPriceLastREST    map[string]int64   // [2026-09-25 3-9] symbol → 上次REST兜底unix时间戳
	openedSinceStart   map[string]bool    // 主循环启动后开过仓的币种集合（防启动goroutine误杀）
	openedSinceStartMu sync.Mutex         // 保护openedSinceStart并发读写
	// [P2-⑤] 原 recentCloses/recentClosesMu 已删: 全项目只有 New() 里 make, 从未读写,
	//   是"防幽灵仓重新导入"的半成品死状态(幽灵仓实际由 trade.SyncFromOKX 处理)。
	_fundingLoopRunning int32 // [P2-③] fundingRefreshLoop 全局唯一标志(防 Start 重入堆叠)
	// 实时数据缓存 (用于ML特征)
	realtimeDataMu sync.RWMutex
	realtimeData   map[string]struct {
		fundingRate float64
		obi         float64
	}
	// [P2-10 告警埋点] 数据新鲜度/信号频率/单日亏损告警状态。只打日志, 绝不触发任何交易动作。
	alertConfig  alertCfg             // [P2-14] vol_target_sizing 开关 + 日亏损告警阈值(config.json/env)
	alertMu      sync.Mutex           // 保护信号频率窗口状态(scan goroutine 与主循环并发)
	sigHourStart time.Time            // 当前信号计数小时窗口起点
	sigHourTick  time.Time            // 上次告警检查时间(用于停机空窗检测)
	sigHourCount int                  // 当前小时过线信号数
	sigHourHist  []float64            // 滑动窗口: 最近24个整小时的信号数(自适应均值基准, 不硬编码)
	sigSeen      map[string]time.Time // [2026-09-30] 信号去重: (币|方向)→上次放行时刻(同信号30秒重发曾灌水频率告警54/h)
	// [2026-11-24 A+] 近期出过信号的币(币→unix秒), 供 5m 刷新排序用(纯排队优先级, 不参与交易决策)。
	//   实测: 实盘 79 笔里 100% 的币在开仓前 24h 内出过信号, 6h 内 97%(随机基线 7%)。
	sigRecentMu sync.Mutex
	sigRecent   map[string]int64
	sigZeroRun  int // 连续0信号的完整小时数
	// [日亏熔断 2026-10-12] 当日(CST)已实现盈亏快照(60s 缓存): [告警]与[熔断]共用一次 DB 查询。
	//   原 alertLossChk 节流字段并入本缓存(查询节流即缓存 TTL), 死字段删除。
	dayPnlMu  sync.Mutex
	dayPnlAt  time.Time
	dayPnlDay string
	dayPnlVal float64
	dayPnlN   int
}

const (
	minMarginPerPos = 0.10 // 单仓最低保证金（低于此值不开仓）
	minNotional     = 5.0  // 单仓最低名义价值（低于此值不够覆盖手续费）
)

// asiaShanghai 时段门时区（UTC+8），与 internal/risk.AsiaShanghai 同源。
var asiaShanghai = time.FixedZone("CST", 8*3600)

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
	// [2026-10-29 P0] 观察模式的床位必须按影子权益算: 真账户被强平归零后 totalEq=$0.01
	//   → floor(0.01*0.95/1.5)=0 → 夹到「至少1仓」, 影子最多只能占 1 床(设计 4 床)。
	//   与 engine_scan 的 totalEquity / engine_size 的 totalEq 同源: 全链路只用一条权益曲线。
	if trade.IsObserveOnly() && e.executor != nil {
		if seq := e.executor.ShadowEquityOr(bal); seq > 0 {
			bal = seq
		}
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

// IsStopping [P1-3] 引擎是否已停止/停止中（Stop()/SetStopping() 会把 running 置 false）。
// openWithTimeout 的 goroutine 在真正 OpenPosition 下单前必须复检：
// 60s 超时后该 goroutine 不会被取消，迟到仍会下单 → 与主循环后续开仓叠加超开。
// 契约(见 engine_core.go P0-3): SetStopping() ⟹ IsStopping()==true（SetStopping 同步清
// running，保证全局 stop 位与本方法不矛盾）；Start() 重新置 running 后恢复 false。
func (e *Engine) IsStopping() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return !e.running
}

// paperBal原子读写（多goroutine安全）- 可用余额
func (e *Engine) getPaperBal() float64 {
	return math.Float64frombits(atomic.LoadUint64(&e.paperBalBits))
}
func (e *Engine) setPaperBal(v float64) {
	atomic.StoreUint64(&e.paperBalBits, math.Float64bits(v))
}

// gateBalance 返回「开仓余额闸」使用的余额口径。
//
// [2026-10-29 P0] 观察模式下影子账户与真账户资金完全隔离: 真账户可能被强平/划转打到 $0,
// 而影子仍按自己的权益曲线滚。改动前 engine_scan.go 的两道余额闸直接用 getPaperBal()
// (真账户可用余额), 真账户一归零就把 ObserveOnly 的影子开仓分支(OpenShadowPosition)饿死:
//
//	10-28 20:59 INIT 强平 → 余额 $0.01 → 此后影子 0 笔 / 🟢🟢 0 条
//	10-29 06:00~07:02 17 个「全闸通过」信号全部死在 [跳过开仓] 可用余额$0.01 < $0.5
//
// 实盘模式(observe_only=false)返回 paperBal，与改动前逐位一致 —— 实盘行为零变化。
func (e *Engine) gateBalance() float64 {
	if trade.IsObserveOnly() && e.executor != nil {
		if seq := e.executor.ShadowEquityOr(0); seq > 0 {
			return seq
		}
	}
	return e.getPaperBal()
}

// totalEq原子读写 - 总权益(可用+已锁保证金)
func (e *Engine) getTotalEq() float64 {
	return math.Float64frombits(atomic.LoadUint64(&e.totalEqBits))
}
func (e *Engine) setTotalEq(v float64) {
	atomic.StoreUint64(&e.totalEqBits, math.Float64bits(v))
}

// New 创建引擎
