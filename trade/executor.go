package trade

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"quant-engine/internal/risk"
	"quant-engine/okx"
	"quant-engine/signal"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 日志辅助函数 (与 engine/logger.go 同格式)
// [2026-09-28 修复] 原实现 logInfo 调自己 → 无限递归 → 栈溢出。改为 log.Printf。
func logInfo(module, format string, args ...interface{}) {
	log.Printf("[INFO ] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logWarn(module, format string, args ...interface{}) {
	log.Printf("[WARN ] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logError(module, format string, args ...interface{}) {
	log.Printf("[ERROR] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logDebug(module, format string, args ...interface{}) {
	log.Printf("[DEBUG] [%s] %s", module, fmt.Sprintf(format, args...))
}

// envFloat 读环境变量(回测/实盘同逻辑, 评分器gate从env注入, 默认40)
func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// Executor 交易执行器
type Executor struct {
	client *okx.Client
	// [2026-10-21 必修①③④] 测试/幂等注入点(默认nil走client真实现):
	//   fillsFetcher     — fills 查询注入(①超时锚点反推/③记账预取统一走它, 单测可零网络);
	//   placeIOCWithID / placePostOnlyWithID / orderByClOrdID — 幂等clOrdID下单契约
	//     (okx层另一路实现 PlaceOrderIOCWithID/PlaceOrderPostOnlyWithID/GetOrderByClOrdID,
	//      本文件通过 orderWithIDAPI 接口断言自动接入, 接口未落地前保持旧行为+保守断路)。
	fillsFetcher        func(symbol string, limit int) ([]okx.Fill, error)
	placeIOCWithID      func(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error)
	placePostOnlyWithID func(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error)
	orderByClOrdID      func(instID, clOrdID string) (exists bool, filled bool, accFillSz string, err error)
	orderPlaceTimeout   time.Duration // 0=15s 默认; 单测缩短模拟超时
	// entryTimeCache [必修①] fills反推开仓时刻的TTL缓存(30s), 避免每轮CheckPositions/看门狗打API。
	entryTimeMu    sync.Mutex
	entryTimeCache map[string]entryTimeRec
	entryWarned    map[string]bool // EntryTimeApprox反推失败logWarn一次(每symbol)
	noPosRounds    map[string]int  // [2026-08-15 对症修复] 某symbol连续2轮OKX返回0持仓才删本地记录, 防SyncFromOKX查询抖动误删成孤儿单
	syncFollowBusy int32           // [2026-11-29 A1] 首轮防抖后的 4s 复核轮是否在途(CAS), 防重复派发
	mu             sync.RWMutex
	positions      map[string]*Position // 当前持仓(只装实盘仓; 影子仓在 shadowPos, 见下)
	// shadowPos [2026-11-24 影子分表] 影子持仓表, 与 e.positions 彻底分离。
	//   动机: 并行影子(实盘+影子同时跑)时, 若两者共用 e.positions, 实盘一侧 26 处遍历 +
	//   裸奔看门狗(nakedSuspects: 影子 AlgoID="" 会被判裸奔→发真单) / OCO 覆盖校验(会给影子挂真单)
	//   / 插针保护 全部会误伤影子或误伤实盘。分表后实盘代码一行不用改 —— 它天然看不见影子。
	shadowPos map[string]*Position
	// shadowCooldowns [2026-11-24] 影子自己的重入冷却表。
	//   原来 shadowClose 直接调 setCooldownByPnl —— 那是**实盘共用**的风控状态机, 一次平仓会同时改
	//   e.cooldowns(30min 冷却) / e.lossStreak(连亏2笔→24h) / e.coinDayLoss(日内亏损闸) / e.recentPnl(动态空闸),
	//   等于影子亏两笔就能把一枚币给实盘封 24 小时。并行影子必须完全隔离。
	shadowCooldowns map[string]time.Time
	cooldowns       map[string]time.Time // 冷却计时
	lossStreak      map[string]int       // [2026-09-22 连亏冷却] 同币连续亏损笔数
	recentPnl       []float64            // [动态空闸 2026-10-15] 最近已实现盈亏(U)旧→新(≤16), shortDynCapGate 均值源
	// [10-22 招二形态闸] 各币当日(CST自然日)累计已实现亏损(U, 只累负, 盈利不清零)。
	//   longRegimeGate 用 SymDayLossU[sym]/Equity 判"该币今天已经亏掉多少个点权益"。
	//   日期按 CST 切换时整表重置; nil = 当日无平仓。
	coinDayLoss    map[string]float64
	coinDayLossDay string
	blacklist      map[string]time.Time // 黑名单
	dailyHaltDay   string               // [日亏熔断 2026-10-12] 熔断触发日 "2006-01-02"(CST, ""=未熔断), 随 risk_state.json 落盘
	_cooldownSnap  atomic.Value         // [2026-08-18 Fix] 冷却/黑名单快照（atomic无锁读取，消除data race）
	maxPos         int
	// [2026-12-03] 加密超额床位: >maxPos 时加密币(非美股/商品代币)可开到该总数上限; 0/<=maxPos=关闭(行为不变)。
	// 与 engine.posForSymbol 同口径; 两处必须同步, 否则引擎放行→执行层硬拒(实测 17:58 上产后加密单全被这一步吃掉)。
	maxPosCrypto int
	fee          float64
	// [2026-10-26 纯影子·占床] 影子账本累计(受 e.mu 保护): 交易笔数/合计%/胜负毛额
	shadowClosed    int
	shadowPnlSum    float64
	shadowWins      int
	shadowWinGross  float64
	shadowLossGross float64
	// [2026-10-26 影子独立资金曲线] 影子账户自己的权益/占用保证金(与真账户隔离, 落盘续跑)
	shadowEquity      float64
	shadowMarginUsed  float64
	shadowStartEq     float64
	shadowPeak        float64
	shadowPosRestored bool
	shadowLastSyncN   int64 // [日志降噪] 上次只读同步看到的 OKX 持仓个数
	shadowInited      bool
	// [2026-11-01 前端最近成交要显示影子] 最近 N 笔已平影子仓明细(受 e.mu 保护,
	//   独立文件 shadow_trades.<acct>.json 落盘; 与 trades.db 完全隔离, 不参与统计/风控)
	shadowTrades    []ShadowTrade
	db              *TradeDB     // 交易记录数据库
	onCloseSync     func()       // 平仓成功后回调
	onCloseLog      func(string) // 平仓日志回调（推送到前端）
	defaultSLPct    float64      // 默认止损%（从config读）
	defaultTPPct    float64      // 默认止盈%（从config读）
	maxHoldMinLong  int          // 做多最大持仓分钟(从config读)
	maxHoldMinShort int          // 做空最大持仓分钟(从config读)
	pendingCount    int32        // 本地pending限价单计数（避免每5秒调API，atomic操作）
	maxSpreadPct    float64      // 盘口差价上限%（从config读，不写死）
	Version         string       // [2026-08-14 版本标识] 当前引擎git tag, 写入trades.db区分版本数据
	CfgHash         string       // [2026-09-14 配置指纹] sha256(模型+阈值+risk段)[:12]; version只反映代码,
	//                                  换模型/改阈值/改risk都不改version, 故必须另记指纹才可分组看PF
	recentCloses   map[string]int64     // 最近平仓的币种 → 时间戳（防幽灵仓重新导入）
	recentClosesMu sync.Mutex           // 保护recentCloses
	recordedKeys   map[string]int64     // [2026-09-04] 已记账指纹(symbol|side|入场分钟|pnl)→首记时间, 防双路径重复写DB
	recordedKeysMu sync.Mutex           // 保护recordedKeys
	discardCdOnce  map[string]bool      // [2026-11-22 残单弃单] 一次性标记: 下一次 setCooldownByPnl 走中性档(冷却30min, 连亏计数不动), 由 ClosePositionDiscard 设置/清除
	makerFailUntil map[string]time.Time // [2026-09-25 maker冷却] 同币maker超时撤单后的冷却到期时间
	makerFailMu    sync.Mutex           // 保护makerFailUntil

	ocoOpMu   sync.Mutex             // [P2 OCO查重TOCTOU] 保护 ocoOpLock 池本身
	ocoOpLock map[string]*sync.Mutex // symbol 级"查重+挂单"互斥锁池(懒初始化, 不经 NewExecutor 的实例也安全)

	retightenMu   sync.Mutex      // [P2 retighten单飞] 保护 retightenBusy
	retightenBusy map[string]bool // 同 symbol 收紧在飞标记(懒初始化): 同symbol不重叠

	// [补保护 2026-10-12 W裸奔事故] 保护单覆盖校验+缺口补挂的状态(见 protect_coverage.go)。
	protectCovMu       sync.Mutex               // 保护下方覆盖校验状态
	protectCovLast     time.Time                // 上次全量覆盖校验时刻(30s 节流)
	protectRetryAt     map[string]time.Time     // 补挂失败后的重试放行时刻(指数退避≤30s)
	protectRetryDur    map[string]time.Duration // 当前退避时长(5s 起翻倍, 封顶 30s)
	cancelRetryBaseDur time.Duration            // 撤单兜底退避基数(0=生产2s; 测试注入小值)
}

// Position 持仓记录
type Position struct {
	Symbol     string
	Side       string // buy/sell
	EntryPrice float64
	Size       float64
	StopLoss   float64
	TakeProfit float64
	AlgoID     string // OCO单ID
	EntryTime  time.Time
	HoldMaxMin int  // 最大持仓分钟
	HoldFixed  bool // [2026-10-21 超时口径修复] true=HoldMaxMin 是策略声明值(lr_long180/lr_short360), 超时检查不吃ATR分桶/HOLD_SCALE/MAX_HOLD_MIN env碾压
	// LossExtend [2026-11-03] 超时亏损续期资格: 仅 lr_short 信号置 true(filter 数: 回测 3237笔/+0.710%/PF1.96/MDD-41.6%)。
	//   false = 到 hold_max 立刻平, 与改造前行为逐位一致。恢复仓/手动仓一律 false(拿不到策略来源, 保守)。
	LossExtend bool
	EntryATR   float64 // 入场时ATR%（动态持仓用）
	// [2026-11-28 P0 观测列] 开仓时刻的截面/执行观测值, 平仓时随成交落 trades.db 的 10 个观测列。
	//   纯记账: 不参与任何交易决策。恢复仓/手动仓拿不到 → 保持零值, 落库时判 SigScore!=0 才写。
	SigP       float64 // 信号 p (lr_short: 1 - score)
	SigScore   float64 // 信号 score(=conf); 0 = 本仓没有观测值(恢复仓/手动仓)
	VolRatio   float64 // 信号 bar 5m 成交额 / 前 12 根中位(同日志 vol= 字段)
	DevBp      float64 // (信号价/最后已收盘Close − 1)*1e4(同日志 偏离= 字段)
	LagS       float64 // 手上 5m bar 收盘到下单的秒数(同日志 滞后= 字段)
	CacheAgeS  float64 // 5m 缓存上次刷新完成到下单的秒数(同日志 缓存龄= 字段)
	LowestPnl  float64 // 持仓期最大浮亏%(<=0; 0=从没浮亏过)。只在内存/落库, 不参与出场判定
	HighestPnl float64 // 最高盈利%
	// ExtremesInit [2026-11-29 P3-3] HighestPnl/LowestPnl 是否已用首个观测值初始化。
	//   旧实现两个字段初值都是 0, 一笔【全程浮亏】的单 HighestPnl 会恒为 0.00%,
	//   面板/日志显示「最高 0.00%」被误读成「曾经打平过」—— 实际从没转正。
	//   现在首次 TrackExtremes 用当次观测值起算(恢复仓/手动仓例外: 它们的 HighestPnl
	//   由 LoadHighestPnl 从 pos_stops 读回, 非零时不覆盖, 见 TrackExtremes 注释)。
	ExtremesInit bool
	// TrailBest [2026-10-28] 追踪止损累计最优价: 空头=开仓以来最低价, 多头=最高价。
	//   0=未初始化(首个tick以EntryPrice起算, 对应回测第0根 prev=e)。口径真源 engine/trail.go
	TrailBest float64
	// TrailArmed [2026-10-28] 追踪止损是否已启动(浮盈曾达 TRAIL_ARM_PCT)。一旦 true 永久保持
	TrailArmed bool
	// TrailArmPct [2026-11-07 p分层TRAIL] 本仓专用 TRAIL 启动线(%浮盈)。0=用全局 TRAIL_ARM_PCT。
	//   lr_short 强信号(p<=TRAIL_P_SPLIT)开仓时置 TRAIL_ARM_PCT_STRONG, 让利润跑; 弱单/其余策略/
	//   恢复仓/手动仓=0(全局档)。逻辑唯一出处 trade.TrailArmForScore; 回测口径见该文件头注释。
	TrailArmPct       float64
	PinProtectedCount int       // 插针保护暂停计数（>0时暂停止损）
	PinProtectedTotal int       // 插针保护累计使用次数（防止连续急变造成永久豁免）
	Closing           bool      // 正在平仓中，防重入
	LastPPLog         time.Time // 强平/L1止盈日志节流时间（30秒冷却, 原盈利保护沿用）
	LotSz             float64   // 合约最小下单单位，OCO张数格式化用（lotSz<1时不能截成整数）
	TimeoutLogged     bool      // 超时兜底日志已打（防刷屏）
	StopCrossedAtOpen bool      // [2026-09-12 P0] 开仓时止损已被最新价穿过->看门狗立即平仓(原只break, 5s+60s+90s零保护)

	// Filled 限价单是否已在交易所成交。
	//
	// OpenPosition 一挂出限价单就写 positions 记录（为了占住仓位数、防重复开仓），
	// 但此刻仓位在交易所根本不存在。OCO 裸奔看门狗只应该管「已成交却没保护单」
	// 的仓位；如果连未成交的挂单一起数，15 秒阈值一到就会把还在盘口排队的
	// 限价单撤掉——实测 07-31 有 20/119 张单子是这么被自己撤没的。
	Filled bool

	// OCOManaging placeOCO goroutine 是否正在管理此仓位。
	// 开仓时设 true，placeOCO 结束（成功/失败/超时）时设 false。
	// SyncFromOKX 期间如果 OCOManaging==true 且 OKX 无仓位但有 pending 限价单，
	// 不删本地记录——placeOCO 还在等限价单成交，删了会导致身份校验失败、
	// OCO 被放弃、新仓位叠加。
	OCOManaging bool

	// NeedsStopGuard OCO重试3次失败后标记。不再立即市价平(平在最低点=确定性亏损)，
	// 改为交给CheckNakedPositions下一轮去OKX查真实OCO状态：若其实已挂上(回写失败)则保留，
	// 若真裸奔则由看门狗(已改:查询失败不误杀+OCOManaging跳过)安全处理。
	// 同时触发一次延迟重试(placeOCOWithPrice本身含查重返回algoId)，避免瞬时限流假失败。
	NeedsStopGuard bool

	// FilledAt 成交时刻。裸奔时长必须从这里算，不能用 EntryTime：
	// 限价单可能在盘口排 80 秒才成交，用 EntryTime 算出来的 age 一上来就
	// 超过 15 秒阈值，OCO 还没来得及挂就被看门狗平了。
	FilledAt time.Time

	// [2026-10-26 纯影子·占床] Shadow=true 表示这是影子仓(本地镜像, 交易所无仓):
	//   占床/出场/冷却全走生产路径, 但绝不向交易所发写请求; 看门狗/覆盖校验一律跳过。
	Shadow bool
	// ShadowMargin 影子仓占用的虚拟保证金(名义/杠杆), 平仓时从影子账户释放。
	ShadowMargin float64
	// Margin [2026-12-04 保证金口径TRAIL] 实盘仓的真实保证金(U), 由 SyncFromOKX 从
	//   OKX /account/positions 的 margin 字段回写; 影子仓保持 0(用 ShadowMargin)。
	//   用途: ①保证金口径的 TRAL 武装/回撤判定(浮盈/保证金) ②面板展示。
	//   注意: OKX 返回的是「开仓时冻结的保证金」(= 开仓名义/杠杆), 不含浮亏、持仓期稳定,
	//   因此适合做比例分母。用户手动加保证金会变, 变化方向只会让杠杆变小(门槛更晚到达),
	//   且 armed 一旦 true 永久保持, 不会因为分母变大而回退。
	Margin float64
	// ShadowLastPx 影子仓最近一次拿到价格的时刻(WS或ticker): 用于识别断线导致的"数据缺口",
	//   恢复后发现价格已越过触发价很多时按跳空口径结算(不按理想触发价, 防低估亏损)。
	ShadowLastPx time.Time

	// EntryTimeApprox EntryTime 是否为合成值(SyncFromOKX 恢复仓位时取 time.Now())。
	// [2026-09-28 entry_time 修复] 这类仓位落库时必须先用 fills 反推真实开仓时刻,
	// 否则 trades.db 的 entry_time 是同步/重启时刻 (实测 KIOXIA/ONE/GRAM/GRT
	// DB 记 22:38 开仓, engine.log 实际 16:19/17:18/17:19/19:01)。
	EntryTimeApprox bool

	// NakedSuspectSince 首次被判「裸奔嫌疑」的时间戳。【2026-08-13 v1.34.49 P0-2】
	// 空列表(OKX限流返回空非err)不立即判裸奔，连续2轮(≥30s)都查到空且无OCO单才强平，
	// 给OKX限流恢复留窗口，避免误杀正在获得保护的仓位(QNT/ALLO/W/DELL类)。
	NakedSuspectSince time.Time

	// NakedQueryFails / NakedQueryFailSince 【2026-09-25 修复】
	// 看门狗每轮都要先问交易所「这个仓位有没有保护单」。旧代码查询报错时直接 continue
	// —— 于是只要这个接口持续报错(限流/网关抽风)，该仓位就永远查、永远跳过、永远不被
	//   保护也永远不被平，静默裸奔到止损价之外。
	// 现在累计连续失败次数与首次失败时刻，超过阈值就升级处理(见 CheckNakedPositions)。
	NakedQueryFails     int       // 连续查询失败次数(查询成功即清零)
	NakedQueryFailSince time.Time // 本轮连续失败的起始时刻

	// CtVal 合约面值（1 张 = 多少个币）。记账算美元盈亏必须用它：
	// 名义值 = 张数 × 价格 × ctVal。不同币差 100 倍以上
	// （LQTY=1 / BLEND=10 / HOME=100），漏乘就把盈亏金额算错同等倍数。
	CtVal float64

	// Leverage 开仓时实际用的杠杆。之前 InsertTrade 一律写死 10，
	// 而动态杠杆实际在 [2,25] 之间，DB 里的杠杆字段全是假的。
	Leverage int
}

// NewExecutor 创建执行器
func NewExecutor(client *okx.Client, maxPos int, fee float64, defaultSLPct, defaultTPPct float64, maxHoldMinLong int, maxHoldMinShort int, maxSpreadPct float64) *Executor {
	e := &Executor{
		client:          client,
		positions:       make(map[string]*Position),
		shadowPos:       make(map[string]*Position),
		shadowCooldowns: make(map[string]time.Time),
		noPosRounds:     make(map[string]int),
		cooldowns:       make(map[string]time.Time),
		lossStreak:      make(map[string]int),
		recentPnl:       make([]float64, 0, 16),
		blacklist:       make(map[string]time.Time),
		maxPos:          maxPos,
		fee:             fee,
		defaultSLPct:    defaultSLPct,
		defaultTPPct:    defaultTPPct,
		maxHoldMinLong:  maxHoldMinLong,
		maxHoldMinShort: maxHoldMinShort,
		maxSpreadPct:    maxSpreadPct,
		recentCloses:    make(map[string]int64),
		makerFailUntil:  make(map[string]time.Time),
	}

	// [10-09] 启动恢复冷却/连亏/黑名单(重启不清零)
	e.LoadRiskState()
	return e
}

// SetMaxPosCrypto [2026-12-03] 加密超额床位上限: >maxPos 时加密币(非美股/商品代币)可开到该总数;
// 0 或 <=maxPos = 关闭(行为与改动前逐位一致)。必须与 engine.SetMaxPosCrypto 同源, 否则引擎放行→执行层硬拒。
func (e *Executor) SetMaxPosCrypto(n int) {
	e.mu.Lock()
	e.maxPosCrypto = n
	e.mu.Unlock()
}

// bedLimitFor [2026-12-04] 单币种床位数上限 —— 实盘 OpenPosition 与影子 OpenShadowPosition 共用同一口径。
// 不同步的后果(实测 2026-12-04 00:09): 实盘加密已开到 5 床, 影子仍卡 4 床 → `[并行影子跳过] 满仓 4/4`,
// 两边从第 5 床起再也对不上, 影子对照彻底失真。
func (e *Executor) bedLimitFor(symbol string) int {
	return posLimitForSymbol(risk.IsStockToken(symbol), e.maxPos, e.maxPosCrypto)
}

// posLimitForSymbol [2026-12-03] 纯函数: 单币种床位数上限(与 engine.posForSymbol 同语义)。
// 美股/商品代币始终走 base; 加密在 maxCrypto>base 时可开到 maxCrypto(总持仓数口径)。
func posLimitForSymbol(isStock bool, base, maxCrypto int) int {
	if isStock || maxCrypto <= base {
		return base
	}
	return maxCrypto
}

// makerCooldownLeft 返回该币 maker 冷却剩余时间；<=0 表示无冷却。
// [2026-09-25] 见 markMakerFail 注释。
func (e *Executor) makerCooldownLeft(sym string) time.Duration {
	e.makerFailMu.Lock()
	defer e.makerFailMu.Unlock()
	if e.makerFailUntil == nil {
		return 0
	}
	if t, ok := e.makerFailUntil[sym]; ok {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// markMakerFail 同币 maker 超时撤单后进入冷却期：冷却内开仓入口直接放弃该信号。
//
// 为什么需要（实测 LLY 2026-09-25 17:06~17:13）：
// spread=0.101% 擦线过 MAKER_SPREAD_MIN(0.10%) → 卖单挂 best ask 同侧 →
// 薄盘口 200s 内必不成交 → 超时撤单 → 5 分钟后同一信号又触发 → 再挂再撤，
// 无限循环。每轮白占 1 个仓位槽位 + 白等 200s + 滞留 pending 单。
// 冷却默认 15 分钟（=3 轮扫描），MAKER_COOLDOWN_MIN 环境变量可调，设 0 关闭。
// 只拦"开新仓尝试"，不影响已有持仓的管理（SL/TP/平仓全部照常）。
func (e *Executor) markMakerFail(sym string) {
	cdMin := envFloat("MAKER_COOLDOWN_MIN", 15)
	if cdMin <= 0 {
		return
	}
	e.makerFailMu.Lock()
	defer e.makerFailMu.Unlock()
	if e.makerFailUntil == nil {
		e.makerFailUntil = make(map[string]time.Time)
	}
	e.makerFailUntil[sym] = time.Now().Add(time.Duration(cdMin * float64(time.Minute)))
	logWarn("executor", "[maker冷却] %s 超时撤单，%.0f 分钟内放弃该币新信号", sym, cdMin)
}

// lockOCOPlace [P2 OCO查重TOCTOU] symbol 级互斥: "查重(GetPendingProtectAlgos)+挂单"
// 整段在同一把 per-symbol 锁内执行, 返回解锁函数。
// 原先查重与挂单之间隔着网络往返, 两个 goroutine 并发时都查到"无单"→双挂→
// 两单都触发时第二单在 net 模式反向开仓。锁只按 symbol 粒度, 不挡其他币。
func (e *Executor) lockOCOPlace(sym string) func() {
	e.ocoOpMu.Lock()
	if e.ocoOpLock == nil {
		e.ocoOpLock = make(map[string]*sync.Mutex)
	}
	m := e.ocoOpLock[sym]
	if m == nil {
		m = &sync.Mutex{}
		e.ocoOpLock[sym] = m
	}
	e.ocoOpMu.Unlock()
	m.Lock()
	return m.Unlock
}

// tryBeginRetighten / endRetighten [P2 retighten单飞去重] 同 symbol 的收紧不重叠:
// SyncFromOKX 每轮都可能对同一仓起 retighten goroutine(内含撤单+换挂数次网络往返),
// 重叠执行会互相撤对方刚挂的单/重复换 OCO。已在飞 → 本轮直接跳过, 下一轮再试。
func (e *Executor) tryBeginRetighten(sym string) bool {
	e.retightenMu.Lock()
	defer e.retightenMu.Unlock()
	if e.retightenBusy == nil {
		e.retightenBusy = make(map[string]bool)
	}
	if e.retightenBusy[sym] {
		return false
	}
	e.retightenBusy[sym] = true
	return true
}

func (e *Executor) endRetighten(sym string) {
	e.retightenMu.Lock()
	if e.retightenBusy != nil {
		e.retightenBusy[sym] = false
	}
	e.retightenMu.Unlock()
}

// clampSLToLiquidation 仅当止损会落在强平线之外时，才把它收窄到强平线以内。
//
// 恒等式：强平距离(%) = (1/杠杆 - mmr) × 100
// 止损必须严格小于它，否则价格先碰强平价 → 交易所市价强平 →
// 保证金全额损失 + 额外滑点，本地/OCO 的止损单一次都不会成交。
//
// 关键：止损本来就在强平线以内时绝对不能动。
// v1.26.2 曾无条件取 min(配置SL, 强平距×0.8)，等于把安全的止损也一起收紧，
// 回测（197币/4H/3分割WF/5个杠杆档×4个持仓档）显示这是净损失：
//
//	8x  强平距11.5% 配置SL10%（本来安全）：无条件收窄 +2462%→+2141%，白亏321%
//	14x 强平距6.1%  配置SL10%（确实越界）：收窄 +617%→+955%，赚338%
//	汇总20档：无条件收窄 -447%，只在越界时收窄 +976%
//
// 所以判据是"是否越界"，不是"一律打八折"。
//
// safetyRatio=0.8 只作用于越界后的目标值，留 20% 边际是因为强平价会漂移
// （资金费扣减、标记价与最新价偏离都会把它推近）。
// 实测过更保守的 0.95 触发阈值（SL >= 强平距×0.95 就收窄），汇总 -523%，更差，已否决。
func (e *Executor) clampSLToLiquidation(symbol string, leverage int, slPct float64, sz float64) float64 {
	if leverage <= 0 || slPct <= 0 {
		return slPct
	}
	mmr := e.client.GetMMR(symbol, sz)
	liqDist := (1.0/float64(leverage) - mmr) * 100
	if liqDist <= 0 {
		log.Printf("[止损收窄] %s %dx mmr=%.2f%% 强平距%.2f%%<=0，止损压到0.5%%",
			symbol, leverage, mmr*100, liqDist)
		return 0.5
	}
	targetSL := clampSLTarget(liqDist, slPct)
	if targetSL != slPct {
		log.Printf("[止损自适应] %s %dx 强平距%.2f%% → SL %.2f%%（原%.2f%%，杠杆定SL）",
			symbol, leverage, liqDist, targetSL, slPct)
	}
	return targetSL
}

// clampSLTarget 纯计算：给定强平距离(%)与原始止损(%)，返回最终止损(%)。
// 拆成纯函数是为了脱离交易所单测（clampSLToLiquidation 要查 mmr）。
//
// 三条约束，按优先级：
//  1. 止损必须严格在强平线以内 —— 这是硬约束。挂在强平线外的"止损"永远不触发：
//     价格先碰强平价 → 交易所市价强平 → 保证金全没 + 额外滑点，而本地/OCO 的
//     止损单一笔都成交不了。违反这条比"止损太紧被噪声打掉"严重得多。
//  2. 不宽于传入的止损 —— 低杠杆时强平距很大，不能反过来放宽止损。
//  3. 下限 0.2% —— 防止算出 0 或负止损（挂不出去）。
//
// [2026-09-25 1-5] 原实现用的是固定下限 minSL=2.0%（P3-3 为防低波动币被噪声
//
//	打掉而从 1.5% 提上来的）。但强平距可以远小于 2%：
//	25x/mmr2% → 强平距 2.0%；20x/mmr3% → 1.0%；30x/mmr2% → 1.33%。
//	这时 2% 的下限会把止损顶到强平线**外面**，恰好造成约束 1 想避免的结局。
//	下限因此改成 min(0.2%, 0.9×强平距)：永远留在强平线内。
//
// [P1-1 SL地板] 下限从 2.0% 降到 0.2% 后, 强平收窄会静默压穿 2.0% SL 地板,
//
//	开出 0.2% 止损仓(开仓即被噪声扫)。现在由 OpenPosition 的 SL 地板拒单闸兜住:
//	收窄完成后 SL < slFloorPct(2.0%) 直接拒单, 不再静默开仓。见 slFloorPct。
const slFloorPct = 2.0 // [P1-1] SL地板(%): 收窄后低于它 → [SL地板拒单], 不开0.2%止损仓

func clampSLTarget(liqDist, slPct float64) float64 {
	const safetyRatio = 0.95 // 5%缓冲（2026-08-17: 用户要求从0.8提到0.95，杠杆优先止损跟着走）
	targetSL := liqDist * safetyRatio
	minSL := math.Min(0.2, liqDist*0.9)
	// [P2 死代码注释] 下面这个抬升分支恒不触发(minSL 只剩文档意义, 勿当生效逻辑依赖):
	// minSL=min(0.2, 0.9×liqDist) ≤ 0.9×liqDist < 0.95×liqDist=targetSL, 对任意 liqDist>0
	// 都有 targetSL ≥ minSL; liqDist=0 时两边都是 0, < 也不成立。保留代码只为表达
	// "下限 0.2% 可挂单下限"的约束意图(真正兜住 0/负值的是 slSafetyCap 的同款下限)。
	if targetSL < minSL {
		targetSL = minSL
	}
	// 不宽于传入SL（低杠杆时保持原SL不变）
	if targetSL > slPct {
		return slPct
	}
	return targetSL
}

// instOf 查合约规格。GetInstruments 内部有 1 小时缓存，不会打 API。
func (e *Executor) instOf(symbol string) *okx.Instrument {
	insts, err := e.client.GetInstruments("SWAP")
	if err != nil {
		// [吞错清理] 查合约规格失败此前静默返回nil, 补上下文(symbol/操作名), 返回值不变
		logWarn("executor", "[合约规格] %s GetInstruments(SWAP)查询失败, 返回nil由调用方退保守默认: %v", symbol, err)
		return nil
	}
	for i := range insts {
		if insts[i].InstID == symbol {
			return &insts[i]
		}
	}
	return nil
}

// lotSzOf 最小下单单位。查不到退 1（张数按整数对齐，最保守）。
func (e *Executor) lotSzOf(symbol string) float64 {
	if i := e.instOf(symbol); i != nil && i.LotSz > 0 {
		return i.LotSz
	}
	return 1
}

// tickSzOf 价格最小变动单位。查不到返回 0，由 formatPriceTickSz 回退 formatPrice。
func (e *Executor) tickSzOf(symbol string) float64 {
	if i := e.instOf(symbol); i != nil && i.TickSz > 0 {
		return i.TickSz
	}
	return 0
}

// decimalsOf 最小变动单位的小数位。step=0.25→2, 0.1→1, 1→0。
// 旧实现用 step*=10 计数，0.25 会被算成 1 位 → 格式化后精度被截断 → 51000 px/sz error。
func decimalsOf(step float64) int {
	if step <= 0 {
		return 8
	}
	s := strconv.FormatFloat(step, 'f', -1, 64)
	if i := strings.IndexByte(s, '.'); i >= 0 {
		d := len(s) - i - 1
		if d > 8 {
			return 8
		}
		return d
	}
	return 0
}

// ctValOf 合约面值（1 张 = 多少个币）。查不到返回 0，调用方按「不记账」处理。
//
// 绝不给「合理默认值」：ctVal 跨 10 个数量级（0.0001 ~ 1e7），
// 猜错就把金额算错同等倍数——曾因默认 0.01 把 IRYS 保证金算小 1 万倍。
func (e *Executor) ctValOf(symbol string) float64 {
	if i := e.instOf(symbol); i != nil && i.CtVal > 0 {
		return i.CtVal
	}
	return 0
}

// realizedUSD 百分比盈亏 → 美元金额：pnlPct × 名义值，名义值 = 张数 × 入价 × ctVal。
//
// 旧代码写 pnl*EntryPrice*Size，漏了 ctVal，等于假设所有合约面值为 1。
// 实测 436 个合约里 219 个 ctVal≠1，DB 金额因此普遍错 10~100 倍
// （百分比字段一直是准的）。数据不全时返回 ok=false，调用方记 0 而不是编造。
func realizedUSD(pnlPct, entryPrice, size, ctVal float64) (float64, bool) {
	if ctVal <= 0 || entryPrice <= 0 || size == 0 {
		return 0, false
	}
	return pnlPct * entryPrice * size * ctVal, true
}

// pickEntryFillTime 从成交记录里挑出本仓真实开仓时刻(纯函数, 可单测)。
//
// [2026-09-28 entry_time 修复] SyncFromOKX 恢复的仓位此前 EntryTime=同步时刻
// (time.Now()), 平仓落库的 entry_time 因此是同步/重启时刻而非真实开仓时刻
// (实测 KIOXIA/ONE/GRAM/GRT DB 记 22:38 开仓, engine.log 实际 16:19/17:18/17:19/19:01)。
// fills 的 Fill.Timestamp 是唯一带真实成交时间戳的来源。anchor 语义:
//   - approx=false: anchor=挂单时刻(早于真实成交) → 取 anchor 之后【最早】一笔入场向成交
//     (本仓首笔成交≈真实开仓时刻);
//   - approx=true : anchor=同步时刻(晚于真实成交) → 取 anchor 之前【最晚】一笔入场向成交
//     (同轮部分成交有多笔时取最晚一笔, 仍是本仓, 远准于同步时刻)。
//
// 价格过滤: 入场向成交价须在入场均价 ±5% 内 —— 排除上一轮同向开仓的历史成交。
func pickEntryFillTime(fills []okx.Fill, symbol, side string, entryPrice float64, anchor time.Time, approx bool) (time.Time, bool) {
	anchorMs := anchor.UnixMilli()
	var best int64
	found := false
	for _, f := range fills {
		if f.Symbol != symbol || f.Side != side || f.Timestamp <= 0 {
			continue
		}
		if entryPrice > 0 && f.Price > 0 {
			if math.Abs(f.Price-entryPrice)/entryPrice > 0.05 {
				continue
			}
		}
		ts := f.Timestamp
		if approx {
			if ts > anchorMs+60000 { // 未来的成交不可能是本仓入场
				continue
			}
			if !found || ts > best {
				best = ts
				found = true
			}
		} else {
			if ts < anchorMs-60000 { // 挂单前的成交属于上一轮
				continue
			}
			if !found || ts < best {
				best = ts
				found = true
			}
		}
	}
	if !found {
		return time.Time{}, false
	}
	return time.UnixMilli(best), true
}

// entryTimeRec [必修①] fills反推结果的TTL缓存记录。
type entryTimeRec struct {
	t    time.Time // 反推结果(或失败时的兜底值)
	at   time.Time // 写入时刻 — TTL 从这里算, 不能用 t(t 是历史成交时刻, 一算就过期)
	fail bool      // 反推失败也缓存(负缓存), 防每轮重复打API
}

const entryTimeCacheTTL = 30 * time.Second // [必修①] 缓存30s: 超时判定秒级精度足够, 每轮打API会被OKX限流

// fetchFills [必修①③] fills查询唯一出口(可注入), 记账/锚点反推统一走它。
func (e *Executor) fetchFills(symbol string, limit int) ([]okx.Fill, error) {
	if e.fillsFetcher != nil {
		return e.fillsFetcher(symbol, limit)
	}
	if e.client == nil {
		return nil, fmt.Errorf("no okx client")
	}
	return e.client.GetFills(symbol, limit)
}

// ============================== [必修④] 幂等clOrdID下单断路 ==============================
//
// okx 层契约(另一路实现, 不许在 okx 包自加):
//
//	PlaceOrderIOCWithID(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error)
//	PlaceOrderPostOnlyWithID(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error)
//	GetOrderByClOrdID(instID, clOrdID string) (exists bool, filled bool, accFillSz string, err error)
//	  err!=nil=查询失败未知态; exists=false=确定不存在。
//
// 本文件用 orderWithIDAPI 接口断言自动接入(okx.Methods 落地即生效), 并留单测注入点。

type orderWithIDAPI interface {
	PlaceOrderIOCWithID(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error)
	PlaceOrderPostOnlyWithID(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error)
	GetOrderByClOrdID(instID, clOrdID string) (exists bool, filled bool, accFillSz string, err error)
}

var clOrdIDSeq int64

// newClOrdID [必修④] 逻辑单唯一ID。一个逻辑单(含51004缩张重试/超时重下)只生成一次,
// 任何重试都复用同一 clOrdID —— OKX 按 clOrdID 幂等去重, 同ID重发被拒=原单已收到的信号。
// [2026-10-22 事故修复] 旧格式 "qe-<nanos>-<seq>" 含连字符 → OKX 每单回
//
//	sCode=51000 "Parameter clOrdId error"。OKX clOrdId 只接受 1-32 位【大小写字母/数字】,
//	'-' '_' '.' 等一律非法。旧码 06:00 开盘后首两轮 4/4 开仓全灭(单测全程用 mock 注入
//	placeIOCWithID, 从未实弹发过一单 → 交易所侧格式校验完全没被覆盖)。
//
// 现格式 = "qe" + 19 位 UnixNano + 6 位序号 = 27 位纯字母数字; 单调唯一语义不变
// (同纳秒并发靠序号区分)。改动本格式前必须跑 trade/clordid_format_test.go(长度/字符集/
// 唯一性)与 okx/clordid_format_test.go(非法 ID 本地 fail-fast)。
func newClOrdID() string {
	return fmt.Sprintf("qe%d%06d", time.Now().UnixNano(), atomic.AddInt64(&clOrdIDSeq, 1)%1000000)
}

type placeWithIDFn func(instID, side, posSide, ordType, sz, px, clOrdID string) (*okx.OrderResult, error)
type queryByClOrdIDFn func(instID, clOrdID string) (exists bool, filled bool, accFillSz string, err error)

// placeWithID 取带 clOrdID 的下单函数(注入点优先, 其次接口断言)。armed=false=契约未落地。
func (e *Executor) placeWithID(postOnly bool) (placeWithIDFn, bool) {
	if postOnly && e.placePostOnlyWithID != nil {
		return e.placePostOnlyWithID, true
	}
	if !postOnly && e.placeIOCWithID != nil {
		return e.placeIOCWithID, true
	}
	if api, ok := interface{}(e.client).(orderWithIDAPI); ok && e.client != nil {
		if postOnly {
			return api.PlaceOrderPostOnlyWithID, true
		}
		return api.PlaceOrderIOCWithID, true
	}
	return nil, false
}

// queryByClOrdID 取查单函数(注入点优先, 其次接口断言)。
func (e *Executor) queryByClOrdID() queryByClOrdIDFn {
	if e.orderByClOrdID != nil {
		return e.orderByClOrdID
	}
	if api, ok := interface{}(e.client).(orderWithIDAPI); ok && e.client != nil {
		return api.GetOrderByClOrdID
	}
	return nil
}

// entryOrderReq [必修④] 一次入场逻辑单的不可变参数。
type entryOrderReq struct {
	instID   string
	side     string
	posSide  string
	ordType  string
	sz       string
	px       string
	postOnly bool
}

// rescale51004 [必修④] 51004缩张回调: 把OKX返回上限缩成合法新张数; ok=false=缩完非法, 整单放弃。
type rescale51004 func(limit float64) (newSz string, newSize float64, ok bool, err error)

func (e *Executor) placeTimeout() time.Duration {
	if e.orderPlaceTimeout > 0 {
		return e.orderPlaceTimeout
	}
	return 15 * time.Second
}

// recoverOrdIDAfterTimeout [必修④] 超时后查实已成交/在挂时反查 ordId(placeOCO 依赖 ordId 匹配 fills):
//  1. 已成交(accFillSz>0): fills 按 方向+价格容差+近期 匹配取 OrderID(Fill 无 clOrdId 字段);
//  2. 在挂未成交: GetPendingOrders 按 clOrdId 精确匹配取 ordId。
//
// 都拿不到返回 "" (调用方保守报错交 SyncFromOKX 补记, 绝不重下)。
func (e *Executor) recoverOrdIDAfterTimeout(req entryOrderReq, clOrdID, accFillSz string) string {
	if sz, err := strconv.ParseFloat(strings.TrimSpace(accFillSz), 64); err == nil && sz > 0 {
		if fills, err := e.fetchFills(req.instID, 100); err == nil {
			px := parsePx(req.px)
			for _, f := range fills {
				if f.Symbol != req.instID || f.Side != req.side || f.OrderID == "" || f.Timestamp <= 0 {
					continue
				}
				if px > 0 && (f.Price <= 0 || math.Abs(f.Price-px) > px*0.02) {
					continue
				}
				return f.OrderID
			}
		}
	}
	if e.client != nil {
		if pending, err := e.client.GetPendingOrders(req.instID); err == nil {
			for _, ord := range pending {
				if cid, _ := ord["clOrdId"].(string); cid == clOrdID {
					if id, _ := ord["ordId"].(string); id != "" {
						return id
					}
				}
			}
		}
	}
	return ""
}

// isDefinitiveEntryReject 判定错误是否 OKX【确定性业务拒单】(白名单原样子串匹配,
// 与 okx.IsDupClOrdID 同契约)。命中 = 交易所明确拒绝受理 = 绝无在途单, 调用方换新
// clOrdID 重下安全; 不命中 = 未知态(网络失败/超时/响应异常/未列 sCode), 在途单可能
// 存在, 绝不携带拒单标签。白名单宁窄勿宽: 误判保守方向 = 少开一单, 误判激进方向 = 双开。
var entryRejectCodes = []string{"51004", "51008", "51121", "51001", "51003", "51087", "51155", "50011", "50013"}

func isDefinitiveEntryReject(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, code := range entryRejectCodes {
		if strings.Contains(s, code) {
			return true
		}
	}
	return false
}

// executeEntryOrder [必修④] 入场下单唯一执行路径(幂等断路):
//
//   - clOrdID 由 OpenPosition 层生成一次, 本函数所有重试(51004缩张/超时后安全重下)复用它;
//   - 15s 超时后不再直接报错: IOC 单立即成交或取消, 用 GetOrderByClOrdID 一次查询即可裁决
//     (exists&&filled→按成功登记; exists&&!filled→已取消可安全同ID重下; !exists→可安全同ID重下;
//     err!=nil 未知态→保守报错绝不重下, 防"超时但实已成交"双开 —— 旧码超时直接return错误后
//     调用方/上层重试会换新订单双开, 或51004重试换新单双开);
//   - 契约未武装(okx 方法未落地且无注入)时超时保守报错, 与旧行为一致但不双开。
//
// 返回: (result, szStr, size, err); 51004缩张生效时 szStr/size 为缩张后真实值。
func (e *Executor) executeEntryOrder(clOrdID string, req entryOrderReq, rescale rescale51004) (*okx.OrderResult, string, float64, error) {
	placeFn, armed := e.placeWithID(req.postOnly)
	queryFn := e.queryByClOrdID()
	tryPlace := func(sz string) (*okx.OrderResult, error, bool) {
		type placed struct {
			r   *okx.OrderResult
			err error
		}
		ch := make(chan placed, 1)
		go func() {
			if armed {
				r, err := placeFn(req.instID, req.side, req.posSide, req.ordType, sz, req.px, clOrdID)
				ch <- placed{r, err}
				return
			}
			var r *okx.OrderResult
			var err error
			if req.postOnly {
				r, err = e.client.PlaceOrderPostOnly(req.instID, req.side, req.posSide, req.ordType, sz, req.px)
			} else {
				r, err = e.client.PlaceOrderIOC(req.instID, req.side, req.posSide, req.ordType, sz, req.px)
			}
			ch <- placed{r, err}
		}()
		select {
		case p := <-ch:
			return p.r, p.err, false
		case <-time.After(e.placeTimeout()):
			return nil, nil, true
		}
	}

	// arbitrate 超时后按 clOrdID 查实裁决。retriesLeft 防无限重下(同ID重下也只给一次)。
	var arbitrate func(sz string, szStr string, size float64, retriesLeft int) (*okx.OrderResult, string, float64, error)
	arbitrate = func(sz, szStr string, size float64, retriesLeft int) (*okx.OrderResult, string, float64, error) {
		if queryFn == nil {
			// [必修④] 契约未武装: 无法查实是否已成交 → 保守报错不重下(防双开)。旧行为同样报错但无断路保护。
			return nil, szStr, size, fmt.Errorf("下单超时15s且幂等断路未武装(GetOrderByClOrdID不可用), 不重下防双开: %s clOrdID=%s", req.instID, clOrdID)
		}
		exists, filled, accFillSz, qerr := queryFn(req.instID, clOrdID)
		if qerr != nil {
			// 未知态: 绝不重下(可能已成交), 保守报错。
			return nil, szStr, size, fmt.Errorf("下单超时后查单失败(未知态,不重下防双开) %s clOrdID=%s: %v", req.instID, clOrdID, qerr)
		}
		if exists && filled {
			ordID := e.recoverOrdIDAfterTimeout(req, clOrdID, accFillSz)
			if ordID == "" {
				return nil, szStr, size, fmt.Errorf("下单超时但查实已成交(不重下)却定位不到ordId, 交SyncFromOKX补记: %s clOrdID=%s accFillSz=%s", req.instID, clOrdID, accFillSz)
			}
			logWarn("executor", "[开仓] %s 下单超时但查实已成交(clOrdID=%s ordId=%s accFillSz=%s), 不重下按成功登记", req.instID, clOrdID, ordID, accFillSz)
			return &okx.OrderResult{OrderID: ordID}, szStr, size, nil
		}
		// exists&&!filled(IOC=已撤/在挂) 或 !exists(确定没收到) → 可安全同 clOrdID 重下。
		if retriesLeft <= 0 {
			return nil, szStr, size, fmt.Errorf("下单超时重下后仍未成交(不再重下): %s clOrdID=%s exists=%v", req.instID, clOrdID, exists)
		}
		logWarn("executor", "[开仓] %s 下单超时查实未成交(exists=%v), 同clOrdID安全重下: %s", req.instID, exists, clOrdID)
		r2, err2, to2 := tryPlace(sz)
		if to2 {
			return arbitrate(sz, szStr, size, retriesLeft-1)
		}
		if err2 == nil && r2 != nil {
			return r2, szStr, size, nil
		}
		if err2 != nil && okx.IsDupClOrdID(err2) {
			// [2026-11-20 P1-10] 同ID重下撞幂等去重(51016) = 首单已被交易所受理(可能已成交),
			// 绝不能当失败返回(占位回滚后在途单失控) → 再查实一轮裁决, retriesLeft 防无限递归。
			logWarn("executor", "[开仓] %s 同ID重下撞幂等去重(51016,首单已在交易所), 再查实裁决: clOrdID=%s", req.instID, clOrdID)
			return arbitrate(sz, szStr, size, retriesLeft-1)
		}
		return nil, szStr, size, fmt.Errorf("超时后同ID重下失败 %s: %v", req.instID, err2)
	}

	r, err, timedOut := tryPlace(req.sz)
	if timedOut {
		return arbitrate(req.sz, req.sz, 0, 1)
	}
	if err != nil && okx.IsDupClOrdID(err) {
		// [2026-11-20 P1-10] 51016 = 同 clOrdID 首发已被交易所受理(可能已成交)。
		// 按失败返回会让 OpenPosition 回滚占位 → 在途/已成交订单无本地管理(裸奔看门狗
		// 不覆盖 !Filled、无 OCO 补挂), 直到下轮 SyncFromOKX 才补回。必须转查实裁决。
		logWarn("executor", "[开仓] %s 首单撞幂等去重(51016,首单已在交易所), 转查实裁决不回滚: clOrdID=%s", req.instID, clOrdID)
		return arbitrate(req.sz, req.sz, 0, 1)
	}
	if err != nil && strings.Contains(err.Error(), "51004") {
		// [必修④] 51004 缩尺寸重试必须复用同一 clOrdID(OKX幂等去重, 同ID重发被拒=原单已收到的信号)。
		re := regexp.MustCompile(`more than ([\d,]+)\(contracts\)`)
		m := re.FindStringSubmatch(err.Error())
		if len(m) > 1 {
			limitStr := strings.ReplaceAll(m[1], ",", "")
			if limit, perr := strconv.ParseFloat(limitStr, 64); perr == nil && limit > 0 {
				newSzStr, newSize, ok, rerr := rescale(limit)
				if rerr != nil {
					return nil, req.sz, 0, rerr
				}
				if !ok {
					return nil, req.sz, 0, fmt.Errorf("51004降级后尺寸非法: %s", req.instID)
				}
				logWarn("executor", "[开仓] %s 超杠杆仓位上限(%s张), 降级到%s张重试(同clOrdID=%s)", req.instID, m[1], newSzStr, clOrdID)
				r2, err2, to2 := tryPlace(newSzStr)
				if to2 {
					return arbitrate(newSzStr, newSzStr, newSize, 1)
				}
				if err2 == nil && r2 != nil && r2.OrderID != "" {
					logWarn("executor", "[开仓] %s 51004降级重试成功, 新张数=%s ordId=%s", req.instID, newSzStr, r2.OrderID)
					return r2, newSzStr, newSize, nil
				}
				if err2 != nil && okx.IsDupClOrdID(err2) {
					// [2026-11-20 P1-10] 缩张单撞幂等去重 = 缩张单已被交易所受理, 查实裁决而非当失败。
					logWarn("executor", "[开仓] %s 降级重试撞幂等去重(缩张单已在交易所), 转查实裁决: clOrdID=%s", req.instID, clOrdID)
					return arbitrate(newSzStr, newSzStr, newSize, 1)
				}
				if isDefinitiveEntryReject(err2) {
					// [2026-11-20 P0-3] 仅确定性业务拒单(交易所明确不受理=绝无在途单)才携带
					// "51004"标签, engine_scan 据此减半重试是安全语义。
					return nil, newSzStr, newSize, fmt.Errorf("51004降级重试仍失败 %s: %v", req.instID, err2)
				}
				// [2026-11-20 P0-3 双开链修复] 未知态(网络失败/超时/响应异常): 缩张单可能已存在于
				// 交易所。错误串绝不携带 51004/51008 字样 —— engine_scan 的 Contains(err,"51004")
				// 会换新 clOrdID 再开一单 = 同币双开。交 SyncFromOKX 对账收敛。
				return nil, newSzStr, newSize, fmt.Errorf("降级重试状态未知(防双开不带拒单标签, 交SyncFromOKX对账) %s clOrdID=%s: %v", req.instID, clOrdID, err2)
			}
		}
	}
	if err != nil {
		return nil, req.sz, 0, err
	}
	return r, req.sz, 0, nil
}

// resolveEntryTime 返回该仓位的开仓时刻:
// 本地可信时间(开仓链路记录的 EntryTime)原样返回;
// EntryTimeApprox(SyncFromOKX 合成)或缺失时, 查 fills 反推真实成交时间, 反推不到才退回原值。
//
// [2026-10-21 必修①] 超时计时锚点统一: 本函数是唯一口径(CheckPositions/nakedSuspects/
// 记账指纹全部经它), 并带30s TTL缓存防每轮打API。旧码 CheckPositions(:holdMin)/
// nakedSuspects(:since) 直接用 pos.EntryTime —— 导入仓 EntryTime=导入时刻, fills 反推的
// 真实开仓时刻更早 → 超时判定被人为推迟(晚平), 与 resolveEntryTime/fills反推两套口径。
func (e *Executor) resolveEntryTime(pos *Position) time.Time {
	if !pos.EntryTime.IsZero() && !pos.EntryTimeApprox {
		return pos.EntryTime
	}
	e.entryTimeMu.Lock()
	if e.entryTimeCache == nil {
		e.entryTimeCache = make(map[string]entryTimeRec)
	}
	if rec, ok := e.entryTimeCache[pos.Symbol]; ok && time.Since(rec.at) < entryTimeCacheTTL {
		e.entryTimeMu.Unlock()
		return rec.t // 含负缓存: 30s内反推失败不重试(防每轮打API), 返回兜底值
	}
	e.entryTimeMu.Unlock()

	anchor := pos.EntryTime
	if anchor.IsZero() {
		anchor = time.Now()
	}
	resolved := anchor
	ok := false
	if fills, err := e.fetchFills(pos.Symbol, 100); err == nil {
		if t, found := pickEntryFillTime(fills, pos.Symbol, pos.Side, pos.EntryPrice, anchor, true); found {
			resolved, ok = t, true
		}
	}
	e.entryTimeMu.Lock()
	if ok {
		e.entryTimeCache[pos.Symbol] = entryTimeRec{t: resolved, at: time.Now()}
	} else {
		// [必修①] EntryTimeApprox 仓反推失败: 保持现行为(用anchor)但 logWarn 一次。
		e.entryTimeCache[pos.Symbol] = entryTimeRec{t: resolved, at: time.Now(), fail: true}
		if pos.EntryTimeApprox && e.entryWarned == nil {
			e.entryWarned = make(map[string]bool)
		}
		if pos.EntryTimeApprox && !e.entryWarned[pos.Symbol] {
			e.entryWarned[pos.Symbol] = true
			logWarn("executor", "[超时锚点] %s EntryTimeApprox仓fills反推失败, 退回合成开仓时刻%s(超时判定可能偏晚)", pos.Symbol, anchor.Format("15:04:05"))
		}
	}
	e.entryTimeMu.Unlock()
	return resolved
}

// entryTimeCachedOnly [必修①③] 只读缓存的锚点解析(零网络, 持锁区安全)。
// 缓存未命中退回 pos.EntryTime —— 真正的反推由锁外 prefetchEntryTimes 预热。
func (e *Executor) entryTimeCachedOnly(pos *Position) time.Time {
	if !pos.EntryTime.IsZero() && !pos.EntryTimeApprox {
		return pos.EntryTime
	}
	e.entryTimeMu.Lock()
	defer e.entryTimeMu.Unlock()
	if rec, ok := e.entryTimeCache[pos.Symbol]; ok && !rec.t.IsZero() {
		return rec.t
	}
	return pos.EntryTime
}

// prefetchEntryTimes [必修①③] 锁外批量预热 fills 反推锚点(网络IO绝不在 e.mu 内)。
func (e *Executor) prefetchEntryTimes() {
	e.mu.RLock()
	var need []*Position
	for _, p := range e.positions {
		if p == nil || (!p.EntryTime.IsZero() && !p.EntryTimeApprox) {
			continue
		}
		e.entryTimeMu.Lock()
		rec, cached := e.entryTimeCache[p.Symbol]
		e.entryTimeMu.Unlock()
		if cached && time.Since(rec.at) < entryTimeCacheTTL {
			continue
		}
		need = append(need, p)
	}
	e.mu.RUnlock()
	for _, p := range need {
		e.resolveEntryTime(p) // 网络只在锁外发生, 结果进TTL缓存
	}
}

// markRecorded 记账指纹登记: 返回 true=24h 内已记过(调用方应跳过), false=首次(已登记)。
func (e *Executor) markRecorded(recKey string) bool {
	// [2026-10-11 E组] 指纹加账户前缀: demo/live 是两个账户, 同 symbol|side|分钟|pnl 的
	//   两笔不同账户交易不能互认去重(否则新账户首笔被旧账户指纹吞掉漏记)。
	recKey = e.accountTag() + "|" + recKey
	e.recordedKeysMu.Lock()
	defer e.recordedKeysMu.Unlock()
	if e.recordedKeys == nil {
		e.recordedKeys = make(map[string]int64)
	}
	if t0, ok := e.recordedKeys[recKey]; ok && time.Since(time.Unix(0, t0)) < 24*time.Hour {
		// [P2-16] 指纹24h去重会吞掉"同分钟同价同pnl"的合法重复交易(罕见)。保守取舍:
		// 宁可漏记不可双计(双计毒害PF/胜率/连亏基数)。此处可见化, 需核对时搜本日志。
		logInfo("executor", "[记账去重] 指纹命中24h重复, 跳过落库: %s (合法重复交易请人工核对)", recKey)
		return true
	}
	e.recordedKeys[recKey] = time.Now().UnixNano()
	if len(e.recordedKeys) > 512 { // 防增长: 清理超24h旧指纹
		for k, t0 := range e.recordedKeys {
			if time.Since(time.Unix(0, t0)) > 24*time.Hour {
				delete(e.recordedKeys, k)
			}
		}
	}
	return false
}

// recordTrade 落库一笔平仓。金额换算和「查不到 ctVal 就记 0」的策略只在这里实现一次。
//
// exitTs: 该笔平仓的真实成交时刻(fills ts), 调用方查 fills 时顺手带上(缺省自动反推)。
//
//	[P1-②] 原 InsertTrade 不传 → exit_time 落"写入时刻": 跨重启同一笔的 UNIQUE 指纹
//	(symbol, entry_time, exit_time, account) 每次都不同 → 重复行, 盈亏双计。
//	显式时间对指纹权威(重复由 INSERT OR IGNORE 拦), 都拿不到才退回"写入时刻"旧行为。
//
// recordOpt [2026-10-21 必修③] 记账上下文选项: 锁外预取的数据随调用传入, 记账核心零网络。
type recordOpt func(*recordCtx)

type recordCtx struct {
	exitTs  time.Time
	entryTs time.Time
	haveEnt bool
	fills   []okx.Fill
	fillsOK bool // 调用方锁外预取过 fills(可能为空列表=确实没有成交)
	ctVal   float64
	haveCtV bool
}

func withExitTs(t time.Time) recordOpt  { return func(c *recordCtx) { c.exitTs = t } }
func withEntryTs(t time.Time) recordOpt { return func(c *recordCtx) { c.entryTs, c.haveEnt = t, true } }
func withCtVal(v float64) recordOpt     { return func(c *recordCtx) { c.ctVal, c.haveCtV = v, true } }

// withPrefill [必修③] 锁外预取的成交快照(幽灵补记路径随 ghostReconcile 传入)。
func withPrefill(fills []okx.Fill, ok bool) recordOpt {
	return func(c *recordCtx) { c.fills, c.fillsOK = fills, ok }
}

func buildRecordCtx(opts []recordOpt) recordCtx {
	var c recordCtx
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	return c
}

// prefetchRecord [必修③] 记账前的锁外预取: fills/ctVal/entryTs 只在这里打网络。
// 持锁路径(recordTradeLocked/recordPendingLocked)绝不调用它, 只消费调用方传入的预取结果。
func (e *Executor) prefetchRecord(pos *Position, rc *recordCtx) {
	if !rc.fillsOK {
		if fills, err := e.fetchFills(pos.Symbol, 100); err == nil {
			rc.fills, rc.fillsOK = fills, true
		}
	}
	if !rc.haveEnt {
		rc.entryTs = e.resolveEntryTime(pos)
		rc.haveEnt = true
	}
	if !rc.haveCtV && pos.CtVal <= 0 {
		rc.ctVal = e.ctValOf(pos.Symbol)
		rc.haveCtV = true
	}
}

func (e *Executor) recordTrade(pos *Position, exitPrice, pnl float64, reason string, opts ...recordOpt) {
	rc := buildRecordCtx(opts)
	e.prefetchRecord(pos, &rc) // 锁外预取(不持 e.mu): 旧码在 recordTradeEx 内自查 GetFills×2+GetInstruments
	e.recordTradeEx(false, pos, exitPrice, pnl, reason, rc)
}

// recordTradeLocked 同 recordTrade, 但调用方已持有 e.mu(避免自锁, 落盘走持锁版)。
// [必修③] 锁内零网络: 预取结果必须由调用方(幽灵补记随 ghostReconcile)经 opts 传入。
func (e *Executor) recordTradeLocked(pos *Position, exitPrice, pnl float64, reason string, opts ...recordOpt) {
	e.recordTradeEx(true, pos, exitPrice, pnl, reason, buildRecordCtx(opts))
}

// recordTradeEx [必修③] 记账核心: 纯本地(指纹/落盘/DB), 禁止任何网络调用
// (grep式回归测试 recordTradeEx内无GetFills/GetInstruments/client 调用)。
// 旧码在此调 resolveEntryTime(GetFills)+resolveExitTimeFromFills(GetFills)+ctValOf(GetInstruments),
// 经 recordTradeLocked 在 e.mu 持锁段内打3次网络(幽灵补记路径), 持锁数十秒冻结全 executor。
func (e *Executor) recordTradeEx(muHeld bool, pos *Position, exitPrice, pnl float64, reason string, rc recordCtx) {
	if e.db == nil {
		return
	}
	// [2026-09-28 记账漏洞修复] 成交价未知绝不能零写库: 转 PENDING_RECONCILE 占位行。
	if exitPrice <= 0 {
		e.recordPendingEx(muHeld, pos, reason, rc)
		return
	}
	entryTs := rc.entryTs // [必修③] 预取/缓存值, 不自查网络
	if !rc.haveEnt || entryTs.IsZero() {
		entryTs = e.entryTimeCachedOnly(pos)
	}
	// [2026-09-04] 同笔成交去重: ClosePosition 的 51023 平仓路径与 SyncFromOKX 的
	// 「OKX端强平/OCO触发(同步补记)」路径存在竞态, 同一笔平仓会被写两次
	// (2026-09-04 实测 CORE/JTO 各多记一笔, 当日多计亏损 $0.34)。
	// 指纹 = symbol|side|入场分钟|盈亏4位小数|入价|出价; 24h 内重复指纹直接跳过。
	// [2026-09-28 指纹加固] 原指纹不含入价/出价: entry_time 曾被错记为同步时刻,
	// 同一分钟同步导入的多笔微止损单(同币、同止损%→同 pnl)指纹完全相同 →
	// 后到的合法成交被当重复跳过, trades.db 整笔丢失(09-28 APP×4/BX×5 实测)。
	// 加入价/出价后, 不同成交必有不同指纹; 同笔成交两条路径都从同一 fills 取价, 指纹仍一致。
	recKey := fmt.Sprintf("%s|%s|%d|%.4f|%.6f|%.6f",
		pos.Symbol, pos.Side, entryTs.Unix()/60, pnl, pos.EntryPrice, exitPrice)
	if e.markRecorded(recKey) {
		logInfo("executor", "[记账] %s 跳过重复平仓记录(reason=%s 出=%.6g)", pos.Symbol, reason, exitPrice)
		return
	}
	e.persistRiskState(muHeld) // [P1-②] 记账指纹落盘: 重启后同笔不再双记
	// [必修③] exit_time 只用预取数据推导(纯函数), 不自查网络。
	when := rc.exitTs
	if when.IsZero() && rc.fillsOK {
		if t := exitTimeFromFillsPure(rc.fills, pos, exitPrice); !t.IsZero() {
			when = t
		}
	}
	ctVal := pos.CtVal
	if ctVal <= 0 && rc.haveCtV {
		ctVal = rc.ctVal // [必修③] 预取的 ctVal; 拿不到记0(原有"ctVal未知记0"语义)
	}
	// [2026-09-04 account标记] 按下单客户端当前账户(demo/live)实时标记, 防两盘漂移混记账本
	account := "live"
	if e.client != nil && e.client.IsDemo() {
		account = "demo"
	}
	usd, ok := realizedUSD(pnl, pos.EntryPrice, pos.Size, ctVal)
	if !ok {
		logInfo("executor", "[记账] %s ctVal未知，美元金额记0（百分比%.2f%%仍准确）", pos.Symbol, pnl*100)
	}
	if when.IsZero() {
		e.db.InsertTradeObs(pos.Symbol, pos.Side, pos.EntryPrice, exitPrice, pos.Size,
			usd, pnl*100, reason, pos.Leverage, e.fee, entryTs, e.Version, account, e.CfgHash, tradeObsOf(pos))
	} else {
		e.db.InsertTradeObs(pos.Symbol, pos.Side, pos.EntryPrice, exitPrice, pos.Size,
			usd, pnl*100, reason, pos.Leverage, e.fee, entryTs, e.Version, account, e.CfgHash, tradeObsOf(pos), when)
	}
}

// sigDevBp [2026-11-28 P0 观测列] 入场偏离 bp。与 engine.openLagFields 的「偏离=」字段同一公式:
//
//	(信号价 / 最后已收盘Close(RefPx) − 1) × 1e4。抽成纯函数, 让日志与落库两处不可能漂移。
func sigDevBp(sig *signal.Signal) float64 {
	if sig == nil || sig.RefPx <= 0 {
		return 0
	}
	return (sig.Price/sig.RefPx - 1) * 1e4
}

// tradeObsOf [2026-11-28 P0 观测列] 从持仓取观测值; 没有观测值(恢复仓/手动仓)返回 nil → 落库 10 列全 NULL。
//
//	判定标记: SigScore==0 = 本仓不是"扫描层自动开的仓"。
func tradeObsOf(pos *Position) *TradeObs {
	if pos == nil || pos.SigScore == 0 {
		return nil
	}
	return &TradeObs{
		SigP: pos.SigP, SigScore: pos.SigScore, ArmPct: pos.TrailArmPct,
		VolRatio: pos.VolRatio, DevBp: pos.DevBp, LagS: pos.LagS, CacheAgeS: pos.CacheAgeS,
		AtrPct: pos.EntryATR, PeakPnl: pos.HighestPnl, MaxDdPnl: pos.LowestPnl,
	}
}

// exitTimeFromFillsPure [必修③] 纯函数版: 从预取 fills 反推平仓成交时刻(exitPrice>0 时还要求价格一致)。
// 零值 = 没找到, 调用方退回"写入时刻"(此时指纹不权威, 靠 recordedKeys 落盘防重复)。
func exitTimeFromFillsPure(fills []okx.Fill, pos *Position, exitPrice float64) time.Time {
	if pos == nil {
		return time.Time{}
	}
	var best time.Time
	for _, f := range fills {
		if f.Symbol != pos.Symbol || f.Side == pos.Side || f.Timestamp <= 0 {
			continue
		}
		if exitPrice > 0 {
			if f.Price <= 0 || math.Abs(f.Price-exitPrice) > math.Abs(exitPrice)*1e-6+1e-12 {
				continue
			}
		}
		if t := time.UnixMilli(f.Timestamp); t.After(best) {
			best = t
		}
	}
	return best
}

// resolveExitTimeFromFills 便捷版: 锁外自取 fills 再走纯函数(持锁路径禁止调用, 用 withPrefill 预取)。
func (e *Executor) resolveExitTimeFromFills(pos *Position, exitPrice float64) time.Time {
	if pos == nil {
		return time.Time{}
	}
	fills, err := e.fetchFills(pos.Symbol, 100)
	if err != nil {
		return time.Time{}
	}
	return exitTimeFromFillsPure(fills, pos, exitPrice)
}

// recordPending 平仓成交价未知时写 PENDING_RECONCILE 占位行 (exit_price=0, 不进统计)。
//
// [2026-09-28 记账漏洞修复] 旧代码多条平仓路径查不到成交价就直接删本地记录、零写库
// (ClosePosition 51023 查无 fills / recordGhostCloseUnlocked 查无成交 / 超时对账分支 /
// settleFilledClose / SyncFromOKX size=0 清理) —— engine.log 有 [开仓], trades.db
// 却完全没有行 (09-28 GRT/W/BIGTIME/TWLO/IMX/NFLX/OSCR 及 TTMI/APD/BX 微止损单实测)。
// 现统一落占位行: 笔数不丢, close_reason='PENDING_RECONCILE' 待人工/OKX账单核对补价;
// 统计口径 (exit_price>0) 自动排除, 不污染 PF/胜率。
func (e *Executor) recordPending(pos *Position, reason string, opts ...recordOpt) {
	rc := buildRecordCtx(opts)
	e.prefetchRecord(pos, &rc) // [必修③] 锁外预取
	e.recordPendingEx(false, pos, reason, rc)
}

// recordPendingLocked 同 recordPending, 但调用方已持有 e.mu。
// [必修③] 锁内零网络: 预取结果由调用方经 opts 传入。
func (e *Executor) recordPendingLocked(pos *Position, reason string, opts ...recordOpt) {
	e.recordPendingEx(true, pos, reason, buildRecordCtx(opts))
}

// recordPendingEx [必修③] 同 recordTradeEx: 纯本地, 禁止网络调用。
func (e *Executor) recordPendingEx(muHeld bool, pos *Position, reason string, rc recordCtx) {
	if e.db == nil || pos == nil {
		return
	}
	entryTs := rc.entryTs
	if !rc.haveEnt || entryTs.IsZero() {
		entryTs = e.entryTimeCachedOnly(pos) // [必修③] 缓存读, 零网络
	}
	recKey := fmt.Sprintf("%s|%s|%d|PENDING|%.6f", pos.Symbol, pos.Side, entryTs.Unix()/60, pos.EntryPrice)
	if e.markRecorded(recKey) {
		logInfo("executor", "[记账] %s 跳过重复PENDING记录(reason=%s)", pos.Symbol, reason)
		return
	}
	e.persistRiskState(muHeld) // [P1-②] 记账指纹落盘: 重启后同笔不再双记
	// [必修③] exit_time 用预取 fills 尽力而为(纯函数), 不自查网络。
	when := rc.exitTs
	if when.IsZero() && rc.fillsOK {
		when = exitTimeFromFillsPure(rc.fills, pos, 0) // 价格未知: 取最近一笔反向成交的时刻(尽力而为)
	}
	// [2026-11-23 P0] fills 可能只含「同币上一笔」的成交 → when 会早于本次开仓(时间倒流),
	//   实测 UVXY id=1259: 开仓 19:26 / 占位行 exit_time 写成 18:48, 补价按 30 分钟窗匹配
	//   交易所 22:02 的真账永远对不上 → 那笔 +2.12U 永久挂在 PENDING。
	//   合法性: 非零、不晚于当前+1min、不早于开仓时刻(留 1s 容差); 否则用当前时刻。
	when = sanitizePendingExitTime(when, entryTs, time.Now())
	acct := "live"
	if e.client != nil && e.client.IsDemo() {
		acct = "demo"
	}
	if when.IsZero() {
		_ = e.db.InsertTradeObs(pos.Symbol, pos.Side, pos.EntryPrice, 0, pos.Size, 0, 0,
			"PENDING_RECONCILE", pos.Leverage, e.fee, entryTs, e.Version, acct, e.CfgHash, tradeObsOf(pos))
	} else {
		_ = e.db.InsertTradeObs(pos.Symbol, pos.Side, pos.EntryPrice, 0, pos.Size, 0, 0,
			"PENDING_RECONCILE", pos.Leverage, e.fee, entryTs, e.Version, acct, e.CfgHash, tradeObsOf(pos), when)
	}
	logInfo("executor", "[记账] %s 平仓成交价未知, 写PENDING_RECONCILE占位行 (reason=%s)", pos.Symbol, reason)
}

// OpenOutcome 一次开仓的真实执行参数。
//
// 调用方（engine.scanCycle）传进来的 size/leverage 只是「意图」——
// OpenPosition 内部会因 59102 降档同比缩小张数、按 lotSz 重新对齐、
// 被 clampSLToLiquidation 收紧止损。日志和记账必须用这里返回的真实值，
// 否则会出现「日志说 5.43 张、实际下单 1.93 张」这种 2.8 倍的误导
// （实测 CRWV 21:49 那笔）。
type OpenOutcome struct {
	Size     float64 // 实际下单张数（降档 + lotSz 对齐后）
	Leverage int     // 实际生效杠杆（降档后）
	SLPct    float64 // 实际止损%（强平线夹取后）
	PriceStr string  // 实际挂单价字符串
}

// openLeverageCap 开仓杠杆封顶(纯计算) [2026-10-12 改用实际SL距离]:
//
//	lev ≤ 100/(slPct/0.85 + 3×mmr) — 保证实际止损 slPct 在保守强平距(×0.85 再留 3mmr 缓冲)内放得下。
//	[2026-10-04→10-12] 原公式用 slFloorPct(2%地板)口径, SL=2% 单子封顶≈25x 几乎不咬合;
//	改用实际 slPct 后: SL=2%→25x(不咬合), SL=8%/mmr0.5%→9x(开仓即提前降杠杆, 保证金需求
//	在开仓预算内可见)。返回 0=不封(mmr≤0 查不到 / slPct≤0 算不出 / 结果<1x 无意义)。
//	[铁律] 只收紧不放宽; 这是开仓时的风险预算不是拦截层, 不碰 gate/bridge。
func openLeverageCap(slPct, mmr float64) int {
	if slPct <= 0 || mmr <= 0 {
		return 0
	}
	if levMax := int(100.0 / (slPct/0.85 + 300.0*mmr)); levMax >= 1 {
		return levMax
	}
	return 0
}

// applyOpenLeverageCap 把 openLeverageCap 施加到 (leverage, size): 封顶咬合时换算尺寸。
//
//	[2026-10-13 ONE 事故修正] 旧口径 size×levMax/leverage(保证金占用不变)=双重保守:
//	风险闸已把最坏亏损钉死在预算内(风险=名义×SL%×穿仓, 与杠杆无关), 降杠杆再等比
//	缩量只是白扔火力(ONE 风险预算仅用 40%: 名义$32/最坏亏$3.8 vs 允许$9.6)。
//	新口径: 尺寸 = min(风险闸尺寸, 保证金预算×levMax/(px·ctVal)):
//	  - 预算放得下 → 名义不变(保证金随降档上升, 强平更远更安全), 风险不超闸;
//	  - 预算放不下 → 砍到预算 = 与旧口径同值, 59102(保证金不足)防护保留;
//	  - 预算未知(marginBudget<=0)→ 旧口径保证金恒定兜底(只收紧不放宽)。
//	不变量: 返回尺寸恒 ≤ 传入尺寸(最坏亏损永不超过风险闸允许值)。
func applyOpenLeverageCap(leverage int, size, slPct, mmr, marginBudget, px, ctVal float64) (int, float64, bool) {
	if levMax := openLeverageCap(slPct, mmr); levMax >= 1 && leverage > levMax {
		newSize := size * float64(levMax) / float64(leverage) // 兜底: 旧口径保证金恒定
		if marginBudget > 0 && px > 0 && ctVal > 0 {
			if byBudget := marginBudget * float64(levMax) / (px * ctVal); byBudget < size {
				newSize = byBudget // 预算封顶
			} else {
				newSize = size // 预算放得下: 名义不变
			}
		}
		return levMax, newSize, true
	}
	return leverage, size, false
}

// OpenPosition 开仓（限价单+OCO）
// [2026-09-28 P0 死锁修复] 原实现 e.mu.Lock()+defer Unlock() 全程持锁,
//
//	SetLeverage(5s×3)+GetBestBidAsk(2s)+PlaceOrder(15s)+51004重试(无超时45s)
//	= 最坏 80s 持锁, SyncFromOKX/GetPositions/ClosePosition/看门狗/前端全部阻塞。
//	改为: 锁只包内存读写(状态检查+记录持仓), 网络调用一律锁外执行。
//
// ===== [2026-10-24 观察模式 observe_only] =====
// 用户要求: 从现在开始系统不再进行任何开仓/平仓操作, 只弹日志(满足全部开仓条件时打绿圆圈),
// 但保护单(OCO)照常识别与挂单。
//
//	生效范围: OpenPosition / ClosePosition / ClosePositionLimit 三处入口全部短路。
//	不受影响: placeOCO / CheckProtectCoverage / CheckNakedPositions 的"挂单/补挂"动作,
//	          以及 SyncFromOKX 的持仓同步(OKX 侧 OCO 触发后的记账照常)。
//
// 由 main 从 config.json 的 observe_only 注入; 进程级, 改配置需重启。
var observeOnly atomic.Bool

// SetObserveOnly 设置观察模式(true=只打日志不交易)
func SetObserveOnly(v bool) { observeOnly.Store(v) }

// IsObserveOnly 当前是否观察模式
func IsObserveOnly() bool { return observeOnly.Load() }

var (
	observeCloseMu   sync.Mutex
	observeCloseLast = map[string]time.Time{}
)

// logObserveClose 平仓被观察模式拦下时打日志(同币 5 分钟节流, 防每轮刷屏)
func logObserveClose(symbol, reason string) {
	observeCloseMu.Lock()
	if last, ok := observeCloseLast[symbol]; ok && time.Since(last) < 5*time.Minute {
		observeCloseMu.Unlock()
		return
	}
	observeCloseLast[symbol] = time.Now()
	observeCloseMu.Unlock()
	logWarn("executor", "🔴🔴 [观察模式·跳过平仓] %s reason=%s — 不主动平仓, 保护单仍在 OKX 侧", symbol, reason)
}

// OpenOptions [2026-11-09 流动性闸] 可选开仓参数。
// LiqChecked=true 表示扫描层已用 400 档盘口算过滑点并给出「吃满价」,
// 此时挂单价直接用 LiqFillPx(否则沿用原来的盘口最优价 + IOC 窗)。
type OpenOptions struct {
	LiqChecked bool
	LiqFillPx  string
	// [2026-11-28 P0 观测列] 扫描层的三个执行侧观测值(引擎算的, executor 拿不到 cache5m)。
	//   纯记账: 落 trades.db 观测列, 不参与任何决策。
	VolRatio  float64 // 信号 bar 5m 成交额 / 前 12 根中位
	LagS      float64 // 手上 5m bar 收盘到下单的秒数
	CacheAgeS float64 // 5m 缓存上次刷新完成到下单的秒数
}

func (e *Executor) OpenPosition(sig *signal.Signal, leverage int, size float64, slPct, tpPct float64, currentPrice, marginBudget float64, opts ...OpenOptions) (OpenOutcome, error) {
	// [2026-10-24 观察模式] 兜底: 任何路径走到真开仓都被拒(正常路径在 engine_scan 就拦下并打日志)
	if observeOnly.Load() {
		logWarn("executor", "🟢🟢 [观察模式·拒开] %s %s size=%g lever=%dx — 观察模式不实际开仓", sig.Symbol, sig.Direction, size, leverage)
		return OpenOutcome{}, fmt.Errorf("观察模式: 不开仓")
	}
	out := OpenOutcome{Size: size, Leverage: leverage, SLPct: slPct}

	// [2026-10-04 高mmr币杠杆自适应封顶] ON事故: mmr3.5% @10x → 强平距6.5% < 安全垫2mmr=7% →
	//   保守强平距-0.5% → SL被压0.2% → [SL地板拒单] = 高mmr币永远开不出单(信号全被墙吃)。
	//   根治: 杠杆按币种封顶。[2026-10-12 改用实际SL距离] lev ≤ 100/(slPct/0.85 + 3×mmr),
	//   slPct=函数入参的实际止损%(调用方已含地板钳终值), 不再用 slFloorPct(2%地板)口径:
	//   SL=2% 单子封顶 25x 不咬合(基准杠杆不动), SL=8%/mmr0.5% 开仓即封 ≈9x(提前降杠杆,
	//   保证金需求开仓预算内可见)。ON 型 mmr3.5% 依旧自动降(10x→7x), 强平更远。
	//   [铁律] 只收紧不放宽, 尺寸按 59102 降档同款口径等比换算。
	//   [唯一裁判] 这是开仓时的风险预算不是拦截层, 不碰 gate/bridge; mmr≤0/slPct≤0 算不出→不封。
	if e.client != nil {
		if mmr := e.client.GetMMR(sig.Symbol, size); mmr > 0 { // [2026-10-11] 按张数取分层mmr
			if newLev, newSize, capped := applyOpenLeverageCap(leverage, size, slPct, mmr, marginBudget, currentPrice, e.ctValOf(sig.Symbol)); capped {
				logWarn("executor", "[杠杆封顶] %s mmr=%.2f%% %dx→%dx (实际SL%.1f%%放得下, 保守强平距≥%.2f%%) 尺寸%.4g→%.4g张",
					sig.Symbol, mmr*100, leverage, newLev, slPct, slPct/0.85, size, newSize)
				size, leverage = newSize, newLev
				out.Leverage = leverage
				out.Size = size
			}
		}
	}

	// [10-22 修复 P0] 同步未知窗口 = 本地 e.positions 空表(或过期), 所有基于它的仓位风控
	//   (e.maxPos 总仓 / max_long_pos 多单配额 / 冷却 / 黑名单) 全部失准 → 直接拒开, fail-closed。
	//   实证: 06:52:11 重启 → GetPositions 20s 超时(06:53:06 强制放行) → LongCount=0
	//         → max_long_pos=2 形同虚设 → 06:53:22 MAGIC 第三个多单开出(名义$639)
	//         → 06:53:26 同步才导入已有的 SOPH/GRVT 两仓, 才发现3个多单。
	//   a114449 的修复只查"同币是否已有仓", 挡得住 EWZ 二仓, 挡不住"配额失效多开"。
	//   窗口天然短暂(主循环 SyncFromOKX 成功即关窗; 本次 06:53:06→06:53:26 = 20s),
	//   窗口内拒开的代价 << 丢掉全部仓位风控的代价。私有接口若持续失败, 不开仓才是正确行为。
	if atomic.LoadInt32(&_posSyncUnknown) == 1 {
		atomic.AddInt64(&_posSyncBlocked, 1)
		return out, fmt.Errorf("同步未知期(启动对账未完成, 本地仓位表不可信), 拒开新仓防超配额/重复")
	}

	// === Phase 1: 状态检查（短锁） ===
	// 检查限制
	// [2026-08-19 修复P2-1] 旧公式 len(positions)+pendingCount 双重计数：挂单记录在
	// PlaceOrder 成功后即写入 positions（同一把锁内），pendingCount 又+1，同一张单
	// 占2槽直到 placeOCO goroutine 结束（未成交最长120s）→"持仓或挂单已满"误报。
	// positions 记录与挂单同锁写入，len(positions) 即为准确占用，无需再加 pendingCount。
	e.mu.Lock()
	activeCount := len(e.positions)
	// [2026-12-03] 加密超额床位: 加密币用 maxPosCrypto(总持仓口径), 美股/商品代币仍用 maxPos。
	// 这是执行层最后一道硬闸; 不同步就会出现「引擎已放行 → OpenPosition 直接拒」的静默失单。
	// [2026-12-04] 改用 bedLimitFor: 实盘与影子共用同一口径, 防止影子卡在 4 床导致对照失真。
	posLimit := e.bedLimitFor(sig.Symbol)
	if activeCount >= posLimit {
		e.mu.Unlock()
		if posLimit != e.maxPos {
			return out, fmt.Errorf("持仓或挂单已满(%d/%d, 加密上限%d)", activeCount, posLimit, e.maxPosCrypto)
		}
		return out, fmt.Errorf("持仓或挂单已满(%d/%d)", activeCount, e.maxPos)
	}
	if _, ok := e.positions[sig.Symbol]; ok {
		e.mu.Unlock()
		return out, fmt.Errorf("已有持仓: %s", sig.Symbol)
	}
	if t, ok := e.cooldowns[sig.Symbol]; ok && time.Now().Before(t) {
		e.mu.Unlock()
		return out, fmt.Errorf("冷却中: %s", sig.Symbol)
	}
	if t, ok := e.blacklist[sig.Symbol]; ok && time.Now().Before(t) {
		e.mu.Unlock()
		return out, fmt.Errorf("黑名单: %s", sig.Symbol)
	}
	// === [P1-E TOCTOU占位] Phase1 检查通过 → 立刻写入占位记录(Filled=false) ===
	// 原实现"检查(锁内)→放锁→最长40s网络调用(杠杆/盘口/下单/51004降级重试)→登记(Phase3)"
	// 中间窗口同币并发信号全部看到"无持仓"→重复下单/超床位。占位即刻占床:
	//   - 同币"已有持仓"检查与 len(positions) 满仓判定立刻看到它(双开/超仓被拒);
	//   - 失败路径由 defer 回滚删除(只删自己这条, 指针比对防误删新记录);
	//   - nakedSuspects/补保护对 !Filled 占位自动跳过(已有 !p.Filled 语义, 不会误杀)。
	//   - 幽灵清理对 OCOManaging 记录 3 分钟内不删, 占位窗口(≤40s)安全。
	ph := &Position{
		Symbol:      sig.Symbol,
		Side:        sig.Direction,
		EntryPrice:  currentPrice,
		Size:        size,
		EntryTime:   time.Now(),
		OCOManaging: true, // 占位期间不参与补保护/幽灵清理(3min 超时兜底防僵死)
		// [2026-11-07 p分层TRAIL] 占位即定档(强单 arm 2.5): 与最终记录同一 sig, 必须两处都带
		TrailArmPct: TrailArmForScore(sig.Strategy, sig.Score),
	}
	e.positions[sig.Symbol] = ph
	openRegistered := false
	defer func() {
		if openRegistered {
			return
		}
		e.mu.Lock()
		if cur, ok := e.positions[sig.Symbol]; ok && cur == ph {
			e.retirePos(sig.Symbol)
			logWarn("executor", "[开仓回滚] %s 开仓链路失败, 删除占位记录(槽位释放)", sig.Symbol)
		}
		e.mu.Unlock()
	}()
	e.mu.Unlock()

	// === Phase 2: 网络调用（锁外） ===

	// 设置杠杆 — [2026-09-28] 加 5s 超时, 防止网络堵时卡死 OpenPosition
	setLevWithTimeout := func(lever int) error {
		var retErr error
		done := make(chan struct{}, 1)
		go func() {
			defer func() { done <- struct{}{} }()
			retErr = e.client.SetLeverage(sig.Symbol, fmt.Sprintf("%d", lever), "isolated")
		}()
		select {
		case <-done:
			return retErr
		case <-time.After(5 * time.Second):
			return fmt.Errorf("SetLeverage 5s 超时")
		}
	}
	if err := setLevWithTimeout(leverage); err != nil {
		if strings.Contains(err.Error(), "59102") {
			ok := false
			for _, lv := range []int{10, 5, 3} {
				if lv >= leverage {
					continue
				}
				if setLevWithTimeout(lv) == nil {
					logInfo("executor", "[开仓] %s 杠杆超限，降档 %dx→%dx", sig.Symbol, leverage, lv)
					// 杠杆降了，张数必须同比缩小，否则保证金不够(51008)
					size = size * float64(lv) / float64(leverage)
					leverage = lv
					ok = true
					break
				}
			}
			if !ok {
				return out, fmt.Errorf("杠杆设置失败(59102)且降档无效: %s", sig.Symbol)
			}
		} else {
			// [2026-08-19 P1-1 修复] 非59102错误（如50011限流/网络超时）静默继续=杠杆未设置就下单→51008
			// 改为：最多3次退避重试，仍失败则终止开仓返回错误
			levErr := err
			for attempt := 0; attempt < 2; attempt++ {
				time.Sleep(time.Duration(attempt+1) * time.Second)
				retryErr := setLevWithTimeout(leverage)
				if retryErr == nil {
					levErr = nil
					break
				}
				if strings.Contains(retryErr.Error(), "59102") {
					// [P1-8] 重试遇 59102 必须降档，禁止清错误按原杠杆下单
					downgraded := false
					for _, lv := range []int{10, 5, 3} {
						if lv >= leverage {
							continue
						}
						if setLevWithTimeout(lv) == nil {
							logWarn("executor", "[开仓] %s 杠杆超限(重试), 降档 %dx→%dx", sig.Symbol, leverage, lv)
							size = size * float64(lv) / float64(leverage)
							leverage = lv
							downgraded = true
							break
						}
					}
					if !downgraded {
						levErr = retryErr
					} else {
						levErr = nil
					}
					break
				}
				levErr = retryErr
			}
			if levErr != nil {
				return out, fmt.Errorf("设置杠杆失败(%v): %s", levErr, sig.Symbol)
			}
		}
	}

	// 止损必须在强平线以内，否则止损单永远触发不到、先被强平（保证金全没+市价滑点）。
	//
	// 强平距离 = 1/杠杆 - mmr。实测 BOME 16x/mmr2% → 强平距仅 3.95%，
	// 而配置的做空 SL=10%，止损单挂在强平线外面完全没用。
	// 回测（275币/4H/3分割WF）：14x 下 SL 从 10% 压到强平线内的 6%，
	// 收益 +326% → +470%（+143%），因为止损重新生效了。
	// 留 20% 安全边际：强平价是浮动的（费率、标记价偏离都会推近）。
	//
	// 位置要求：必须在上面的降档之后。强平距离依赖 leverage，若用降档前的旧杠杆
	// 计算（14x→上限6%），降到 5x 后实际可容纳 16%，止损会被白白收紧。
	// [2026-10-11 用户铁律] 止损=回测最优几何(sig.SLPct, 12×ATR封顶8%地板2%), 永不被
	//   强平距/杠杆/任何外部因素收窄(旧 clampSLToLiquidation/clampSLConservative 钳窄行为废止)。
	//   强平距放不下时由成交后的保证金保障(placeOCO→EnsureStopMargin: 加保证金/降杠杆)
	//   把强平线推远, 绝不平仓、绝不改窄止损。slPct 直通为 OCO 触发价基准。
	//
	// [P1-C 铁律注释与防线②共存的真实语义] 上面"永不收窄"的准确含义是:
	//   ① 绝不因非强平原因收窄(杠杆/预算/点差/任何外部因素都不得动 SL 几何);
	//   ② 唯一例外 = 强平距倒逼(防线②: SL 落在实际强平价外侧/贴身 15%×强平距 内,
	//      挂出去就是"永远触发不到先被强平"的死单) —— 此时允许收紧到 0.85×强平距;
	//   ③ 但收窄不是无底线: 收窄结果 < slFloorPct(2%) 地板 = 拒挂+告警([SL地板拒挂]),
	//      绝不开 <2% 贴身止损仓, 也绝不放宽回宽值(铁律③ 几何只从 calcStopsRef 来)。
	//   防线①(clampSLConservative 估算链)仍处废止态, 不参与任何收窄。
	// [P0-2 防线①废止说明] 旧 clampSLConservative(越界收紧SL)与[SL收紧]链已按用户铁律
	//   废止 —— 止损不许非强平原因收窄。放不下宽止损=成交后 EnsureStopMargin 加保证金/降杠杆。
	//   保证金保障失败时止损照挂目标值+告警(placeOCO 内), 强平线≈止损位最坏≈穿仓1.5x预算内。

	// [P1-1 SL地板拒单] SL < 2.0% 地板 → 拒单, 不开 0.2% 止损仓(地板校验对象=目标值本身)。
	if slPct < slFloorPct {
		logError("executor", "[SL地板拒单] %s %dx SL=%.2f%% < 地板%.1f%%(目标值), 拒绝开仓",
			sig.Symbol, leverage, slPct, slFloorPct)
		return out, fmt.Errorf("[SL地板拒单] %s: SL %.2f%% < %.1f%%地板(%dx)",
			sig.Symbol, slPct, slFloorPct, leverage)
	}

	// 计算止损止盈（用当前价而非信号价）
	sl, tp := calcStopsRef(currentPrice, sig.RefPx, sig.Direction, slPct, tpPct)

	// [2026-11-29 P3-1 口径观测] calcStopsRef 的保护距离宽度取 max(现价, 最后已收盘价),
	//   而回测(replay_full.py / armcmp*)只按开仓价算 sl_lvl = 1 + sl/100 —— 于是现价
	//   回落时【实盘的止损比建模的宽】, 回测高估撞 SL 率、高估单笔亏损。
	//   实测「信号价 vs 成交价」偏离只有 -0.3~-13bp, 所以宽出幅度也在 bp 级(预计不材料),
	//   但必须先量出来再决定动不动公式 —— 改 calcStopsRef = 改实盘风险, 无回测依据不动。
	//   纯观测, 不参与任何判定; 只在宽出 >1% 才打日志(避免每单刷屏)。
	if currentPrice > 0 && slPct > 0 {
		nominal := currentPrice * slPct / 100
		actual := sl - currentPrice
		if sig.Direction == "buy" {
			actual = currentPrice - sl
		}
		if nominal > 0 {
			widen := (actual/nominal - 1) * 100
			if widen > 1.0 {
				logInfo("executor", "[SL基准放宽] %s refPx=%.8f 现价=%.8f 名义距离=%.6f 实际距离=%.6f 宽出=%.2f%% (回测口径无此项)",
					sig.Symbol, sig.RefPx, currentPrice, nominal, actual, widen)
			}
		}
	}

	// 限价单开仓：挂**对手价**（买挂 best ask / 卖挂 best bid），立即撮合。
	//
	// 演进过程（两次都被实盘数据推翻）：
	//   ① 现价 ×0.999 / ×1.001（挂现价外侧 0.1%）
	//      单边行情永远碰不到 —— 做空信号出现时价格正在涨，挂在现价上方 0.1%
	//      的卖单等不到买家。07-31 成交率 5.8%（156单成交9单）。
	//   ② 挂盘口同侧（买 best bid / 卖 best ask），本以为能拿 maker 0.02%
	//      成交率仍只有 17%（今日 6 单成交 1、4 单 90 秒未成交撤单）。
	//      而且 maker 根本没拿到 —— OKX fills 的 execType 实测 330 笔里
	//      taker 293 笔(88.8%, 费率 0.0500%) / maker 仅 35 笔(10.6%, 0.0200%)。
	//      原因：OKX 按「有没有立即成交」判 maker/taker，不看 ordType。挂在
	//      盘口上的单要么立即撮合(→taker)，要么进队列排队(→90秒后撤)。
	//      所以「挂同侧」的真实产出是：付 taker 或者白等，从来没有 maker。
	//   ③ 本次：既然费率已是 taker，就别再为它牺牲成交率。挂对手价
	//      费率 0.0446%→0.0500%（贵 12%），成交率 17%→接近 100%。
	//
	// 仍用 limit 而非 market：limit 挂对手价有价格上限保护，最差成交价就是
	// 挂单价；market 在薄盘口会吃穿几档。
	//
	// 盘口价来自 /market/books，是交易所原样返回的字符串，天然对齐 tickSz，
	// 不用自己格式化（自己格式化过的价格会被 51000 Parameter px error 拒）。
	pxStr := ""
	// [2026-11-09 流动性闸] 扫描层已用 400 档算过滑点并给出吃满价时, 直接用它挂单。
	liqPx := ""
	if len(opts) > 0 && opts[0].LiqChecked {
		liqPx = opts[0].LiqFillPx
	}
	// 实盘走实时盘口；模拟盘 MUST 用 WS 推送的模拟盘现价偏移挂单，
	// 不能调 GetBestBidAsk：其 REST 公开接口不带 x-simulated-trading 头，
	// 返回的是实盘盘口 → 做空挂出价比模拟盘现价高 50%+ → 永不成交 → 300秒超时撤单 → 幽灵持仓。
	postOnly := false // [2026-09-13 费率路线] maker 开仓尝试标志: true 时用 PlaceOrderPostOnly
	// [2026-09-25 maker冷却] 同币maker超时撤单后的冷却期内直接放弃开仓尝试（含taker回退路径）。
	// 动机(实测LLY): spread=0.101%擦线过0.10%门槛挂同侧, 薄盘口200s必不成交,
	// 5分钟后同一信号又来又挂, 无限循环(17:06/17:10/17:13三轮),
	// 每轮白占1个槽位+白等200s+滞留pending。冷却默认15分钟(=3轮扫描),
	// MAKER_COOLDOWN_MIN 环境变量可调, 设0关闭。只拦新开仓, 不影响持仓管理。
	if wait := e.makerCooldownLeft(sig.Symbol); wait > 0 {
		return out, fmt.Errorf("maker冷却中(剩%.0f分钟): %s 放弃本信号",
			wait.Minutes(), sig.Symbol)
	}
	if !e.client.IsDemo() {
		// [2026-09-28 P0] 盘口查询加 2s 超时: doPublicRequest 最坏 3×(8s等令牌+10s HTTP)=57s,
		//   WS 冻结→REST 兜底暴增→令牌队列堵死→OpenPosition 阻塞→主循环卡住→恶性循环。
		// [2026-09-29 修复] 盘口超时改为拒单: 原来超时后跳过点差+偏离检查直接开仓,
		//   WS 冻结时超时率高 → 大量低流动性单绕过过滤放行 → 效果变差。
		//   原始项目 GetBestBidAsk 无限等待(等不到就卡住), 永远不会跳过检查。
		// [2026-09-29 P1] 2s→4s + 重试1次: 2s 太抠, 公共限速桶(OKX按IP共享)稍有拥堵就
		//   超时拒单(实测 NFLX/UNH 连续丢信号)。仍设硬上限防主循环卡死(最坏 2×(4s+0.8s))。
		//   语义不变: 拿不到盘口一律拒单, 绝不过滤器裸奔。
		var bid, ask string
		bookOK := false
		for attempt := 1; attempt <= 2 && !bookOK; attempt++ {
			bookCh := make(chan struct{}, 1)
			go func() {
				defer func() { bookCh <- struct{}{} }()
				if b2, a2, bErr := e.client.GetBestBidAsk(sig.Symbol); bErr == nil {
					bid, ask, bookOK = b2, a2, true
				}
			}()
			select {
			case <-bookCh:
			case <-time.After(4 * time.Second):
				if attempt == 2 {
					return out, fmt.Errorf("盘口查询超时4s×2次(限流/网络堵), 拒单不跳过过滤: %s", sig.Symbol)
				}
				time.Sleep(800 * time.Millisecond) // 退避一拍再试
			}
		}
		if !bookOK {
			return out, fmt.Errorf("盘口获取失败, 拒单不跳过过滤: %s", sig.Symbol)
		}
		if bookOK {
			if b, a := parsePx(bid), parsePx(ask); b > 0 && a > b {
				// [F组⑨] 点差判据收敛到生产纯函数 spreadTooWide(测试直测生产实现)
				if spreadTooWide(bid, ask, e.maxSpreadPct) {
					return out, fmt.Errorf("盘口过宽 %.3f%% > %.1f%%: %s",
						(a-b)/b*100, e.maxSpreadPct, sig.Symbol)
				}
				// [2026-09-12 新增] 最大偏离保护: 盘口已远离"信号价"就放弃, 不追价。
				// 动机(实测19笔): 入场滑点均值+0.071% / p90 +0.588% / 最大 +1.81%(STRK),
				//   而策略 EV 仅 +0.20~0.27%/笔 -> 一笔恶性成交吃掉 2~9 笔利润。
				// 现有保护只有"点差"(spread), 管的是盘口宽窄, 管不到"价格已经跑掉"。
				// 阈值 MAX_DEV_PCT(默认0.5%, 设0关闭)。
				//
				// [2026-11-20 基准价修复] 旧实现拿 currentPrice(=信号那一刻的实时价)当基准,
				//   而实时价与盘口永远几乎相等 → devPct≈0, 这道闸从上线起就没触发过(等于没装)。
				//   改用 sig.RefPx = v2_bridge 注入的「最后已收盘 Close」, 那才是"信号算在哪根上"。
				//   证据(11-19 实盘 SHLD): 17:02:35 用收盘价 59.02 算出 p=0.0947 出信号,
				//   但那一刻实时价已跌到 57.93、最终成交 57.86 —— 偏离 1.97% 却被放行,
				//   该笔最后 -2.31U。今日 172 条 [信号] 里不利方向偏离 >0.5% 只有 10 条(5.8%),
				//   拦截代价在单量噪音内。
				//   回退开关: MAX_DEV_REF=live 恢复旧行为(拿实时价当基准), 无需改代码。
				refPx := maxDevRefPx(sig.RefPx, currentPrice, os.Getenv("MAX_DEV_REF"))
				if md := envFloat("MAX_DEV_PCT", 0.5); md > 0 && refPx > 0 {
					devPct := devFromRefPx(sig.Direction, b, a, refPx)
					if devPct > md {
						return out, fmt.Errorf("盘口已偏离信号基准 %.3f%% > %.2f%%: %s (基准=已收盘Close %.8g, 放弃不追价)",
							devPct, md, sig.Symbol, refPx)
					}
				}
				// tickSz 用于外侧挂单对齐最小价格精度（避免 51000 px error）
				tickSz := 0.0
				if inst := e.instOf(sig.Symbol); inst != nil {
					tickSz = inst.TickSz
				}
				if tickSz <= 0 {
					// 取不到 tickSz 时用一个保守的最小精度（大多数币 tickSz 远小于 1e-4）
					tickSz = 1e-6
				}
				// [2026-09-12 修复] 原实现挂"盘口外侧"(买 bid-1tick / 卖 ask+1tick),
				//   那是上面演进史里的方案②(成交率仅17%, 且实测330笔里maker仅10.6%
				//   —— 挂在盘口外的单要么立即撮合变taker, 要么排队90秒后撤, 从来没拿到maker)。
				//   本次改回方案③(文档决策): 挂**对手价**, 买挂best ask / 卖挂best bid,
				//   立即撮合 -> 成交率接近100%, 费率与现在相同(都是taker 0.05%)。
				//   仍用 limit 而非 market: 挂对手价有价格上限保护, market 在薄盘口会吃穿几档。
				// [2026-09-13 费率优化] maker 开仓: 价差足够宽时挂同侧(maker 0.02% vs taker 0.05%)。
				//   依据: lab_v2/fee_sweep 双窗实证, FEE 0.10->0.07 => PF 1.44/1.34 -> 1.51/1.40
				//   (纯费率差, 交易不变)。规则: spread >= MAKER_SPREAD_MIN(默认0.10%)才挂同侧,
				//   价差宽时"等回落"的机会成本最低; 无差别挂已被 9/7 实测证伪(88.8%实际成交为taker)。
				//   挂出后由下方每单必启的轮询 goroutine 兜底(未成交撤单+清理, [maker超时]日志),
				//   影子数据(命中率/漏单率)就从这些日志统计。
				//   开关: MAKER_OPEN=0 一键关闭。MAKER_SPREAD_MIN 可调(百分比)。
				mkSpread := (a - b) / b * 100
				if envFloat("MAKER_OPEN", 0) > 0 && mkSpread >= envFloat("MAKER_SPREAD_MIN", 0.10) {
					if sig.Direction == "buy" {
						pxStr = bid // 盘口原样字符串, 天然对齐 tickSz
					} else {
						pxStr = ask
					}
					postOnly = true
					logInfo("executor", "[maker尝试] %s %s spread=%.3f%% >= %.2f%%, 挂同侧 %s (postOnly, maker 0.02%%, 超时由轮询撤单)",
						sig.Symbol, sig.Direction, mkSpread, envFloat("MAKER_SPREAD_MIN", 0.10), pxStr)
				} else {
					// [2026-10-06 IOC滑点窗] 对手价 ± ENTRY_IOC_CAP_PCT(默认0.2%):
					//   价格在窗口内顺跑仍立即成交(消灭逆向选择漏单), 超出窗口=薄盘口拒绝进场。
					//   px 非盘口原样字符串, 必须 tickSz 格式化(防 51000)。
					iocCap := envFloat("ENTRY_IOC_CAP_PCT", 0.2) / 100.0
					tk := 0.0
					if inst := e.instOf(sig.Symbol); inst != nil {
						tk = inst.TickSz
					}
					if tk <= 0 {
						tk = 1e-6
					}
					if sig.Direction == "buy" {
						pxStr = formatPriceTickSz(parsePx(ask)*(1+iocCap), tk)
					} else {
						pxStr = formatPriceTickSz(parsePx(bid)*(1-iocCap), tk)
					}
					// [2026-11-09 流动性闸] 闸给的吃满价覆盖上面的 IOC 窗挂价:
					//   闸已把往返滑点限死在 LiqMaxSlipBP(50bp), 单边最多 25bp,
					//   比 ENTRY_IOC_CAP_PCT(20bp) 略宽是设计如此 —— 挂在吃满档位,
					//   前 1~N-1 档价格更优会立即撮合, 成交额≈计划名义。
					if liqPx != "" {
						pxStr = liqPx
					}
				}
			}
		}
	}

	if pxStr == "" {
		// 盘口拿不到或模拟盘时，用现价往成交方向偏移 0.1%，以成交为先（taker 行为）
		// [F组⑨] 回退价收敛到生产纯函数 entryFallbackPx(测试直测生产实现)
		px := entryFallbackPx(sig.Direction, currentPrice)
		// [审计#1] 按 tickSz 格式化, 不用固定小数位
		tickSz := 0.0
		if inst := e.instOf(sig.Symbol); inst != nil {
			tickSz = inst.TickSz
		}
		pxStr = formatPriceTickSz(px, tickSz)
		logError("executor", "[开仓] %s 盘口获取失败/模拟盘，回退偏移价 %s", sig.Symbol, pxStr)
	}
	lotSz := e.lotSzOf(sig.Symbol)
	// [P0-1] 杠杆降档/51004 缩张后必须再过 minSz + 名义闸
	if inst := e.instOf(sig.Symbol); inst != nil {
		sz2, ok, reason := ensureLegalOrderSize(size, currentPrice, lotSz, inst.MinSz, inst.CtVal)
		if !ok {
			return out, fmt.Errorf("开仓尺寸非法 %s: %s", sig.Symbol, reason)
		}
		size = sz2
	} else {
		size = math.Floor(size/lotSz+1e-9) * lotSz
		if size <= 0 {
			return out, fmt.Errorf("张数对齐后为0: %s", sig.Symbol)
		}
	}
	szStr := formatSize(size, lotSz)

	ordSide := "buy"
	if sig.Direction == "sell" {
		ordSide = "sell"
	}

	// [2026-10-06 IOC入场] 入场单一律 PlaceOrderIOC(tif=ioc, 立即成交或取消, 不排队):
	//   排队等回踩=逆向选择(只在逆风时成交), 实测45%成交率+赢单全漏。
	//   maker 分支仅 MAKER_OPEN=1 显式开启时保留(默认0)。
	// [2026-10-21 必修④] 幂等clOrdID下单: 逻辑单唯一 clOrdID 在本层生成一次(newClOrdID),
	//   51004缩张重试/超时后裁决全部复用它 —— OKX按clOrdID幂等去重, 同ID重发被拒=原单已收到的信号,
	//   同一逻辑单任何重试都不得换新 clOrdID。15s超时不再直接报错: 用 GetOrderByClOrdID 查实
	//   (IOC单立即成交或取消, 一次查询可完全裁决): exists&&filled→当成功继续走成交价发现/正常登记;
	//   exists&&!filled→已取消/挂单中按实际态安全同ID重下; !exists→安全可重试(同ID);
	//   err!=nil 未知态→保守报错绝不重下(防"超时但实已成交"双开)。详见 executeEntryOrder。
	clOrdID := newClOrdID()
	rescale51004Fn := func(limit float64) (string, float64, bool, error) {
		lotSz := e.lotSzOf(sig.Symbol)
		maxSize := math.Floor(limit*0.95/lotSz) * lotSz
		// [P0-1] 51004 缩张后必须再过 minSz/名义闸
		if inst := e.instOf(sig.Symbol); inst != nil {
			sz2, ok, reason := ensureLegalOrderSize(maxSize, currentPrice, lotSz, inst.MinSz, inst.CtVal)
			if !ok {
				return "", 0, false, fmt.Errorf("51004降级后尺寸非法 %s: %s", sig.Symbol, reason)
			}
			maxSize = sz2
		}
		return formatSize(maxSize, lotSz), maxSize, true, nil
	}
	ordReq := entryOrderReq{instID: sig.Symbol, side: ordSide, posSide: "", ordType: "limit", sz: szStr, px: pxStr, postOnly: postOnly}
	result, szStr, szAfter, err := e.executeEntryOrder(clOrdID, ordReq, rescale51004Fn)
	if szAfter > 0 {
		size = szAfter // 51004 缩张生效: 后续登记用真实张数
	}
	if err != nil {
		return out, fmt.Errorf("下单失败 %s: %v", sig.Symbol, err)
	}
	// [2026-08-19 P0修复] OKX偶发成功但OrderID为空，必须拦截：
	// placeOCO依赖ordID匹配fills，空ID→永远查不到成交→仓位永久裸奔无OCO保护。
	if result == nil || result.OrderID == "" {
		return out, fmt.Errorf("下单返回空OrderID(疑似OKX异常): %s", sig.Symbol)
	}
	// [P2] 日志打真实 SL/TP(收窄后的 slPct/tpPct 与实际挂单价 sl/tp), 不再打信号原值
	// sig.SLPct/sig.TPPct —— 那是收窄前的意图值, 高杠杆下与实际挂单差几倍, 误导排障。
	log.Printf("[开仓] %s %s 价格=%s 张数=%s 杠杆=%dx SL=%.2f%%(=%s) TP=%.2f%%(=%s) ordId=%s",
		sig.Symbol, sig.Direction, pxStr, szStr, leverage, slPct, formatPrice(sl), tpPct, formatPrice(tp), result.OrderID)

	atomic.AddInt32(&e.pendingCount, 1) // 限价单挂出，pending+1

	// 记录持仓（立即记录，不等OCO，先用实时价，OCO成交后会更新）
	pos := &Position{
		Symbol:      sig.Symbol,
		Side:        sig.Direction,
		EntryPrice:  currentPrice, // 用实时价，fills失败时跟calcStops一致
		Size:        size,
		StopLoss:    sl,
		TakeProfit:  tp,
		EntryTime:   time.Now(),
		HoldMaxMin:  e.maxHoldMinLong, // 做多硬超时上限(config mr_max_hold_min_long=120分钟); 持仓达此值即触发超时平仓(评分器路径L2178或兜底路径L1903, 均无×2); 平时由评分器timeTerm动态决定提前平
		EntryATR:    sig.AtrPct,       // 入场时ATR%（动态持仓用）
		LotSz:       lotSz,
		Leverage:    leverage,                                  // 实际动态杠杆，不是写死的10
		CtVal:       e.ctValOf(sig.Symbol),                     // 合约面值: 记账/VaR/保证金需用张数×价格×CtVal; 查不到=0;[2026-09-12] 原注释称"下方会再兜底"是假的, 现已真正兜底(见 GetTotalMarginUsed)
		OCOManaging: true,                                      // placeOCO goroutine 即将管理此仓位
		TrailArmPct: TrailArmForScore(sig.Strategy, sig.Score), // [2026-11-07 p分层TRAIL] 本仓启动线
		// [2026-11-28 P0 观测列] 开仓时刻的截面/执行观测值, 平仓时随成交落 trades.db。
		//   SigScore!=0 是"本仓有观测值"的唯一标记(恢复仓/手动仓为 0 → 落 NULL)。
		SigP:     1 - sig.Score,
		SigScore: sig.Score,
		DevBp:    sigDevBp(sig),
	}
	// [2026-12-04 保证金口径TRAIL] 开仓即写保证金 = 名义/杠杆, 供保证金口径的武装判定
	// 与面板展示使用(不必等到第一次 SyncFromOKX)。随后的同步会用 OKX 的 margin 覆盖成权威值
	// (成交价与信号价可能有偏差, 这里只是初值)。
	if pos.CtVal > 0 && leverage > 0 {
		pos.Margin = size * currentPrice * pos.CtVal / float64(leverage)
	}
	if len(opts) > 0 {
		pos.VolRatio = opts[0].VolRatio
		pos.LagS = opts[0].LagS
		pos.CacheAgeS = opts[0].CacheAgeS
	}
	if sig.Direction == "sell" {
		pos.HoldMaxMin = e.maxHoldMinShort // 做空硬超时上限(config mr_max_hold_min_short=120分钟); 持仓达此值即触发超时平仓(无×2); 平时由评分器timeTerm动态决定提前平
	}
	// [2026-10-21 超时口径修复] 策略声明的持仓上限权威: 原链路 HoldMaxMin 只写 config mr_* 值,
	//   超时检查又被 MAX_HOLD_MIN env(lr_short pack=360)无条件覆盖 → lr_long 的 180min 从未生效
	//   (X21判决的出场几何没落地, 实盘多单360min才平)。HoldMin>0 直接进位并置 HoldFixed,
	//   超时检查不再吃 ATR分桶/HOLD_SCALE/env(见 holdMaxMinFor)。
	if sig.HoldMin > 0 {
		pos.HoldMaxMin = sig.HoldMin
		pos.HoldFixed = true
	}
	// [2026-11-03] 超时亏损续期资格随信号落地: 只有 lr_short 带 true(见 engine/v2_bridge.go)。
	//   影子仓走同一条 OpenPosition, 所以观察态也具备该资格; 恢复仓/手动仓构造时无此字段=false。
	pos.LossExtend = sig.LossExtend
	// === Phase 3: 记录持仓（短锁） ===
	e.mu.Lock()
	e.positions[sig.Symbol] = pos
	openRegistered = true // 正式记录已落位: 失败回滚 defer 不再删(P1-E 占位→正式)
	e.mu.Unlock()
	log.Printf("[持仓记录] %s %s 信号价=%s 张数=%s SL=%s TP=%s | p分层 strategy=%s score=%.4f(p=%.4f) armPct=%.2f%%",
		sig.Symbol, sig.Direction, formatPrice(sig.Price), szStr, formatPrice(sl), formatPrice(tp),
		sig.Strategy, sig.Score, 1.0-sig.Score, pos.TrailArmPct)

	// maker 外侧挂单超时撤单（不回退 taker 市价单）：
	// 挂出的是 bid-tick / ask+tick 的 maker 单，可能长期不成交。
	// 200 秒内未成交(filled)就撤单(与下方 timeoutSec=200 一致, 原注释误写90秒)，放弃该信号——绝不下市价单补单。
	// 撤单后清理本地持仓记录与 pendingCount，避免幽灵持仓。
	ordID := result.OrderID
	sym := sig.Symbol
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logError("executor", "[maker超时] %s panic: %v", sym, r)
			}
		}()
		const timeoutSec = 200
		const pollInterval = 5
		for elapsed := 0; elapsed < timeoutSec; elapsed += pollInterval {
			time.Sleep(pollInterval * time.Second)
			state, _, _, err := e.client.GetOrderState(sym, ordID)
			if err != nil {
				// 查询失败不撤单，继续等下一轮（网络抖动）
				// [吞错清理] 查询失败此前静默continue, 补上下文(symbol/ordId/操作名)
				logWarn("executor", "[maker超时] %s GetOrderState轮询失败(ordId=%s), 本轮跳过继续等: %v", sym, ordID, err)
				continue
			}
			if state == "filled" || state == "partially_filled" {
				// 已成交，交给 placeOCO goroutine 处理后续，本 goroutine 退出
				return
			}
			if state == "canceled" {
				// 已被其他方式撤掉，清理持仓记录后退出
				// ⚠️ 不减 pendingCount：由 placeOCO goroutine 统一递减，
				// 避免两个 goroutine 各减一次导致 pendingCount 变负→持仓上限失效
				e.mu.Lock()
				// [2026-09-13 P2-3 审计修复] 浮点相等改指针比对(与 663/676/685 行统一):
				//   EntryPrice 可能被 fills 纠偏更新, 浮点等值判断不可靠。
				if p, ok := e.positions[sym]; ok && p == pos {
					if p.AlgoID != "" || p.OCOManaging {
						// [2026-11-22] OCOManaging 也必须放行: placeOCO 可能还在等成交/补单/弃单决策
						// (撤余量发生在窗口结束后, OCO 可能还没挂), 此时删记录会让在途决策失去归属。
						// 部分成交后 placeOCO 已挂保护单(algoId已填), 此时订单可能因剩余量被撤而报 canceled,
						// 但仓位真实存在且有OCO保护, 删记录会导致仓位裸奔(止盈/止损/超时全部失效)。
						// 保留本地记录, 由 placeOCO / SyncFromOKX 继续管理。
						algoID := p.AlgoID
						e.mu.Unlock()
						logWarn("executor", "[maker超时] %s 订单canceled但已有OCO保护(algoId=%s), 保留本地仓位不删", sym, algoID)
						return
					}
					e.retirePos(sym)
					// [P2-13] canceled删记录必须冷却: 无冷却下一轮同信号立即重开(BEAT 8秒反手同型)。
					// 不计连亏(非已实现亏损)、不写recentCloses(若OKX仍有真实仓位, 让SyncFromOKX能重新导入)。
					e.setCooldownLocked(sym, 15*time.Minute)
					logWarn("executor", "[maker超时] %s 订单canceled删记录, 冷却15分钟防立即重开", sym)
				}
				e.mu.Unlock()
				return
			}
			// state == "live" 且未超时：继续等
		}
		// 超时仍未成交 → 撤单并放弃该信号(用户2026-08-11要求: 开仓限价超时不再回退市价单)
		// 仅撤单放弃, 不补市价单, 避免市价追单滑点 + 接飞刀 + OCO race
		// placeOCO goroutine 会统一递减 pendingCount, 此处不重复减
		//
		// [2026-08-20 Fix] 超时清理残留OCO前必须先重新确认订单状态！
		// 竞态：placeOCO 可能已在轮询期间检测到成交并挂上合法OCO保护单，
		// 但本 goroutine 的轮询循环已在之前某次 poll（state=live）时错过 filled 检查，
		// 循环结束后若直接清理 OCO 会把 placeOCO 刚挂的保护单误杀（实测 HYPE/AXTI/MRVL）。
		// 修复：超时后重查订单状态，已成交则立即返回，绝不碰任何 OCO。
		if stState, _, _, stErr := e.client.GetOrderState(sym, ordID); stErr == nil &&
			(stState == "filled" || stState == "partially_filled") {
			logWarn("executor", "[maker超时] %s 轮询超时但订单已成交(state=%s)，OCO由placeOCO负责，本goroutine不清理", sym, stState)
			return
		}
		// 确认订单确实未成交，才清理已存在的OCO单（防重复挂单残留）
		// [2026-09-25 P0修复] 旧逻辑按"币"扫全部 pending algos 全部撤——若本单未成交期间
		//   同币又开了新仓(新单已成交且placeOCO挂了保护)，会把别人的保护单误杀 → 新仓位裸奔。
		//   实测: LLY 17:13:48 第2单超时goroutine误杀第3单刚挂的OCO(algoId=...9184)，
		//   空单裸奔~2分钟(17x杠杆无止损)。修复: 只有"自己那笔pos"还在且指针相等时，
		//   才允许精确撤 p.AlgoID(自己的残留)；pos已易主或自己从未挂过OCO → 一个都不碰。
		e.mu.Lock()
		pOwn, ownOK := e.positions[sym]
		ownAlgoID := ""
		if ownOK && pOwn == pos {
			ownAlgoID = pOwn.AlgoID
		}
		e.mu.Unlock()
		if ownAlgoID != "" {
			if err := e.client.CancelAlgos(ownAlgoID, sym); err != nil {
				logError("executor", "[maker超时] %s 撤自己残留OCO失败(algoId=%s): %v", sym, ownAlgoID, err)
			} else {
				logWarn("executor", "[maker超时] %s 撤自己残留OCO成功(algoId=%s)", sym, ownAlgoID)
			}
		}
		if _, cerr := e.client.CancelOrder(sym, ordID); cerr != nil {
			// 撤单失败：可能是"已成交"（51400 has been filled）。
			// 必须查订单状态确认，不能无脑删本地记录——
			// 否则已成交的仓位被删→系统以为没仓→重复开仓→堆积→强平。
			logError("executor", "[maker超时] %s 撤单失败: %v，查询订单状态...", sym, cerr)
			state, _, _, sErr := e.client.GetOrderState(sym, ordID)
			if sErr != nil {
				// 查询也失败（网络问题），保守保留仓位让placeOCO兜底
				logError("executor", "[maker超时] %s 查询订单状态也失败: %v，保留仓位由placeOCO处理", sym, sErr)
			} else if state == "filled" || state == "partially_filled" {
				// 确认已成交：标记Filled，不删记录，让placeOCO接管挂OCO止损
				logError("executor", "[maker超时] %s 撤单失败但订单已成交(state=%s)，保留仓位由placeOCO挂止损", sym, state)
				e.mu.Lock()
				if p, ok := e.positions[sym]; ok && p == pos {
					p.Filled = true
					if p.FilledAt.IsZero() {
						p.FilledAt = time.Now()
					}
				}
				e.mu.Unlock()
				// 不减pendingCount，由placeOCO统一处理
				return
			} else {
				// state==canceled/live/其他：订单确实未成交，撤单放弃，清理本地记录
				logError("executor", "[maker超时] %s 撤单失败但订单未成交(state=%s)，放弃信号不再回退市价", sym, state)
				e.markMakerFail(sym) // [2026-09-25] 同币进入maker冷却
				e.mu.Lock()
				// [P2] 删记录前看 p.AlgoID(与上方 canceled 分支同一守卫): 部分成交后 placeOCO
				// 已挂保护单时, 剩余量被撤也会走到这里, 但仓位真实存在且有OCO保护,
				// 删记录=止盈/止损/超时全部失效 → 裸奔。
				if p, ok := e.positions[sym]; ok && p == pos {
					if p.AlgoID != "" {
						algoID := p.AlgoID
						e.mu.Unlock()
						logWarn("executor", "[maker超时] %s 订单未成交但已有OCO保护(algoId=%s), 保留本地仓位不删", sym, algoID)
						return
					}
					e.retirePos(sym)
				}
				e.mu.Unlock()
			}
		} else {
			logWarn("executor", "[maker超时] %s 超时未成交，撤单成功，放弃信号(不再市价追单)", sym)
			// 撤单成功=订单被取消，确认未成交，清理本地记录
			e.markMakerFail(sym) // [2026-09-25] 同币进入maker冷却
			e.mu.Lock()
			// [P2] 撤单成功删记录前同样看 p.AlgoID: 部分成交后 placeOCO 已挂保护单(algoId已填)时,
			// 剩余未成交量被撤、订单收尾为 canceled, 但仓位真实存在且有OCO保护,
			// 删记录会导致仓位裸奔(止盈/止损/超时全部失效)。保留本地记录, 由 placeOCO / SyncFromOKX 继续管理。
			if p, ok := e.positions[sym]; ok && p == pos {
				if p.AlgoID != "" {
					algoID := p.AlgoID
					e.mu.Unlock()
					logWarn("executor", "[maker超时] %s 撤单成功但已有OCO保护(algoId=%s), 保留本地仓位不删", sym, algoID)
					return
				}
				e.retirePos(sym)
			}
			e.mu.Unlock()
		}
	}()

	// 异步挂OCO止损止盈
	//
	// 这个 goroutine 最长活 90 秒（placeOCO 轮询等成交）。这期间原来的仓位
	// 完全可能已经被平掉、同一个币又开了一笔新的——那时 e.positions[symbol]
	// 里装的是别人的 Position。旧代码直接按 symbol 取，于是过期 goroutine 会
	// 拿老信号价去覆盖新仓位的入价和 SL/TP，最后还以「OCO挂单失败无保护」
	// 为由把一个本来有 OCO 保护的健康仓位平掉（实测 KMNO/CAP 各一次）。
	//
	// 修法：把刚建的 pos 指针捕获进闭包，重新拿锁后比对身份，不是同一个对象
	// 就直接退出——它要操作的那个仓位早就不存在了。
	myPos := pos
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logError("executor", "[OCO异常] %s panic: %v", sig.Symbol, r)
			}
			// [2026-08-18 Fix] defer 里用 atomic 递减 pendingCount，避免竞态和 slot 泄漏
			atomic.AddInt32(&e.pendingCount, -1)
			// [2026-08-18 Fix] 确保goroutine退出时OCOManaging一定被清除，防止panic导致幽灵持仓永远清不掉
			myPos.OCOManaging = false
		}()
		algoID, fillPrice, ocoSL, ocoTP := e.placeOCO(sig.Symbol, sig.Direction, size, slPct, tpPct, sig.RefPx, result.OrderID, myPos)
		e.mu.Lock()
		// [2026-08-17 修复] 正常路径不再递减 pendingCount（已移到 defer 统一处理）
		// 身份校验：仓位还是不是我开的那一笔？
		// placeOCO 最长跑 90 秒，期间这个 symbol 可能已被平仓 + 重新开仓，
		// 那时 e.positions[symbol] 装的是别人的 Position。按 symbol 盲写会用
		// 老信号价覆盖新仓位的入价/SL/TP，再以「OCO挂单失败」把它平掉。
		if cur, ok := e.positions[sig.Symbol]; !ok || cur != myPos {
			if myPos != nil {
				myPos.OCOManaging = false
			}
			e.mu.Unlock()
			logWarn("executor", "[OCO] %s 仓位已易主或已平仓，放弃本次OCO处理（过期goroutine）", sig.Symbol)
			return
		}
		p := myPos // 已校验：p 就是本次开仓那一笔
		// 限价单超时撤单（fillPrice=0且algoID=""）
		// 修复: 不直接删记录，先查OKX确认仓位是否真的不存在
		if fillPrice == 0 && algoID == "" {
			// 若 pos.AlgoID 已被其他路径(如限价单实际成交后的兜底)写入,
			// 说明 OCO 已存在, 此处原限价单ID查不到成交是正常的, 不重复挂避免双挂race
			if p.AlgoID != "" {
				logWarn("executor", "[OCO] %s 市价追单已挂OCO(algoId=%s), 跳过原限价单兜底分支", sig.Symbol, p.AlgoID)
				p.OCOManaging = false
				e.mu.Unlock()
				return
			}
			// 查OKX确认仓位状态
			// [2026-08-19 修复P1-3] 旧代码 `okxPositions, _ :=` 吞掉 GetPositions 错误：
			// 查询失败(限流/网络)与"真无仓位"不可区分 → 已成交仓位被当幽灵删除+冷却15分钟
			// → SyncFromOKX重导入 → 看门狗判裸奔强平健康仓（KAITO 8/19 12:38-12:39实证）。
			// 查询失败时保留本地记录等下一轮，绝不凭查询失败删仓。
			// [2026-09-28 P0 死锁修复] 网络调用移出锁外: 原先持 e.mu 调 GetPositions/GetFills,
			//   最坏 10s+, 期间 SyncFromOKX/ClosePosition/看门狗/前端全部阻塞。
			e.mu.Unlock()
			time.Sleep(2 * time.Second)
			okxPositions, gpErr := e.client.GetPositions("SWAP")
			e.mu.Lock()
			// 重校身份: 放锁期间仓位可能已易主
			if cur, ok := e.positions[sig.Symbol]; !ok || cur != myPos {
				if myPos != nil {
					myPos.OCOManaging = false
				}
				e.mu.Unlock()
				logWarn("executor", "[幽灵核对] %s 仓位已易主，放弃处理", sig.Symbol)
				return
			}
			if gpErr != nil {
				logError("executor", "[幽灵核对] %s GetPositions失败(%v)，保留本地记录等下一轮", sig.Symbol, gpErr)
				myPos.OCOManaging = false
				e.mu.Unlock()
				return
			}
			stillExists := false
			for _, op := range okxPositions {
				if op.Symbol == sig.Symbol && op.Size != 0 {
					stillExists = true
					break
				}
			}
			if stillExists {
				// OKX上仓位还在！限价单可能已成交，查fills获取成交价
				logWarn("executor", "[幽灵持仓修复] %s 限价单已成交但撤单返回空，查询fills", sig.Symbol)
				// [2026-09-28] GetFills 也移出锁外
				e.mu.Unlock()
				fills, fErr := e.client.GetFills(sig.Symbol)
				e.mu.Lock()
				if cur, ok := e.positions[sig.Symbol]; !ok || cur != myPos {
					if myPos != nil {
						myPos.OCOManaging = false
					}
					e.mu.Unlock()
					logWarn("executor", "[幽灵持仓修复] %s 仓位已易主，放弃处理", sig.Symbol)
					return
				}
				if fErr != nil {
					// [吞错清理] 查fills失败此前静默走兜底价, 补上下文(symbol/ordId), 逻辑不变
					logWarn("executor", "[幽灵持仓修复] %s GetFills查询失败(ordId=%s): %v", sig.Symbol, result.OrderID, fErr)
				}
				if fErr == nil && len(fills) > 0 {
					for _, f := range fills {
						if f.OrderID == result.OrderID && f.Price > 0 {
							fillPrice = f.Price
							logInfo("executor", "[幽灵持仓修复] %s 找到成交价=%.6f", sig.Symbol, fillPrice)
							break
						}
					}
				}
				if fillPrice == 0 {
					// 还是没找到成交价，用当前市价兜底
					logInfo("executor", "[幽灵持仓修复] %s fills未找到，用信号价兜底", sig.Symbol)
					fillPrice = sig.Price
				}
				// 这条路径已经确认 OKX 上有真仓位（撤单返回空 + GetPositions 有仓），
				// 必须打上 Filled，否则看门狗永远看不到它、真裸奔了也不管。
				p.Filled = true
				if p.FilledAt.IsZero() {
					p.FilledAt = time.Now()
				}
				// 不删除持仓，继续挂OCO
			} else {
				// OKX确认没仓位，正常删除
				// [2026-09-13 P0-4 审计修复] 只删本 goroutine 创建的那条(指针比对)。
				//   原按 symbol 盲删: 超时窗口内该币恰好重开时, 会把新仓记录误删
				//   (新仓短暂无本地管理 + 被误封15分钟冷却)。
				if cur, ok := e.positions[sig.Symbol]; !ok || cur == myPos {
					logWarn("executor", "[幽灵持仓] %s 限价单未成交已撤单，删除持仓记录", sig.Symbol)
					myPos.OCOManaging = false
					e.retirePos(sig.Symbol)
					e.setCooldownLocked(sig.Symbol, 15*time.Minute)
				} else {
					logWarn("executor", "[幽灵持仓] %s 记录已被新仓替换, 跳过删除", sig.Symbol)
				}
				e.mu.Unlock()
				return
			}
		}
		// 用实际成交价更新入价和止损止盈
		if fillPrice > 0 {
			p.EntryPrice = fillPrice
			// [P1-2a] 回写实际挂单SL/TP: placeOCO 内部对 SL 做了防线②收窄(tightenSLToExchangeLiqPx)
			// 并把触发价远离市价取整, 真正挂出去的是 (ocoSL, ocoTP)。此处绝不能再按 slPct/tpPct
			// 原值回算覆盖 —— 那是收窄前的宽值, 本地记录会比交易所实际挂单更宽, 后续防线②复核
			// (p.StopLoss==sl 比对/越界判定)全部失真甚至重复换 OCO。仅当本次确实挂上了 OCO
			// (algoID!="" 且 ocoSL>0) 才用实际挂单值, 否则保留原回算兜底(重试链还会再回写)。
			if algoID != "" && ocoSL > 0 {
				p.StopLoss = ocoSL
				// [P0-2 占位TP语义] ocoTP=0 = 占位腿(不挂止盈), 本地也存 0;
				// 读回路径(重启重建/补保护/TP越价判定)见 0 自动走 placeholderTP 双腿, 无第二套语义。
				p.TakeProfit = ocoTP
			} else {
				// [P1-B] 兜底几何与挂单链同源: calcStopsRef(fillPrice, sig.RefPx, ...),
				// 不再内联回算(旧口径丢 RefPx 基准 + 旧 tpPct>100→0)。tpPct>=999 = 不挂止盈 → 存 0。
				fbSL, fbTP := calcStopsRef(fillPrice, sig.RefPx, sig.Direction, slPct, tpPct)
				p.StopLoss = fbSL
				p.TakeProfit = fbTP
			}
			log.Printf("[入价更新] %s 信号价=%s→成交价=%s SL=%s TP=%s",
				sig.Symbol, formatPrice(sig.Price), formatPrice(fillPrice), formatPrice(p.StopLoss), formatPrice(p.TakeProfit))
		}
		if algoID != "" {
			p.AlgoID = algoID
			logInfo("executor", "[OCO确认] %s algoId=%s", sig.Symbol, algoID)
		} else {
			// OCO挂单失败，重试3次（每次用下单账户的真实最新价校验SL方向）
			// [2026-09-28 P0 死锁修复] 重试循环内的 sleep/GetTickerPrice/PlaceOCOWithPrice
			//   全部移出锁外。原实现持 e.mu 做 3×(2s sleep + 网络往返) = 最坏 30s+ 持锁。
			retryOK := false
			for retry := 1; retry <= 3; retry++ {
				logWarn("executor", "[OCO重试] %s 第%d次", sig.Symbol, retry)
				// 用成交价算SL/TP
				retrySL, retryTP := calcStopsRef(fillPrice, sig.RefPx, sig.Direction, slPct, tpPct)
				// 锁外: sleep + 网络调用
				e.mu.Unlock()
				time.Sleep(2 * time.Second)
				// 校验SL是否已被价格穿过：OKX会拒(51280/51279)，重试也没用。
				// GetTickerPrice 走 doRequest，自带 x-simulated-trading 头，
				// 拿到的必然是下单账户对应市场的最新价。
				last, tErr := e.client.GetTickerPrice(sig.Symbol)
				crossed := false
				if tErr == nil && last > 0 {
					crossed = (sig.Direction == "buy" && retrySL >= last) ||
						(sig.Direction == "sell" && retrySL <= last)
				}
				var retryAlgoID string
				var retryReused bool
				var retryPlacedTP float64
				if !crossed {
					retryAlgoID, retryReused, retryPlacedTP = e.placeOCOWithPrice(sig.Symbol, sig.Direction, size, retrySL, retryTP)
				}
				// 重获锁 + 重校身份
				e.mu.Lock()
				if cur, ok := e.positions[sig.Symbol]; !ok || cur != myPos {
					if myPos != nil {
						myPos.OCOManaging = false
					}
					e.mu.Unlock()
					logWarn("executor", "[OCO重试] %s 仓位已易主，放弃回写", sig.Symbol)
					return
				}
				if crossed {
					log.Printf("[OCO重试] %s 止损%s已被最新价%s穿过 -> 标记立即平仓（不再重试挂单）",
						sig.Symbol, formatPrice(retrySL), formatPrice(last))
					// [2026-09-12 P0修复] 原实现只 break, 注释却写"按止损平仓":
					//   该仓在 5s延迟重试 + 60s裸奔嫌疑 + 90s确认 内零保护 —— 恰是最需要止损的时刻。
					//   此处不能直调 ClosePosition: 与 e.mu 同锁会死锁。打标记, 由看门狗下一轮(秒级)立即平。
					if myPos != nil {
						myPos.StopCrossedAtOpen = true
					}
					break
				}
				if retryAlgoID != "" {
					p.AlgoID = retryAlgoID
					// [P1-2b 同型] 查重复用旧单(reused)时挂的仍是旧SL/TP, 绝不能回写
					// retrySL/retryTP —— 那会把本地记录伪装成"已按本次值挂单"(误报成功)。
					if retryReused {
						logWarn("executor", "[OCO重试] %s 复用已有旧单(algoId=%s), 未新挂, 不回写SL/TP", sig.Symbol, retryAlgoID)
					} else {
						p.StopLoss = retrySL
						// [P0-2 占位TP语义] 只有真实TP才回写; 占位腿 placedTP=0 = 不挂止盈
						p.TakeProfit = retryPlacedTP
						logWarn("executor", "[OCO重试成功] %s algoId=%s SL=%s TP=%s", sig.Symbol, retryAlgoID, formatPrice(retrySL), formatPrice(retryPlacedTP))
					}
					retryOK = true
					break
				}
			}
			if !retryOK {
				logError("executor", "[OCO失败] %s 重试3次都失败，标记NeedsStopGuard不立即平(防误杀在最低点)", sig.Symbol)
				// [2026-08-12修复] 旧逻辑: 3次失败立即ClosePosition市价平 → 平在最低点=确定性大亏。
				// 实测 OCO挂单失败无保护共亏$9.34, 其中多笔是限流/网络抖动导致的"假失败"——
				// OKX端其实已挂上OCO, 只是回写algoId失败。
				// 新逻辑: 标记NeedsStopGuard, 由CheckNakedPositions下一轮去OKX查真实OCO状态:
				//   - 若已挂上(查询成功)→回填algoId保留; - 若真裸奔→看门狗(已改:查询失败不误杀)安全处理。
				// 并触发一次延迟重试(placeOCOWithPrice含查重, 若已挂上直接返回algoId)。
				// [2026-09-25 P0 死锁修复] 本 goroutine 自 :773 e.mu.Lock() 起一直持锁
				//   (各提前 return 分支已在 783/796/809/858 自行解锁)。
				//   此处原为 e.mu.Lock()/Unlock() 配对 —— sync.RWMutex 不可重入,
				//   二次加锁会永久阻塞; 且持锁者就是本 goroutine, 无人能解 →
				//   OpenPosition/ClosePosition/看门狗/前端全部永久挂起, 仓位失去止损。
				//   改为直接访问(已在锁内)。
				//   另: 重试前主动放锁(见下), 不再由 :955 全程持锁。
				p.NeedsStopGuard = true
				// [2026-09-25] 重试前放锁。PlaceOCOWithPrice 内含 1s sleep + 多次网络往返,
				//   加上这里 5s 共 6s+。e.mu 是全局锁, 持锁期间看门狗(CheckNakedPositions)、
				//   ClosePosition、前端查询全部被阻塞 —— 而本分支的语义恰恰是"这个仓位可能
				//   没有止损保护", 此时把看门狗一起堵死是最坏的组合。故放锁重试, 回写前重校身份。
				e.mu.Unlock()
				// 延迟重试: 即便前面3次失败, 限流过后这次可能成功
				time.Sleep(5 * time.Second)
				// [P1-2a] 用 fillPrice 锚 retrySL/retryTP: 原来传的 sl/tp 是信号现价锚、
				// 收窄前的旧值, 与真实成交价无关; 成功后回写还会用它覆盖掉正确 SL/TP。
				// 锚点异常为0时退信号价(此刻在锁外, 不能读 p.EntryPrice)。
				delayAnchor := fillPrice
				if delayAnchor <= 0 {
					delayAnchor = sig.Price
				}
				delaySL, delayTP := calcStopsRef(delayAnchor, sig.RefPx, sig.Direction, slPct, tpPct)
				retryAlgoID, retryReused, delayPlacedTP := e.placeOCOWithPrice(sig.Symbol, sig.Direction, size, delaySL, delayTP)
				e.mu.Lock()
				// 放锁期间仓位可能已被看门狗平掉或被新信号重开(placeOCO 最长 90s),
				//   回写前必须重新校验身份, 否则会把老 algoId 写进新仓位。
				if cur, ok := e.positions[sig.Symbol]; !ok || cur != myPos {
					e.mu.Unlock()
					logWarn("executor", "[OCO延迟重试] %s 仓位已易主或已平, 放弃回写(algoId=%s)", sig.Symbol, retryAlgoID)
					return
				}
				if retryAlgoID != "" {
					p.AlgoID = retryAlgoID
					p.NeedsStopGuard = false
					// [P1-2a] 成功后回写 StopLoss/TakeProfit(fillPrice锚的本次挂单值),
					// 否则本地记录仍是信号现价锚的旧值; [P1-2b 同型] 复用旧单时不回写。
					if retryReused {
						logWarn("executor", "[OCO延迟重试] %s 复用已有旧单(algoId=%s), 未新挂, 不回写SL/TP", sig.Symbol, retryAlgoID)
					} else {
						p.StopLoss = delaySL
						// [P0-2 占位TP语义] 只有真实TP才回写; 占位腿 placedTP=0 = 不挂止盈
						p.TakeProfit = delayPlacedTP
						logWarn("executor", "[OCO延迟重试成功] %s algoId=%s SL=%s TP=%s", sig.Symbol, retryAlgoID, formatPrice(delaySL), formatPrice(delayPlacedTP))
					}
				} else {
					logError("executor", "[OCO延迟重试仍失败] %s 交看门狗下一轮处理(不立即平)", sig.Symbol)
				}
			}
		}
		// placeOCO 管理完毕，清除标记
		if p != nil {
			p.OCOManaging = false
		}
		e.mu.Unlock()
	}()

	// 回填真实执行参数供调用方记日志（降档后的杠杆/张数、夹取后的止损、实际挂单价）
	out.Size = size
	out.Leverage = leverage
	out.SLPct = slPct
	out.PriceStr = pxStr
	return out, nil
}

// ============================================================================

// placeOCO 挂OCO止损止盈（返回algoId、实际成交价、实际挂单SL/TP触发价）
//
// myPos 是调用方那一笔的 Position 指针，用来做身份校验：这个函数最长跑 300 秒，
// 期间同一个币的仓位可能已经换人，不能按 symbol 盲写。
//
// [P1-2a] 返回 placedSL/placedTP = 本次真正挂出去的触发价(防线②收窄+远离市价取整后),
// 调用方回写本地 StopLoss/TakeProfit 必须用它, 不许再按 slPct/tpPct 原值回算覆盖。
// 未挂单的返回路径两者都是 0。
func (e *Executor) placeOCO(symbol, direction string, size float64, slPct, tpPct float64, refClosed float64, ordID string, myPos *Position) (string, float64, float64, float64) {
	// [2026-08-20 Fix] 删除 taker 快速路径：所有路径统一走 maker 等成交
	// 原 taker 路径假设"立即成交"，但限价单可能排队，导致 OCO 孤儿单。
	// 修复：统一等 fills 确认成交后再挂 OCO。

	// [2026-08-19 P1-2修复] ordID为空防御：fills按OrderID匹配成交，空ID→永远查不到→仓位永久裸奔。
	if ordID == "" {
		logInfo("executor", "[OCO防御] %s ordID为空，无法查成交，直接返回由看门狗兜底", symbol)
		return "", 0, 0, 0
	}
	// [2026-08-19 Fix] 不再预挂OCO，等限价单成交后再挂保护单。
	// 原因：预挂OCO用信号价算SL/TP，成交价偏差大时OCO会被OKX拒(51280/51279)。
	// 且预挂OCO在限价单未成交时可能被撤单影响，产生孤儿单。
	// 改为：限价单成交 → 用真实成交价算SL/TP → 挂OCO。
	// nakedTimeout 60s / suspectWindow 90s 给挂单链充足时间。

	// [2026-08-20 Fix] 检测成交
	// [2026-11-22 撤单逻辑修复] 等成交语义改为"等满窗口再决策"(用户定规: 挂单期间别动它,
	//   说不定窗口结束之前全部都成交了)。机制真相(OKX 订单原始记录实测): 入场限价单是
	//   排队单 —— PROS 333→2 张的余量活了 2.3 秒被旧码撤掉(cancelSource=1=用户撤单),
	//   AI 的余量 176 张在 +0.96s 真实成交。旧码"看到第一笔成交就 break + 立即撤余单"
	//   = 把还没来得及成交的余量杀掉(PROS 只留 2 张=3 毛钱保证金残仓的直接根源)。
	//   另: 成交真值改用 GetOrderState 的 accFillSz(权威) —— fills 接口记录滞后 1~3s,
	//   旧码拿滞后读数(如 13/189)就判部分成交去撤单 = "盲区补成交"告警噪音的根源。
	filled := false // 语义收紧: 只表示【全部成交】; 部分成交继续等
	orderTerminal := false
	lastAccFill := 0.0
	lastAvgPx := 0.0
	waitRounds := int(envFloat("FILL_WAIT_SEC", 120))
	if waitRounds < 5 {
		waitRounds = 5
	}
	for i := 0; i < waitRounds; i++ {
		time.Sleep(1 * time.Second)

		// 方式1: 订单状态权威读数(state/accFillSz/avgPx), 不吃 fills 记录滞后
		state, accFill, avgPx, sErr := e.client.GetOrderState(symbol, ordID)
		if sErr != nil {
			// [吞错清理] 查询失败此前静默轮询, 补上下文(symbol/ordId/轮次), 轮询逻辑不变
			logWarn("executor", "[OCO] %s GetOrderState查询失败(ordId=%s 第%d/%d轮): %v", symbol, ordID, i+1, waitRounds, sErr)
		} else {
			if accFill > lastAccFill {
				lastAccFill, lastAvgPx = accFill, avgPx
			}
			// 有真实成交就是持仓: 注册 Filled 让本地监控(SL/TRAIL)看见它 —— 部分成交也是真仓,
			// 旧码只在 break 时才置位, 窗口拉长后必须逐轮置位, 否则 120s 内裸奔无本地止损。
			if lastAccFill > 0 {
				e.mu.Lock()
				if p, ok := e.positions[symbol]; ok && p == myPos && !p.Filled {
					p.Filled = true
					p.FilledAt = time.Now()
					p.Size = lastAccFill
				}
				e.mu.Unlock()
			}
			if state == "filled" || lastAccFill >= size {
				filled = true
				break
			}
			if state == "canceled" {
				orderTerminal = true // 订单已死(本方/他方撤单): 余量不会再成交, 转窗口后决策
				break
			}
		}

		// 方式2: fills 按 OrderID 累加交叉验证(兼拿分段成交明细), 只用于加总, 不提前收工
		fills, err := e.client.GetFills(symbol, 100)
		if err != nil {
			logWarn("executor", "[OCO] %s GetFills查成交失败(ordId=%s 第%d/%d轮): %v", symbol, ordID, i+1, waitRounds, err)
		} else {
			var sum float64
			for _, f := range fills {
				if f.Symbol == symbol && f.OrderID == ordID {
					sum += f.Size
				}
			}
			if sum > lastAccFill {
				lastAccFill = sum
			}
			if lastAccFill >= size {
				filled = true
				break
			}
		}
	}

	// [2026-08-19 修复P1-3] 51400 = 订单"已成交/已撤/不存在"。撤单报51400时很可能
	// 订单其实已成交（KAITO 8/19 12:38实证：撤单返回51400 has been filled，
	// 却被当未成交走了幽灵删除→看门狗误杀健康仓）。此时继续查fills确认，
	// 不再无脑按未成交放弃。
	maybeFilled := false
	if !filled {
		logWarn("executor", "[OCO] %s 窗口结束订单未全成(已知成交%.4g/%.4g张), 撤余量 ordId=%s", symbol, lastAccFill, size, ordID)
		if _, err := e.client.CancelOrder(symbol, ordID); err != nil {
			if strings.Contains(err.Error(), "51400") {
				// 51400 = "The order has been filled, canceled or does not exist."
				// 不代表作成交，必须查订单状态确认
				logWarn("executor", "[撤单] %s 报51400，查订单状态确认", symbol)
				if state, _, _, sErr := e.client.GetOrderState(symbol, ordID); sErr == nil {
					if state == "canceled" {
						// 可能是部分成交后撤，需查 OKX 确认是否有仓位
						if okxPos, posErr := e.client.GetPositions("SWAP"); posErr == nil {
							for _, op := range okxPos {
								if op.Symbol == symbol && op.Size != 0 {
									logWarn("executor", "[撤单] %s 订单已撤但有仓位(部分成交)，继续挂OCO", symbol)
									maybeFilled = true
									goto doneChecking
								}
							}
						}
						logWarn("executor", "[撤单] %s 确认已撤（无仓位），跳过OCO挂单", symbol)
						return "", 0, 0, 0
					doneChecking:
					}
					if state == "filled" || state == "partially_filled" {
						logWarn("executor", "[撤单] %s 确认已成交(state=%s)，继续挂OCO", symbol, state)
						maybeFilled = true
					} else {
						logWarn("executor", "[撤单] %s 状态=%s（非成交），跳过OCO挂单", symbol, state)
						return "", 0, 0, 0
					}
				} else {
					// 查询失败，保守跳过（防孤儿单）
					logError("executor", "[撤单] %s 查状态失败，保守跳过OCO挂单", symbol)
					return "", 0, 0, 0
				}
			} else {
				// [2026-11-22] 非51400撤单失败不再放弃已成交部分: 落到下方成交真值处置;
				// 余量若之后补进来由 retryCancelAndGuard 盯防成交变化并补保护(防裸奔)。
				logError("executor", "[撤单] %s ordId=%s 失败: %v (余量交后台盯防, 已成交部分照常处置)", symbol, ordID, err)
				go e.retryCancelAndGuard(symbol, ordID, lastAccFill)
			}
		} else {
			// [2026-11-22] 撤单成功不再直接放弃: 部分成交可能真实存在, 落到下方成交真值统一裁决
			// (旧码这里 return 会把已成交的部分仓位整个丢掉 —— 残仓被弃的另一张脸)。
			logWarn("executor", "[撤单] %s ordId=%s(余量已撤, 按下方成交真值处置)", symbol, ordID)
		}
	}
	// 获取实际成交价和成交张数（带重试）
	// [2026-08-19 修复P1-1] OKX /trade/fills 一笔部分成交一行。旧逻辑首个 OrderID
	// 匹配即 break，订单分多段成交时 fillSize 只取第一行 → p.Size 改小、OCO 只挂
	// 部分张数 → 剩余仓位裸奔且 AlgoID 非空、看门狗跳过。改为按 OrderID 累加
	// 全部成交行，成交价用成交量加权均价。
	fillPrice := 0.0
	fillSize := size // 默认用原始size，如果能拿到实际成交量就覆盖
	expectedPrice := 0.0
	e.mu.RLock()
	if e.positions[symbol] != nil {
		expectedPrice = e.positions[symbol].EntryPrice
	}
	e.mu.RUnlock()

	matchedAny := false
	for attempt := 0; attempt < 3; attempt++ {
		// [吞错清理] fills查询失败此前被整体丢弃, 补上下文(symbol/ordId/次数), 重试逻辑不变
		fills, fillsErr := e.client.GetFills(symbol, 100)
		if fillsErr != nil {
			logWarn("executor", "[OCO] %s GetFills查成交失败(ordId=%s 第%d/3次): %v", symbol, ordID, attempt+1, fillsErr)
		}
		var sumSz, sumNotional float64
		found := false
		for _, f := range fills {
			// [P1-⑤] 只按 OrderID 精确匹配, 不设时间窗: 同 ordID 的成交行必然都是本单的
			// (交易所订单号唯一)。原 60 秒时间窗会漏掉更早的分段成交 → fillSize 偏小 →
			// OCO 只挂部分张数, 剩余仓位裸奔且 AlgoID 非空、看门狗永久跳过。
			// 成交价用成交量加权均价, 同一订单的多段部分成交按量累加。
			if f.Symbol == symbol && f.OrderID == ordID {
				found = true
				sumSz += f.Size
				sumNotional += f.Size * f.Price
			}
		}
		if found {
			matchedAny = true
			if sumSz > 0 {
				fillSize = sumSz
				fillPrice = sumNotional / sumSz
			}
			break
		}
		if attempt < 2 {
			time.Sleep(2 * time.Second)
		}
	}
	// [2026-11-22] 订单态权威读数覆盖 fills 读数(fills 记录滞后 1~3s 会低估成交,
	// "盲区补成交 13→189"就是滞后追平的假象)。accFillSz/avgPx 来自订单本体, 是终值。
	if lastAccFill > 0 {
		if !matchedAny || lastAccFill > fillSize {
			fillSize = lastAccFill
		}
		if lastAvgPx > 0 {
			fillPrice = lastAvgPx
		}
		matchedAny = true
	}
	// 零成交裁决: 订单终态 + 两路读数都无成交 = 确定没成交, 放弃(无仓位, 不占床)
	if orderTerminal && !matchedAny {
		logWarn("executor", "[OCO] %s 订单已终态且零成交, 放弃该信号: ordId=%s", symbol, ordID)
		return "", 0, 0, 0
	}

	// [2026-08-20 Fix] 部分成交兜底：fills API 只返回全部成交记录时，
	// 用当前市价作为部分成交的近似成交价（比信号价更接近真实成交）
	if !matchedAny && fillPrice <= 0 {
		if lastPrice, tickerErr := e.client.GetTickerPrice(symbol); tickerErr == nil && lastPrice > 0 {
			logInfo("executor", "[OCO] %s fills未返回记录，用当前市价%.6f兜底(部分成交场景)", symbol, lastPrice)
			fillPrice = lastPrice
		}
	}

	if matchedAny && expectedPrice > 0 {
		deviation := (fillPrice - expectedPrice) / expectedPrice * 100
		if deviation > 10 || deviation < -10 {
			// 只告警不丢弃：大偏离通常意味着行情源和下单账户不一致，或冷门币真实大滑点
			log.Printf("[OCO] %s 成交价%.8g偏离参考价%.8g %.1f%%（仍采用真实成交价挂OCO）",
				symbol, fillPrice, expectedPrice, deviation)
		}
	}
	if fillPrice <= 0 {
		// fills API获取失败，用信号价兜底算SL/TP（不放弃OCO）。
		// 但 maybeFilled(撤单报51400)时不能拿信号价蒙——订单可能根本没成交，
		// 挂出孤儿OCO在net模式触发会反向开仓。交调用方的GetPositions核对分支处理。
		if maybeFilled || expectedPrice <= 0 {
			return "", 0, 0, 0
		}
		logError("executor", "[OCO] %s fills API获取失败，用信号价%.6f兜底挂OCO", symbol, expectedPrice)
		fillPrice = expectedPrice
	}

	// === [2026-11-22 部分成交决策] 窗口结束才动(用户定规), 三档 ===
	//   ≥50%: 留仓正常挂保护单 / 5%~50%: 补单一次(补完仍低于弃单线则弃单) /
	//   <5% 或名义<$10: 弃单 —— 残仓平掉不占床(原因=残单弃单, 冷却30min防自转,
	//   连亏计数豁免: 这是盘口深度造成的执行事故, 不代表该币不适合模型, 计入连亏
	//   会触发 24h 连亏冷却误封该币一整天)。
	topupMerged := false
	if fillSize > 0 && fillSize < size-1e-9 {
		// [竞态复核] 等待/决策期间仓位可能已被 SL/TRAIL 平掉或易主: 补单/弃单都会动真单,
		// 对着不存在的仓位操作 = 裸奔新开仓或误平新仓, 先验身份再决策。
		e.mu.RLock()
		curPos := e.positions[symbol]
		e.mu.RUnlock()
		if curPos != myPos {
			logWarn("executor", "[OCO] %s 窗口结束时仓位已易主/已平, 放弃本次部分成交决策", symbol)
			return "", fillPrice, 0, 0
		}
		ctValD := e.ctValOf(symbol)
		keepPct := envFloat("FILL_KEEP_PCT", 50) / 100
		discPct := envFloat("FILL_DISCARD_PCT", 5) / 100
		discMinUsd := envFloat("FILL_DISCARD_MIN_USD", 10)
		tier := decideFillTier(fillSize, size, fillPrice, ctValD, keepPct, discPct, discMinUsd)
		if tier == fillTierTopup {
			if addSz, addPx := e.fillTopup(symbol, direction, size-fillSize); addSz > 0 {
				// [竞态复核] 补单最长等 30s, 期间仓位可能被 SL/TRAIL 平掉:
				// 补入的成交会变成无保护的裸奔新仓 —— 立即市价清理残留(平掉交易所全部余量)。
				e.mu.RLock()
				curPos2 := e.positions[symbol]
				e.mu.RUnlock()
				if curPos2 != myPos {
					logWarn("executor", "[补单] %s 补单期间仓位已平/易主, 市价清理补入残留防裸奔(补入%.4g张)", symbol, addSz)
					if cerr := e.client.ClosePosition(symbol, "isolated", ""); cerr != nil {
						logError("executor", "[补单] %s 竞态清理失败: %v (交SyncFromOKX补记, 绝不留下裸奔仓)", symbol, cerr)
					}
					return "", fillPrice, 0, 0
				}
				fillSize, fillPrice = mergeFillVWAP(fillSize, fillPrice, addSz, addPx)
				topupMerged = true
				logInfo("executor", "[补单] %s 合并后 %.4g/%.4g张 均价%.6g", symbol, fillSize, size, fillPrice)
			}
			tier = decideFillTier(fillSize, size, fillPrice, ctValD, keepPct, discPct, discMinUsd)
		}
		if tier == fillTierDiscard {
			e.mu.Lock()
			if p, ok := e.positions[symbol]; ok && p == myPos {
				p.Size = fillSize
				if fillPrice > 0 {
					p.EntryPrice = fillPrice
				}
			}
			e.mu.Unlock()
			logWarn("executor", "[残单弃单] %s 成交%.4g/%.4g张(名义$%.2f) 低于留仓线, 平掉残仓释放床位",
				symbol, fillSize, size, fillSize*fillPrice*ctValD)
			_ = e.ClosePositionDiscard(symbol)
			return "", fillPrice, 0, 0
		}
	}

	// [P1-B] 用实际成交价重算SL/TP —— 统一走几何唯一源 calcStopsRef(fillPrice, refClosed, ...),
	// 与 OpenPosition 回写兜底/重试挂/补保护全链同源(铁律③)。原内联公式丢 RefPx 基准
	// (basis=max(price,refClosed) 是有意的回测对齐设计)且用旧 tpPct>100→0 语义, 与
	// calcStopsRef 的 tpPct>=999→0 / 空单TP钳到1%价 不一致 = 首挂与重试挂几何分叉。
	sl, tp := calcStopsRef(fillPrice, refClosed, direction, slPct, tpPct)
	// [P0-2 SL强平距断言·防线②] 挂 OCO 前查 OKX 实际强平价(liqPx)复核 SL:
	// SL 距强平价 <15%×强平距 → 收紧并 logWarn("[SL越界]")(sell 方向 SL/强平价都在上侧, 见纯函数注释)。
	sl = e.tightenSLToExchangeLiqPx(symbol, direction, fillPrice, sl)
	// [P1-C 防线②地板闸] 强平距倒逼的收窄是唯一允许的收窄(铁律④); 收窄后 SL<2% 地板 =
	// 拒挂+告警(绝不开 <2% 贴身止损仓), 也绝不放宽回宽值(铁律③)。拒挂后由看门狗接管。
	if slBelowFloor(fillPrice, sl) {
		logError("executor", "[SL地板拒挂] %s %s 防线②收窄后SL=%s 距锚%s<%.1f%%地板, 拒挂OCO(不开贴身止损仓, 不放宽), 标NeedsStopGuard交看门狗",
			symbol, direction, formatPrice(sl), formatPrice(fillPrice), slFloorPct)
		e.UpdatePositionField(symbol, func(p *Position) {
			if p == myPos {
				p.NeedsStopGuard = true
			}
		})
		return "", 0, 0, 0
	}
	// #5 滑点检查：成交价vs挂单价
	slippage := 0.0
	e.mu.Lock()
	if e.positions[symbol] != nil && e.positions[symbol].EntryPrice > 0 {
		slippage = (fillPrice - e.positions[symbol].EntryPrice) / e.positions[symbol].EntryPrice * 100
		if direction == "sell" {
			slippage = -slippage
		}
	}
	e.mu.Unlock()
	if slippage > 1.0 {
		logInfo("executor", "[滑点警告] %s 偏差%.2f%% > 1%%，平仓", symbol, slippage)
		// 延迟平仓（等OCO挂好再平）
		// [P2-① 身份校验] placeOCO 最长跑几分钟, 平仓前必须确认仓位还是自己那一笔:
		// 否则会把同币后开的新仓误平(按 symbol 盲平 = 误杀健康仓)。
		defer func() {
			time.Sleep(2 * time.Second)
			e.mu.RLock()
			cur := e.positions[symbol]
			e.mu.RUnlock()
			if cur != myPos {
				logWarn("executor", "[滑点警告] %s 仓位已易主/已平, 放弃滑点平仓(防误平新仓)", symbol)
				return
			}
			e.ClosePosition(symbol, fmt.Sprintf("滑点过大%.2f%%", slippage))
		}()
	} else if slippage > 0.3 {
		logInfo("executor", "[滑点警告] %s 偏差%.2f%% > 0.3%%", symbol, slippage)
	}

	// [2026-11-22] 按实际成交更新仓位记录(含补单合并后的量/价)。位置刻意在滑点检查之后:
	// 滑点口径必须对比原始挂单价(旧码顺序如此), 不能先被成交价覆盖。
	if fillSize < size-1e-9 || topupMerged {
		e.mu.Lock()
		if p, ok := e.positions[symbol]; ok && p == myPos {
			p.Size = fillSize
			// 用实际成交价更新入价（防止后续盈亏计算用信号价而非成交价）
			if fillPrice > 0 {
				p.EntryPrice = fillPrice
			}
		}
		e.mu.Unlock()
		// 计算实际保证金 = 张数 × 入价 × 面值 / 杠杆
		ctVal := e.ctValOf(symbol)
		lever := 1.0
		e.mu.RLock()
		if p, ok := e.positions[symbol]; ok && p == myPos && p.Leverage > 0 {
			lever = float64(p.Leverage)
		}
		e.mu.RUnlock()
		actualMargin := fillSize * fillPrice * ctVal / lever
		log.Printf("[部分成交] %s 原始%.4g张→实际%.4g张 保证金$%.2f→$%.2f 入价%.6g",
			symbol, size, fillSize, size*fillPrice*ctVal/lever, actualMargin, fillPrice)
	}

	logInfo("executor", "[OCO] %s 成交价=%s 成交张数=%.4g SL=%s TP=%s 滑点=%.2f%%", symbol, formatPrice(fillPrice), fillSize, formatPrice(sl), formatPrice(tp), slippage)

	// [2026-10-11 用户铁律] 止损保证金保障(一次性算清, 无副作用循环):
	//   sl/tp 已是回测目标值(不收窄); 若名义杠杆下强平线放不下宽止损,
	//   一次 AddPositionMargin 加保证金 → 失败则一次 SetLeverage 降杠杆(=自动补保证金),
	//   使止损完整表达; 都失败(余额不足)则照挂目标止损+告警, 绝不平仓/绝不改窄。
	//   [并发安全] 此处位于 lockOCOPlace 之前 —— 零锁状态下做网络调用(遵守"网络调用移出锁外")。
	if myPos != nil && fillPrice > 0 && slPct > 0 {
		ctValM := e.ctValOf(symbol)
		// [P2-④] 面值缺失(ctVal<=0)时 EnsureStopMargin 按 notional<=0 静默放行 =
		// 保证金保障从未执行且无人知晓。改为显式告警并跳过(不静默 no-op)。
		if ctValM <= 0 {
			logError("executor", "[保证金保障] %s 缺合约面值(ctVal<=0), 无法核算名义, 保证金保障本轮跳过(告警不静默): 止损%.2f%%照挂目标值",
				symbol, slPct)
		} else {
			notional := fillSize * fillPrice * ctValM
			e.mu.RLock()
			levI := myPos.Leverage
			e.mu.RUnlock()
			if levI <= 0 {
				levI = 10
			}
			if effLev, okM := EnsureStopMargin(e.client, symbol, notional, fillSize, levI, slPct); !okM {
				logError("executor", "[保证金保障] %s 加保证金/降杠杆均失败(余额不足?), 止损%.2f%%照挂目标值+告警(强平线可能贴近止损, 最坏≈穿仓1.5x预算内)", symbol, slPct)
			} else if effLev != levI {
				logInfo("executor", "[保证金保障] %s 有效杠杆 %dx→%dx, 止损%.2f%%完整表达(强平线已推远)", symbol, levI, effLev, slPct)
				e.mu.Lock()
				if p, ok := e.positions[symbol]; ok && p == myPos {
					p.Leverage = effLev
				}
				e.mu.Unlock()
			}
		}
	}

	// [2026-08-19 Fix] 不再预挂OCO，等限价单成交后再挂保护单
	// [2026-08-19 修复P3] 查重失败≠无单：贸然挂可能双挂，两单都触发时第二单会在
	// net模式下反向开仓。查询失败时本轮不挂，交重试链/看门狗处理。
	// [P2 OCO查重TOCTOU] "查重+挂单"整段包进 symbol 级互斥(见 lockOCOPlace):
	// 查重与挂单之间隔着网络往返, 并发的两条链都查到"无单"就会双挂。
	unlockOCO := e.lockOCOPlace(symbol)
	defer unlockOCO()
	// [P1-⑥] 防重消费点 fail-closed: 查不全(单类查询失败被合并层掩盖/条目缺 algoId =
	// 半份列表)一律当失败跳过本轮, 不把半份列表当"无单"贸然挂 —— 双挂的两单都触发时
	// 第二单在 net 模式反向开仓。
	existing, okEx := e.pendingProtectAlgoIDs(symbol)
	if !okEx {
		logError("executor", "[OCO] %s 查已有保护单失败/半份列表，本轮不挂防双挂，交重试链", symbol)
		return "", fillPrice, 0, 0
	}
	if len(existing) > 0 {
		logWarn("executor", "[OCO] %s 已有OCO单，跳过", symbol)
		return "", fillPrice, 0, 0
	}

	side := "sell"
	if direction == "sell" {
		side = "buy"
	}
	szStr := formatSize(fillSize, e.lotSzOf(symbol)) // 用实际成交张数，非原始size
	tickSz := e.tickSzOf(symbol)
	// [P0-2] 触发价远离市价取整 + minDist，防 51277/51280 与贴价裸奔
	// 锚点优先实时价（fillPrice 可能已过时）
	mkt := fillPrice
	if px, perr := e.client.GetTickerPrice(symbol); perr == nil && px > 0 {
		mkt = px
	}
	slAbove := direction == "sell" // 空单 SL 在上
	slAdj := alignTriggerAway(sl, mkt, tickSz, slAbove)
	// [P2-③/P0-2] TP 腿统一走 resolveProtectTP(唯一语义源): 真实TP未越价→挂真腿;
	// tp<=0/越价 → 极远占位腿(realTP=false), 挂单照走双腿 OCO, 本地只存 0。
	tpAdj, realTP := resolveProtectTP(direction, mkt, tp, tickSz, true)
	if tpAdj <= 0 {
		// 锚点异常(算不出占位价): 拒挂保留现状, 绝不退回 trigger 路径(51205死路)
		logError("executor", "[OCO] %s 无可用TP挂单锚点(mkt=%v), 拒挂交看门狗", symbol, mkt)
		return "", fillPrice, 0, 0
	}
	if !realTP {
		logInfo("executor", "[OCO] %s 无有效TP(tp=%v), 极远TP占位=%v (trigger+reduceOnly被OKX拒51205, 强制走OCO)", symbol, tp, tpAdj)
	}
	if (slAbove && slAdj <= mkt) || (!slAbove && slAdj >= mkt) {
		logInfo("executor", "[OCO] %s SL=%v 非法侧 %v，交看门狗", symbol, slAdj, mkt)
		return "", fillPrice, 0, 0
	}
	slStr := formatPriceTickSz(slAdj, tickSz)
	tpStr := formatPriceTickSz(tpAdj, tickSz)

	result, err := e.client.PlaceAlgoOrder(symbol, side, "", szStr, tpStr, tpLimitPx(tpAdj, tickSz), slStr, slOrdPxMarket)
	if err != nil {
		logError("executor", "[OCO] 挂单失败 %s: %v", symbol, err)
		return "", fillPrice, 0, 0
	}

	// [P1-2a] 返回实际挂单触发价(字符串原样解析, 即 OKX 端真实 slTriggerPx/tpTriggerPx),
	// 供调用方回写本地 StopLoss/TakeProfit —— 比 slPct/tpPct 原值回算更贴近真相。
	// [P0-2 占位TP语义] placedTP 仅在"真实TP"时非0: 占位腿(placeholderTP)=不挂止盈,
	// 一律存 0 —— pos.TakeProfit/SavePosStops/重启重建/补保护读到 0 全部走 placeholderTP
	// 双腿, 全链只有一套"0=无止盈"语义, 占位价绝不冒充真实止盈。
	placedSL := parsePx(slStr)
	placedTP := 0.0
	if realTP {
		placedTP = parsePx(tpStr)
	}
	logInfo("executor", "[OCO] %s 已挂 SL=%s(市价) TP=%s(限价) algoId=%s",
		symbol, formatPrice(slAdj), formatPrice(tpAdj), result.AlgoID)
	// [2026-10-11] 真实触发价落盘: 带仓重启补挂时按开仓时刻读回, 不再用默认2%/3%几何
	// [2026-11-20 P1-1/P1-2] 统一落盘出口 persistProtectState(含 hold + 强单档位)
	e.persistProtectState(symbol, placedSL, placedTP, myPos)
	return result.AlgoID, fillPrice, placedSL, placedTP
}

// maxSpreadPct 盘口差价上限已从 config 读取（不写死），见 Executor.maxSpreadPct。
// 原 0.5% 写死值会误杀中等流动性币（如 TTMI 盘口 1.265%），已改为 config.MaxSpreadPct（默认 1.5%）。

// parsePx 解析 OKX 返回的价格字符串。解析不了返回 0，调用方据此跳过检查
// （不用「合理默认值」蒙，那会让保护静默失效）。
func parsePx(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

// entryFallbackPx 盘口拿不到/模拟盘时的回退挂单价: 往能成交的方向偏移 0.1%(买上卖下,
// taker 行为)。旧方向是反的(买往下 ×0.999)=排队等, 07-31 成交率仅 5.8%。
// [F组⑧⑨] 提取为生产纯函数, 测试直测生产实现(不再测试内复刻常量自证)。
func entryFallbackPx(direction string, px float64) float64 {
	if direction == "buy" {
		return px * 1.001
	}
	return px * 0.999
}

// spreadTooWide 盘口差价是否超过阈值 maxSpreadPct(%)。解析不了/倒挂 → 不拦,
// 交由后续流程处理(拦错=拒真单, 与保护初衷相反)。[F组⑨] OpenPosition 的点差
// 判据收敛到本函数, 测试打生产实现而非测试内复刻(复刻=改阈值测试照绿的假证)。
func spreadTooWide(bid, ask string, maxSpreadPct float64) bool {
	b, a := parsePx(bid), parsePx(ask)
	if !(b > 0 && a > b) {
		return false
	}
	return (a-b)/b*100 > maxSpreadPct
}

// tpLimitPx 止盈的委托价：挂限价单吃 maker 费率(0.02%)，而非市价的 taker(0.05%)。
//
// 实测账单（07-25→07-31，677笔）：手续费 -$3.50，是已实现盈亏 -$0.48 的 7.3 倍。
// 开平各占一半，平仓侧约 $1.75；止盈那部分改 maker 能省掉一半。
//
// 止盈能改是因为它的语义是「价格到了我要的位置就走」—— 限价单挂在触发价上，
// 吃不满最坏也就是仓位留着，止损单仍在守。
// 止损绝不能改（下面 slOrdPx 保持 "-1" 市价）：止损触发时价格正朝不利方向冲，
// 限价单根本吃不到会被一路穿过，止损形同虚设直到强平。
// 07-30 ACH -3.21 就是止损没执行一路到强平的形态，改限价会让它变常态。
//
// 委托价直接用触发价：往有利方向偏移能提高成交价但会降成交率，
// 而止盈没成交等于白等一轮，不值得。
func tpLimitPx(tp, tickSz float64) string {
	if tp <= 0 {
		return ""
	}
	return formatPriceTickSz(tp, tickSz)
}

// slOrdPxMarket 止损委托价固定市价。OKX 用 "-1" 表示市价委托。
const slOrdPxMarket = "-1"

// placeOCOWithPrice 用预计算的SL/TP直接挂OCO（重试用，不重新获取成交价）。
// 返回 (algoId, reused, placedTP): reused=true 表示查重后复用已有旧单 —— 本次并没有新挂,
// 挂着的仍是旧单的 SL/TP。调用方(撤单失败后的重试/retighten)拿到 reused 时绝不能
// 把本次的 SL/TP 回写进本地记录, 否则误报"已按新值挂单"(P1-2b)。
// [P0-2 占位TP语义] placedTP 仅在"真实TP"时非0; 占位腿(placeholderTP)=不挂止盈=0,
// 调用方回写 pos.TakeProfit 必须用它, 绝不把占位价当真实止盈。
func (e *Executor) placeOCOWithPrice(symbol, direction string, size float64, sl, tp float64) (string, bool, float64) {
	// [2026-08-24 修复] 校验TP相对当前市价合法性(越界处理统一收敛到 resolveProtectTP,
	// 见下方 [P2-③]: 不再"钳回市价内侧0.1%"—— 0.1% 贴身TP 即触发, 是第二套口径)。
	mkt := 0.0
	if curPx, tErr := e.client.GetTickerPrice(symbol); tErr == nil && curPx > 0 {
		mkt = curPx
	}
	// [P0-2 SL强平距断言·防线②] 挂 OCO 前查 OKX 实际强平价(liqPx)复核 SL,
	// SL 距强平价 <15%×强平距 → 收紧并 logWarn("[SL越界]")。锚取本地入场价(缺失退现价)。
	ref := 0.0
	e.mu.RLock()
	posPtr := e.positions[symbol]
	e.mu.RUnlock()
	if posPtr != nil && posPtr.EntryPrice > 0 {
		ref = posPtr.EntryPrice
	}
	if ref <= 0 {
		ref = mkt
	}
	sl = e.tightenSLToExchangeLiqPx(symbol, direction, ref, sl)

	// 确认没有已存在的OCO单（防重复挂单）。
	// [2026-08-19 修复P3] 查询失败≠无单，失败时不挂（防双挂反向开仓），交看门狗。
	// [P2 OCO查重TOCTOU] "查重+挂单"整段包进 symbol 级互斥(见 lockOCOPlace),
	// 并发链路不会都查到"无单"后双挂。
	unlockOCO := e.lockOCOPlace(symbol)
	defer unlockOCO()
	// [P1-⑥] 同 placeOCO: 半份列表 fail-closed, 本轮不挂(防双挂反向开仓)
	rows, okEx := e.pendingProtectAlgoRows(symbol)
	if !okEx {
		logError("executor", "[OCO重试] %s 查已有保护单失败/半份列表，本轮不挂", symbol)
		return "", false, 0
	}
	if len(rows) > 0 {
		// [2026-10-11 P1 孤儿保护单] 复用前四重校验(方向/张数±25%/触发价带/年代):
		//   校验不过 = 孤儿旧单, 不复用(复用孤儿=挂着对本仓不生效的保护=裸奔) → 撤旧挂新。
		//   撤失败 fail-closed: 标 NeedsStopGuard 且不挂新单(孤儿还在就挂新 = 双单,
		//   都触发时第二单在 net 模式反向开仓)。
		// [P1-⑥] 孤儿单四重校验用 posPtr(函数级, 锁内快照)
		if id, ok := FirstValidProtectAlgo(rows, direction, size, ref, PosOpenTimeFor(posPtr)); ok {
			// [P1-2b] 复用旧单标记 reused=true: 挂的仍是旧SL/TP, 调用方不得回写本次值
			logInfo("executor", "[OCO] %s 已有OCO单(algoId=%s)，复用不重复挂(reused)", symbol, id)
			// [2026-11-20 P1-2] 复用也补落盘: 旧单可能出自零落盘路径(placeOCOWithPrice 旧版),
			// 至少 hold/档位要补齐(sl=0 → SavePosStops 跳过, 不冒充实际挂单价)。
			e.persistProtectState(symbol, 0, 0, posPtr)
			return id, true, 0
		}
		for _, r := range rows {
			aid, _ := r["algoId"].(string)
			if aid == "" {
				continue
			}
			if cerr := e.client.CancelAlgos(aid, symbol); cerr != nil {
				logError("executor", "[OCO重试] %s 撤孤儿保护单失败 algoId=%s: %v — fail-closed不挂新单(防双单反向开仓), 标NeedsStopGuard", symbol, aid, cerr)
				e.UpdatePositionField(symbol, func(p *Position) { p.NeedsStopGuard = true })
				return "", false, 0
			}
			logWarn("executor", "[OCO重试] %s 已撤孤儿保护单 algoId=%s, 换挂本仓OCO(撤旧挂新)", symbol, aid)
		}
	}

	side := "sell"
	if direction == "sell" {
		side = "buy"
	}
	szStr := formatSize(size, e.lotSzOf(symbol))
	tickSz := e.tickSzOf(symbol)
	// [P0-2] 同 placeOCO：远离市价 + minDist
	noTicker := false
	if mkt <= 0 {
		mkt = (sl + tp) / 2
		if tp <= 0 {
			mkt = sl
		}
		noTicker = true
	}
	slAbove := direction == "sell"
	slAdj := alignTriggerAway(sl, mkt, tickSz, slAbove)
	// [2026-09-25 3-11] 取不到现价时必须放弃真实 TP 腿(假锚点 (sl+tp)/2 永远把 TP 判成
	//   "未越市价", 真实价格可能早已越过 → OKX 拒 51277 整单失败), 落到极远占位腿(双腿仍挂)。
	//   SL 腿不受影响: 方向由 direction 决定(开仓方向,确定可靠), 不依赖锚点真假。
	if noTicker && tp > 0 {
		logError("executor", "[OCO重试] %s 取不到现价，假锚点无法校验TP侧 → 放弃真实TP走极远占位腿(防51277整单失败)", symbol)
	}
	// [P2-③/P0-2] TP 腿统一走 resolveProtectTP(唯一语义源): 真实TP未越价→真腿;
	// tp<=0/越价/锚点无效 → 极远占位腿(realTP=false), 双腿 OCO, 本地只存 0。
	tpAdj, realTP := resolveProtectTP(direction, mkt, tp, tickSz, !noTicker)
	if tpAdj <= 0 {
		logError("executor", "[OCO重试] %s 无可用TP挂单锚点(mkt=%v), 拒挂交看门狗", symbol, mkt)
		return "", false, 0
	}
	if !realTP {
		logInfo("executor", "[OCO重试] %s 无有效TP, 极远TP占位=%v (trigger+reduceOnly被OKX拒51205, 强制走OCO)", symbol, tpAdj)
	}
	if (slAbove && slAdj <= mkt) || (!slAbove && slAdj >= mkt) {
		logWarn("executor", "[OCO重试] %s SL非法侧，跳过", symbol)
		return "", false, 0
	}
	// [P1-C 防线②地板闸] 收窄后 SL<2% 地板 = 拒挂+告警(绝不开贴身止损仓, 不放宽)。
	if slBelowFloor(ref, sl) {
		logError("executor", "[SL地板拒挂] %s %s 防线②收窄后SL=%s 距锚%s<%.1f%%地板, 拒挂OCO(不开贴身止损仓, 不放宽), 标NeedsStopGuard交看门狗",
			symbol, direction, formatPrice(sl), formatPrice(ref), slFloorPct)
		e.UpdatePositionField(symbol, func(p *Position) { p.NeedsStopGuard = true })
		return "", false, 0
	}
	slStr := formatPriceTickSz(slAdj, tickSz)
	tpStr := formatPriceTickSz(tpAdj, tickSz)
	result, err := e.client.PlaceAlgoOrder(symbol, side, "", szStr, tpStr, tpLimitPx(tpAdj, tickSz), slStr, slOrdPxMarket)
	if err != nil {
		logError("executor", "[OCO重试] 挂单失败 %s: %v", symbol, err)
		return "", false, 0
	}

	placedTP := 0.0
	if realTP {
		placedTP = parsePx(tpStr) // [P0-2] 占位腿不回写: 占位=无止盈, 本地存 0
	}
	logInfo("executor", "[OCO重试] %s 已挂 SL=%s(市价) TP=%s(限价) algoId=%s",
		symbol, formatPrice(sl), formatPrice(tpAdj), result.AlgoID)
	// [2026-11-20 P1-2] 重试链/防线②收紧/启动对账补挂的仓必须落盘: 此前本函数成功路径
	// 零落盘 → 该仓 pos_stops 无记录 → SaveTrailState 拒写/hold 退常量, 重启丢全部状态。
	e.persistProtectState(symbol, parsePx(slStr), placedTP, posPtr)
	return result.AlgoID, false, placedTP
}

// PlaceOCOWithPrice 用预计算的SL/TP直接挂OCO（导出方法，供 engine 启动对账调用）。
// 签名保持 (algoId, 0) 兼容 engine 调用方; 复用旧单与新挂在此不区分,
// 需要 reused 标记的内部调用方请用 placeOCOWithPrice。
func (e *Executor) PlaceOCOWithPrice(symbol, direction string, size float64, sl, tp float64) (string, float64) {
	// [P2复查] size必须是张数绝对值: OKX net模式空单pos<0, 直接透传会让保护单
	//   sz为负被拒->空单无止损裸奔。此处卡点归一, 调用方无需各自Abs。
	size = math.Abs(size)
	id, _, _ := e.placeOCOWithPrice(symbol, direction, size, sl, tp)
	return id, 0
}

// reconcileByFills 查 OKX 成交记录拿真实平仓价，统一处理「仓位已不存在(51023)」场景。
// 【2026-08-13 v1.34.49 P0-1】抽出自 ClosePosition 的 51023 分支与 SyncFromOKX 的强平补记，
// 两处共用同一套逻辑：按方向过滤最近24h平仓成交 → ±50%偏离检查 → 重算pnl记账。
// 消除旧代码「强平 vs 自己OCO止损」归因混乱，且 OKX 限流查不到 fills 时不编造盈亏、不入黑名单死等。
// 返回值: (exitPx, ok) —— ok=false 表示查不到真实成交价(限流/尚未成交)，调用方应标待对账不入账面。
func (e *Executor) reconcileByFills(pos *Position) (float64, bool) {
	px, _, ok := e.reconcileByFillsTS(pos)
	return px, ok
}

// reconcileByFillsTS 同 reconcileByFills, 并返回该成交的真实时刻(fills ts)。
// [P1-②] 平仓落库的 exit_time 必须用它: 落"写入时刻"会让 UNIQUE 指纹
// (symbol, entry_time, exit_time, account) 跨重启每次漂移 → 同一笔被反复补录, 盈亏双计。
func (e *Executor) reconcileByFillsTS(pos *Position) (float64, time.Time, bool) {
	if e.client == nil || pos == nil {
		return 0, time.Time{}, false
	}
	time.Sleep(1 * time.Second) // 等 OKX 把 OCO/强平成交落库(常延迟)
	fills, err := e.client.GetFills(pos.Symbol, 100)
	if err != nil || len(fills) == 0 {
		return 0, time.Time{}, false
	}
	px, ts, ok := pickExitFromFills(fills, pos, time.Now().UnixMilli())
	if !ok {
		return 0, time.Time{}, false
	}
	return px, time.UnixMilli(ts), true
}

// selectExitForSettle [2026-10-21 必修②] 平仓落账挑价唯一口径: 入场锚定版 pickExitFromFills
// (方向过滤+入场成交锚定+±20%偏离过滤, fail-safe 不猜价)。
//
// 统一前 ClosePosition/settleFilledClose 各自内联"60s窗口内第一笔反向成交"(无入场下界,
// 取窗口内第一条命中), 与 pickExitFromFills"入场锚之后最早反向成交"是两条挑价规则:
// 同一笔平仓两条路径可能挑出不同 exitPrice → 指纹含出价 → 去重失效 → trades.db 双行
// (部分成交/多段成交时窗口内首条 vs 锚后最早必然是两笔不同成交)。现全部收敛到本函数。
func selectExitForSettle(fills []okx.Fill, pos *Position, nowMs int64) (float64, time.Time, bool) {
	px, ts, ok := pickExitFromFills(fills, pos, nowMs)
	if !ok {
		return 0, time.Time{}, false
	}
	return px, time.UnixMilli(ts), true
}

// pickExitFromFills [2026-10-11 P0] 从成交记录挑本单平仓成交(纯函数, 可单测)。
// 成交自我锚定, 不再依赖 pos.EntryTime(同步路径常缺→下界失效):
//
//	旧bug: tmp.Position 不带 EntryTime → entryMs=0 → "取最早反向成交"命中上一单的
//	平仓成交(MAGIC 10-11 12:13 出=0.09839 被两次补记复用) → 大亏记成盈利(+0.97%/+2.06%)
//	→ 连亏计数清零 → 6h冷却失效 → 42分钟连开4单(-20U)。
//
// 锚定法: 入场成交=最后同向且价≈入价(±3%)的成交, 平仓成交=其后第一笔反向成交。
// 锚不到(成交窗口滚出/查不到) 且无 EntryTime → fail-safe 不猜(调用方走 PENDING_RECONCILE)。
func pickExitFromFills(fills []okx.Fill, pos *Position, nowMs int64) (float64, int64, bool) {
	if pos == nil {
		return 0, 0, false
	}
	// [2026-10-11 P1] 入价未知不挑价: EntryPrice=0 时 ±3%锚定/±20%偏离过滤会静默关闭,
	//   且调用方 px/0=+Inf 记成盈利 → 连亏清零(10-11 事故同族)。fail-safe 不猜。
	if pos.EntryPrice <= 0 {
		return 0, 0, false
	}
	// [2026-10-11 P1] 方向未知不挑价: Side 空串时'平仓须反向'过滤恒真, 任意成交都能当平仓价。
	if pos.Side != "buy" && pos.Side != "sell" {
		return 0, 0, false
	}
	now := nowMs
	entryMs := int64(0)
	if !pos.EntryTime.IsZero() {
		entryMs = pos.EntryTime.UnixMilli() // 兜底下界(入价锚定失败时用)
	}
	anchTs := int64(0)
	for _, f := range fills {
		if f.Symbol != pos.Symbol || f.Side != pos.Side || f.Price <= 0 || now-f.Timestamp >= 86400000 {
			continue
		}
		if pos.EntryPrice > 0 {
			dev := (f.Price - pos.EntryPrice) / pos.EntryPrice * 100
			if dev > 3 || dev < -3 { // 入场成交价≈入价(±3%滑点内)
				continue
			}
		}
		if f.Timestamp > anchTs {
			anchTs = f.Timestamp
		}
	}
	if anchTs > 0 {
		entryMs = anchTs // 锚定成功: 严格取本单入场成交之后
	} else if entryMs == 0 {
		return 0, 0, false // 无锚又无入场时刻 → 不猜
	}
	bestPx, bestTs := 0.0, int64(0)
	for _, f := range fills {
		// 按方向过滤：平仓成交 side 与持仓 side 相反(做空 pos=sell 平仓是 buy)
		if f.Symbol == pos.Symbol && f.Side != pos.Side && now-f.Timestamp < 86400000 && f.Timestamp >= entryMs && f.Price > 0 {
			if pos.EntryPrice > 0 {
				deviation := (f.Price - pos.EntryPrice) / pos.EntryPrice * 100
				// 【2026-08-13 v1.34.50 修复】偏离阈值从 ±50% 降到 ±20%。
				// 旧 ±50% 对低波动币(BAND SL≈2.8%)远高于任何合理滑点=几乎不保护，
				// 强平/插针单若偏离>50%会被 continue 漏记(trades.db 失真)。
				// ±20% 仍能过滤掉"行情源错乱导致的荒谬成交价"，但不漏正常强平单。
				if deviation > 20 || deviation < -20 {
					continue
				}
			}
			if bestTs == 0 || f.Timestamp < bestTs {
				bestPx, bestTs = f.Price, f.Timestamp
			}
		}
	}
	if bestTs > 0 {
		return bestPx, bestTs, true
	}
	return 0, 0, false
}

// importFallbackStopsPct [2026-10-11 P0-2尾] 恢复仓双源(保护单反查/pos_stops)都拿不到
// 真实触发价时的兜底几何: 策略上限 SL=8%/TP=24%(3:1, 与验证口径同族: SL=min(12×ATR,8%)的
// 上限值 + TP/SL≈3)。禁用 config 默认 2%/3% —— 那是 TIA 假止损(-3.82U) 与 MAGIC 假止盈
// (大鱼收成小鱼) 两起事故的共同出生地。SL 再由强平钳(0.85×保守强平距)收窄后挂出。
func importFallbackStopsPct() (slPct, tpPct float64) {
	return 8.0, 24.0
}

// ensureImportStopMargin [2026-10-11 铁律①] 恢复仓 OCO 落地后的止损保证金保障。
// 失败链与 OpenPosition 成交后保障同一条(用户定): ①AddPositionMargin 加保证金
// → ②失败降杠杆(逐仓降杠杆=自动补保证金) → ③都失败(余额不足)止损照挂目标值+告警。
// 绝不平仓、绝不把止损改窄。[并发安全] 纯网络调用, 调用方必须处于无锁上下文
// (同步导入的 OCO goroutine), 遵守"网络调用移出锁外"铁律(09-28 死锁教训)。
func (e *Executor) ensureImportStopMargin(pos *Position, slPct float64) {
	if pos == nil || slPct <= 0 {
		return
	}
	ctv := pos.CtVal
	if ctv <= 0 {
		ctv = e.ctValOf(pos.Symbol)
	}
	// [P2-④] 面值缺失(ctVal<=0)时 EnsureStopMargin 按 notional<=0 静默放行 =
	// 保证金保障从未执行且无人知晓。改为显式告警并跳过(不静默 no-op)。
	if ctv <= 0 {
		logError("executor", "[保证金保障] %s 缺合约面值(ctVal<=0), 无法核算名义, 恢复仓保证金保障本轮跳过(告警不静默): 止损%.2f%%照挂目标值",
			pos.Symbol, slPct)
		return
	}
	notional := pos.Size * pos.EntryPrice * ctv
	lev := pos.Leverage
	if lev <= 0 {
		lev = 10
	}
	if effLev, ok := EnsureStopMargin(e.client, pos.Symbol, notional, pos.Size, lev, slPct); !ok {
		logError("executor", "[保证金保障] %s 加保证金/降杠杆均失败(余额不足?), 恢复仓止损%.2f%%照挂目标值+告警(绝不平仓/绝不改窄)",
			pos.Symbol, slPct)
	} else if effLev != lev {
		logInfo("executor", "[保证金保障] %s 有效杠杆 %dx→%dx, 恢复仓止损%.2f%%完整表达(强平线已推远)",
			pos.Symbol, lev, effLev, slPct)
		e.UpdatePositionField(pos.Symbol, func(p *Position) {
			if p == pos {
				p.Leverage = effLev
			}
		})
	}
}

// recordGhostClose 幽灵仓记账: 平仓请求失败但 OKX 端已被 OCO/强平平掉时，
// 查 fills 补记真实盈亏到 trades.db 并计入连亏冷却。
// ★ [2026-09-22 修复] 之前该路径只删本地记录 -> trades.db 漏记 + 连亏冷却漏计
//
//	（MUBARAK 2026-09-22 实测：两笔平仓只入账一笔，连亏计数少 1）
//
// [P2 锁约定] Unlocked 版: 调用方必须未持有 e.mu —— 内部 setCooldownByPnl 自己加锁,
// 持锁上下文调用会自锁。持锁调用方(同步补记链)用 settleVanishedPosLocked。
func (e *Executor) recordGhostCloseUnlocked(pos *Position, reason string) {
	if exitPrice, exitTs, okFill := e.reconcileByFillsTS(pos); okFill {
		var pnl float64
		if pos.Side == "buy" {
			pnl = (exitPrice/pos.EntryPrice - 1) - e.fee*2
		} else {
			pnl = (1 - exitPrice/pos.EntryPrice) - e.fee*2
		}
		logInfo("executor", "[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s(OKX已平,补记)",
			pos.Symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason)
		if e.onCloseLog != nil {
			e.closeLogAsync(fmt.Sprintf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s(补记)",
				pos.Symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason))
		}
		e.recordTrade(pos, exitPrice, pnl, reason+"(OKX已平,补记)", withExitTs(exitTs))
		e.setCooldownByPnl(pos.Symbol, pnl, pos.Side)
	} else {
		logInfo("executor", "[平仓] %s 仓位已不存在但查不到成交记录（盈亏以OKX账单为准）", pos.Symbol)
		if e.onCloseLog != nil {
			e.closeLogAsync(fmt.Sprintf("[平仓] %s %s 成交价待核对 原因=%s", pos.Symbol, pos.Side, reason))
		}
		// [2026-09-28 记账漏洞修复] 查不到成交价≠可以零写库: 留 PENDING_RECONCILE 占位行。
		e.recordPending(pos, reason+"(OKX已平,成交价未知)")
	}
}

// settleVanishedPos 本地持仓记录即将被删除(该仓已在 OKX 端结束)时的统一销账。
//
// [2026-09-28 记账漏洞修复] 删除持仓记录就是一条平仓路径, 必须在 trades.db 留行:
// 有可信平仓价(real=true)就按真实盈亏落库, 否则写 PENDING_RECONCILE 占位行
// —— 绝不拿"入价≈出价"的假行污染统计, 也绝不零写库让整笔交易消失。
//
// [P2 锁约定] Locked 版: 调用方必须已持有 e.mu(3 个调用点都在 syncFromOKXOnce 持锁段),
// 内部走 setCooldownByPnlLocked/recordTradeLocked/recordPendingLocked, 命名带 Locked 防
// 自锁陷阱。不持锁的调用方用 recordGhostCloseUnlocked。
func (e *Executor) settleVanishedPosLocked(lp *Position, exitPx float64, exitTs time.Time, real bool, reason string, opts ...recordOpt) {
	if lp == nil {
		return
	}
	if real && exitPx > 0 && lp.EntryPrice > 0 {
		var pnl float64
		if lp.Side == "buy" {
			pnl = (exitPx/lp.EntryPrice - 1) - e.fee*2
		} else {
			pnl = (1 - exitPx/lp.EntryPrice) - e.fee*2
		}
		logInfo("executor", "[平仓补记] %s %s 入=%.6g 出=%.6g 盈亏=%.2f%% 原因=%s",
			lp.Symbol, lp.Side, lp.EntryPrice, exitPx, pnl*100, reason)
		if e.onCloseLog != nil {
			e.closeLogAsync(fmt.Sprintf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s(补记)",
				lp.Symbol, lp.Side, formatPrice(lp.EntryPrice), formatPrice(exitPx), pnl*100, reason))
		}
		e.recordTradeLocked(lp, exitPx, pnl, reason, append([]recordOpt{withExitTs(exitTs)}, opts...)...)
		// [10-09修复] 补记路径也走冷却+连亏计数: 原来为防死锁整段跳过 ->
		//   OKX端止损(OCO触发)平仓后无冷却无连亏计数, MAGIC 22:32亏平22:41重开再挨刀(-15U/h)。
		//   连亏冷却对止损路径失效=最常见亏损路径裸奔。改调持锁版(本函数持 e.mu 调用, 免死锁)。
		//   setCooldownByPnlLocked 内部已含 recentCloses 登记(防幽灵重导)。
		e.setCooldownByPnlLocked(lp.Symbol, pnl, lp.Side)
		return
	}
	e.recordPendingLocked(lp, reason, append([]recordOpt{withExitTs(exitTs)}, opts...)...)
}

// cancelOrdersForClose 撤掉该合约所有"会挡住平仓"或"平仓后残留"的单。三路互补, 缺一不可:
//
//	① 本地 pos.AlgoID 直接撤(失败重试3次) —— 不依赖 OKX 查询, 覆盖查询超时/429 时漏撤
//	   (AXTI 实测: 只查 OKX 会漏撤 → 仓平了但 OCO 保护单还挂在 OKX, APP 里能看到残留单)
//	② GetPendingProtectAlgos 查 OKX 残留 algo —— 覆盖本地 AlgoID 为空(异步回填未完成)
//	   或已被新仓覆盖的情况(MMT 实测: OCO 在平仓完成后才上链)
//	③ GetPendingOrders 撤所有普通挂单 —— **不能只查 limit**: reduceOnly 的 market 单
//	   同样会挡住 close-position(→51115), 只查 limit 漏掉它曾导致平仓流程卡死
//
// 调用时机(2026-09-25 1-1 修复后): 仅在 51115 挡路时、以及平仓成功后。
// 不再预防性地在平仓前调用 —— 那会让仓位在"撤了保护 but 还没平掉"的窗口里裸奔。
func (e *Executor) cancelOrdersForClose(symbol string, pos *Position) {
	if pos != nil && pos.AlgoID != "" {
		for attempt := 0; attempt < 3; attempt++ {
			if err := e.client.CancelAlgos(pos.AlgoID, symbol); err != nil {
				if strings.Contains(err.Error(), "51400") { // 已成交/已撤/不存在
					break
				}
				logWarn("executor", "[平仓] 取消OCO重试 %s algoId=%s (第%d次): %v", symbol, pos.AlgoID, attempt+1, err)
				time.Sleep(1 * time.Second)
			} else {
				logInfo("executor", "[平仓] 取消OCO成功 %s algoId=%s", symbol, pos.AlgoID)
				break
			}
		}
	}
	// [P1-⑥] 清理消费点 fail-closed: 半份列表(单类查询失败被合并层掩盖/条目缺 algoId)
	// 不整撤也不误报"已清干净", 本轮跳过, 交延迟撤单/看门狗兜底。
	if ids, okIDs := e.pendingProtectAlgoIDs(symbol); !okIDs {
		logWarn("executor", "[平仓] 兜底查pending OCO失败/半份列表 %s: 本轮跳过(交延迟撤单兜底)", symbol)
	} else {
		for _, id := range ids {
			if err := e.client.CancelAlgos(id, symbol); err != nil {
				logError("executor", "[平仓] 兜底取消OCO失败 %s algoId=%s: %v", symbol, id, err)
			} else {
				logInfo("executor", "[平仓] 兜底取消OCO成功 %s algoId=%s", symbol, id)
			}
		}
	}
	if pendingOrders, err := e.client.GetPendingOrders(symbol); err != nil {
		// [吞错清理] 查pending挂单失败此前静默跳过, 补上下文(symbol/操作名), 逻辑不变
		logWarn("executor", "[平仓] 兜底查pending挂单失败 %s: %v(本轮跳过)", symbol, err)
	} else {
		for _, ord := range pendingOrders {
			if id, ok := ord["ordId"].(string); ok && id != "" {
				if _, err := e.client.CancelOrder(symbol, id); err != nil {
					logError("executor", "[平仓] 取消挂单失败 %s ordId=%s: %v", symbol, id, err)
				} else {
					logInfo("executor", "[平仓] 取消挂单成功 %s ordId=%s", symbol, id)
				}
			}
		}
	}
}

// ClosePositionDiscard [2026-11-22 残单弃单] 平掉部分成交留下的微型残仓(执行弃单, 非策略出场):
//
//	记账照常(原因=残单弃单, 可与正常盈亏分开统计); 冷却 30 分钟(防"开→残→弃→马上又开"
//	自转空付手续费); 连亏计数豁免(不++也不清零) —— 弃单是盘口深度造成的执行事故,
//	不代表该币不适合模型, 计入连亏会触发 24h 连亏冷却误封该币一整天。
func (e *Executor) ClosePositionDiscard(symbol string) error {
	e.mu.Lock()
	if e.discardCdOnce == nil {
		e.discardCdOnce = make(map[string]bool)
	}
	e.discardCdOnce[symbol] = true
	e.mu.Unlock()
	err := e.ClosePosition(symbol, "残单弃单")
	// 无论成败清掉一次性标记, 防止泄漏污染后续正常平仓的连亏口径
	e.mu.Lock()
	delete(e.discardCdOnce, symbol)
	e.mu.Unlock()
	return err
}

func (e *Executor) ClosePosition(symbol, reason string) error {
	// [2026-10-26 纯影子·占床] 影子仓: 本地按现价结算(占床/冷却/连亏与实盘同一条路径), 不发交易所请求
	e.mu.RLock()
	sp := e.positions[symbol]
	e.mu.RUnlock()
	if sp != nil && sp.Shadow {
		px, err := e.client.GetTickerPrice(symbol)
		if err != nil || px <= 0 {
			return fmt.Errorf("影子平仓取价失败 %s: %v", symbol, err)
		}
		e.shadowClose(sp, reason, px)
		return nil
	}
	// [2026-10-24 观察模式] 不主动平仓(OKX 侧 OCO 触发后由 SyncFromOKX 记账, 不走这里)
	if observeOnly.Load() {
		logObserveClose(symbol, reason)
		return nil
	}
	e.mu.Lock()
	pos, ok := e.positions[symbol]
	if !ok {
		e.mu.Unlock()
		return fmt.Errorf("无持仓: %s", symbol)
	}
	// 标记正在平仓，防止重复触发
	if pos.Closing {
		e.mu.Unlock()
		return fmt.Errorf("已在平仓中: %s", symbol)
	}
	pos.Closing = true
	e.mu.Unlock()
	// [2026-11-20] 平仓发起即登记"刚平仓"，堵"成交→记账"窗口里的同步滞后快照重建（见 noteCloseIntent）。
	e.noteCloseIntent(symbol)

	// 函数结束时重置Closing标记（无论成功失败）
	defer func() {
		e.mu.Lock()
		if p, ok := e.positions[symbol]; ok && p == pos {
			p.Closing = false
		}
		e.mu.Unlock()
	}()

	// [2026-09-25 1-1 修复] 撤单不再预防性地发生在平仓之前。
	//
	//   原顺序: 撤OCO → 撤残留algo → 撤所有挂单 → **才发** close-position。
	//   后果: 从第一个撤单成功起、到平仓成交止, 这个仓位**零止损保护**;
	//         平仓一旦失败(网络/限流/51108), 留下的是"保护已撤、仓还在"的最坏状态。
	//         closePositionSplit 上方那句注释「服务端OCO仍在保护」因此是假的 —— OCO 早被这里撤了。
	//
	//   为什么不能简单地"只平不撤": OKX 在存在挂单时 close-position 会被 **51115** 拒绝
	//         (含 reduceOnly 的 market 单, 只查 limit 会漏 —— 历史上卡死过的根因)。
	//   改法: 先直接平; **仅在 51115 时**才撤单并重试(该分支本就存在, 已实测有效);
	//         平仓成功后统一清理残留单(此时仓位已平, 撤单是纯清理, 不存在无保护窗口)。
	//
	//   净效果: 常规路径仓位全程带保护成交; 平仓失败时保护单**保留不动**, 交看门狗下一轮重试,
	//         不再出现"裸奔等平仓"。撤单逻辑统一收敛到 cancelOrdersForClose。
	// 平仓（单向持仓模式，不传posSide）
	if err := e.client.ClosePosition(symbol, "isolated", ""); err != nil {
		// 51108: 仓位超出市价平仓限额 → 拆单平仓（避免 ClosePosition ↔ ClosePositionLimit 死循环）
		if strings.Contains(err.Error(), "51108") {
			logInfo("executor", "[平仓] %s 仓位超出市价限额(51108)，拆单平仓", symbol)
			return e.closePositionSplit(symbol, reason+"(51108拆单)")
		}
		// 51023: 仓位已不存在（被OCO/强平/手动平掉），查fills获取真实盈亏
		if strings.Contains(err.Error(), "51023") {
			logInfo("executor", "[平仓] %s OKX仓位已不存在，查询成交记录...", symbol)
			exitPrice, exitTs, ok := e.reconcileByFillsTS(pos)
			if !ok {
				// 查不到真实成交价: 不编造盈亏; 标待对账+冷却, 写 PENDING_RECONCILE 占位行
				// [2026-09-28 记账漏洞修复] 原"不记账"= trades.db 整笔丢失(09-28 GRT 07:47 等实测):
				// 本地记录已删, 注释说"下一轮SyncFromOKX再补记"但届时无对象可补 —— 必须先留行。
				logInfo("executor", "[平仓] %s 仓位已不存在但查不到成交记录，删除本地记录（盈亏以OKX账单为准，写PENDING占位行）", symbol)
				if e.onCloseLog != nil {
					e.closeLogAsync(fmt.Sprintf("[平仓] %s %s 成交价待核对 原因=OCO/强平", symbol, pos.Side))
				}
				e.recordPending(pos, "OCO/强平(51023,成交价未知)")
				e.mu.Lock()
				e.retirePos(symbol)
				e.setCooldownLocked(symbol, 15*time.Minute)
				e.mu.Unlock()
				if e.onCloseSync != nil {
					go e.onCloseSync()
				}
				return nil
			}
			// 计算盈亏
			var pnl float64
			if pos.Side == "buy" {
				pnl = (exitPrice/pos.EntryPrice - 1) - e.fee*2
			} else {
				pnl = (1 - exitPrice/pos.EntryPrice) - e.fee*2
			}
			logInfo("executor", "[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=OCO/强平(51023)",
				symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100)
			// 推送平仓日志到前端
			closeMsg := fmt.Sprintf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=OCO/强平",
				symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100)
			if e.onCloseLog != nil {
				e.closeLogAsync(closeMsg)
			}
			// 写入交易记录
			e.recordTrade(pos, exitPrice, pnl, "OCO/强平(51023)", withExitTs(exitTs))
			e.setCooldownByPnl(symbol, pnl, pos.Side)
			e.mu.Lock()
			e.retirePos(symbol)
			e.setBlacklistLocked(symbol, 30*time.Minute)
			e.mu.Unlock()
			if e.onCloseSync != nil {
				go e.onCloseSync()
			}
			return nil
		}
		// 51115: 有挂起的平仓单，先取消再重试
		if strings.Contains(err.Error(), "51115") {
			// [2026-09-25 1-1] 撤单逻辑统一收敛到 cancelOrdersForClose。
			//   原先这里只查 OKX(GetPendingOrders/GetPendingProtectAlgos), 查询失败就静默漏撤;
			//   而"用本地 pos.AlgoID 直接撤"原先靠平仓前的预防性撤单覆盖 —— 那段已删除,
			//   必须在这里补回来, 否则查询超时时 51115 会一直挡住、平不掉。
			logWarn("executor", "[平仓] %s 有挂起平仓单(51115)，撤单后重试", symbol)
			e.cancelOrdersForClose(symbol, pos)
			time.Sleep(2 * time.Second)
			// 重试平仓
			if err2 := e.client.ClosePosition(symbol, "isolated", ""); err2 != nil {
				logError("executor", "[平仓] 重试失败 %s: %v", symbol, err2)
				// 核对 OKX 上仓位是否其实已经没了（被OCO/强平吃掉），
				// 否则本地会一直留着一条永远平不掉的记录，每5分钟重试一次。
				if okxPos, pErr := e.client.GetPositions("SWAP"); pErr == nil {
					stillOpen := false
					for _, p := range okxPos {
						if p.Symbol == symbol && p.Size != 0 {
							stillOpen = true
							break
						}
					}
					if !stillOpen {
						logInfo("executor", "[平仓] %s OKX已无此仓位，删除本地记录（盈亏以OKX账单为准）", symbol)
						e.recordGhostCloseUnlocked(pos, reason)
						e.mu.Lock()
						e.retirePos(symbol)
						// [P0-B2] setCooldownLocked 取 max: recordGhostClose 内部已按盈亏写了 15min/24h
						// 连亏冷却, 这里的 5min 只能延长不能覆盖(MAGIC 事故: 止损平 9 分钟重开再挨刀)。
						e.setCooldownLocked(symbol, 5*time.Minute)
						e.mu.Unlock()
						if e.onCloseSync != nil {
							go e.onCloseSync()
						}
						return nil
					}
				}
				e.mu.Lock()
				// [P1-①] 重试仍失败且仓位还在: 清掉 pos.AlgoID 残留, 交看门狗接管。
				// 残留非空会让 nakedSuspects 永久跳过该仓(以为已有保护), 裸奔无人管。
				if pCur, okCur := e.positions[symbol]; okCur {
					pCur.AlgoID = ""
				}
				e.setCooldownLocked(symbol, 5*time.Minute)
				e.mu.Unlock()
				return err2
			}
		} else {
			// 网络超时(context deadline exceeded)/unexpected EOF/其他错误：
			// 请求超时 ≠ OKX 没执行。close-position 幂等性差，OKX 可能已平只是响应没回来。
			// 必须对账：查 OKX 真实仓位，已平就删本地记录，否则本地会一直留着幽灵仓位，
			// 导致余额不对、反复重试平一个不存在的仓。51023/51115 分支都有对账，唯独这条漏了。
			// 2026-08-02 15:00 后 OKX 大面积超时，APLD/LQTY/EWZ/NG 平仓请求超时但 OKX 可能已成交。
			logError("executor", "[平仓] %s 平仓请求失败(%v)，对账OKX真实仓位", symbol, err)
			if okxPos, pErr := e.client.GetPositions("SWAP"); pErr == nil {
				stillOpen := false
				for _, p := range okxPos {
					if p.Symbol == symbol && p.Size != 0 {
						stillOpen = true
						break
					}
				}
				if !stillOpen {
					// OKX已无此仓位 → 平仓其实成功了（请求超时但OKX已执行）
					logWarn("executor", "[平仓] %s 对账确认OKX已平仓（请求超时但已成交），删除本地记录", symbol)
					// 查fills获取真实成交价记账（对齐51023分支）
					time.Sleep(1 * time.Second)
					// [吞错清理] fills查询失败此前静默(平仓价退0), 补上下文(symbol/操作名)
					fills, fillsErr := e.client.GetFills(symbol, 100) // [2026-10-11] 默认10条窗太小,活跃币真实成交会被挤出
					if fillsErr != nil {
						logWarn("executor", "[平仓] %s 查fills(51023对账平仓价)失败: %v", symbol, fillsErr)
					}
					exitPrice := 0.0
					exitTs := time.Time{}
					nowMs := time.Now().UnixMilli()
					if len(fills) > 0 {
						// [2026-10-11 P1] 复用锚定版挑单(方向过滤+入场成交锚定+±20%偏离过滤),
						//   替代旧裸60s时间窗内联循环(无方向/无入场下界→会把上一单或本单开仓成交
						//   当平仓价, 盈亏记反→连亏冷却失效, 10-11 MAGIC 事故同族)。
						if px, ts, ok := pickExitFromFills(fills, pos, nowMs); ok {
							exitPrice = px
							exitTs = time.UnixMilli(ts)
						}
					}
					if exitPrice > 0 && pos.EntryPrice > 0 { // [2026-10-11 P1] 入价未知不猜盈亏(防 px/0=+Inf 记成盈利清连亏)
						var pnl float64
						if pos.Side == "buy" {
							pnl = (exitPrice/pos.EntryPrice - 1) - e.fee*2
						} else {
							pnl = (1 - exitPrice/pos.EntryPrice) - e.fee*2
						}
						logInfo("executor", "[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s(请求超时已成交)",
							symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason)
						if e.onCloseLog != nil {
							e.closeLogAsync(fmt.Sprintf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s",
								symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason))
						}
						e.recordTrade(pos, exitPrice, pnl, reason+"(超时已成交)", withExitTs(exitTs))
						e.setCooldownByPnl(symbol, pnl, pos.Side)
					} else {
						// 没有真实成交价就不编造盈亏（对齐正常平仓路径exitPrice<=0的处理）
						// [2026-09-28 记账漏洞修复] 但不能零写库: 写 PENDING_RECONCILE 占位行。
						logInfo("executor", "[平仓] %s %s 已平仓但成交价或入价未知(锚定挑单失败/入价缺失) 原因=%s 盈亏以OKX账单为准, 写PENDING占位行",
							symbol, pos.Side, reason)
						if e.onCloseLog != nil {
							e.closeLogAsync(fmt.Sprintf("[平仓] %s %s 成交价待核对 原因=%s", symbol, pos.Side, reason))
						}
						e.recordPending(pos, reason+"(超时已成交,成交价未知)")
						e.mu.Lock()
						e.setCooldownLocked(symbol, 5*time.Minute)
						e.mu.Unlock()
					}
					e.mu.Lock()
					e.retirePos(symbol)
					e.mu.Unlock()
					if e.onCloseSync != nil {
						go e.onCloseSync()
					}
					return nil
				}
			}
			// 对账失败(也超时)或OKX仍有仓位 → 保持本地记录，设冷却等重试。
			// 对账失败时靠 SyncFromOKX 兜底清理幽灵持仓（它已有删除OKX已无但本地有的逻辑）。
			logWarn("executor", "[平仓] %s 对账未确认已平，保持本地记录等重试: %v", symbol, err)
			e.mu.Lock()
			e.setCooldownLocked(symbol, 5*time.Minute)
			e.mu.Unlock()
			return err
		}
	}
	// 【修复2026-08-15】平仓成功后最终兜底撤OCO(消除孤儿algo单)。
	// 背景(MMT-USDT-SWAP实测): 平仓触发时OCO异步goroutine尚未回填pos.AlgoID(为空)→
	// 上方995行if pos.AlgoID!=""跳过; 兜底GetPendingAlgos此时OCO还没上OKX也查不到→跳过。
	// OCO在平仓完成后(15:08:13)才上链, 但平仓路径再无代码撤它→孤儿单永久残留OKX,
	// 用户APP里看到"OCO保护单一直在"。每轮SyncFromOKX不含启动清理段, 不重启永不清。
	// 修法: 删本地持仓后, 无条件扫一遍OKX撤该币所有pending OCO(此时OCO已上链可查)。
	// 第一层(平仓前pos.AlgoID就绪) + 本层(平仓后兜底)双保险, 覆盖所有race时序。
	// [P1-⑦] 保护单(OCO/条件单)不是 reduceOnly: 仓位平掉后残留的保护单再触发 =
	// net 模式反向开仓。撤单 + 60s×12 延迟撤单收敛为 cleanupLeftoverProtectOrders,
	// settleFilledClose / closePositionSplit 尾部共用同一模式(单测无法打网络, 逻辑已抽纯函数)。
	e.cleanupLeftoverProtectOrders(symbol, pos.AlgoID)

	// 平仓成功，删除本地记录
	e.mu.Lock()
	e.retirePos(symbol)
	// 加黑名单30分钟：防止刚平完立刻被新信号反手重开同一币
	// 【修复2026-08-12】实测KAITO平完(OCO/强平-4u)后立刻反手再开→二次亏损。
	// 平完应冷却，不让同一币马上回来(尤其亏损单)。30分钟足够OKX完成清算。
	e.setBlacklistLocked(symbol, 30*time.Minute)
	e.mu.Unlock()

	// 通知engine同步余额
	if e.onCloseSync != nil {
		go e.onCloseSync()
	}

	// 查fills获取成交价（只取最近60秒内的成交）
	time.Sleep(1 * time.Second)
	// [吞错清理] fills查询失败此前静默(平仓价退0), 补上下文(symbol/操作名)
	fills, fillsErr := e.client.GetFills(symbol, 100)
	if fillsErr != nil {
		logWarn("executor", "[平仓] %s 查fills(平仓成交价记账)失败: %v", symbol, fillsErr)
	}
	exitPrice := 0.0
	exitTs := time.Time{}
	now := time.Now().UnixMilli()
	// [2026-10-21 必修②] 统一挑价: 入场锚定版 selectExitForSettle(与 settleFilledClose/对账同口径),
	//   替代旧"60s窗口内第一笔反向成交"内联循环(无入场下界, 会把上一单平仓成交/本单分段成交的
	//   非同笔当出价 → 与 pickExitFromFills 出价不一致 → 指纹失配双行记账)。
	if len(fills) > 0 {
		if px, ts, ok := selectExitForSettle(fills, pos, now); ok {
			exitPrice = px
			exitTs = ts
		}
	}

	// 拿不到真实成交价时绝不能拿 EntryPrice 顶替：
	// 那会产出 入==出、盈亏≈-手续费 的假记录并写进 trades.db，
	// 实测污染了 240/627 条平仓记录，让所有盈亏统计失真。
	// [2026-08-19 修复P2-2] 60s 窗口拿不到时先用 reconcileByFills 兜底（24h窗口+
	// 方向过滤），仍拿不到才放弃记账。旧逻辑直接放弃 → 大量平仓盈亏永久不入库
	// （当天CRO看门狗平仓、KAITO平仓均"成交价待核对不记账"）。
	if exitPrice <= 0 {
		exitPrice, exitTs, _ = e.reconcileByFillsTS(pos)
	}
	// [2026-11-21 P0] fills 落库延迟兜底: 实测平仓后 1-2 秒查 fills 常为空(11-21 三笔
	// AT/DATA/SAPIEN 共 +9.17U 因此写成 PENDING_RECONCILE, 当日统计少算 28%)。
	// positions-history 是交易所真账, 按 openAvgPx≈EntryPrice 锚定本仓, 不依赖 exit_time。
	if exitPrice <= 0 {
		if px, ts, ok := e.reconcileByPosHistory(pos); ok {
			exitPrice, exitTs = px, ts
			logInfo("executor", "[平仓] %s 成交价由 positions-history 补全 %.8g (fills 未落库)", symbol, px)
		}
	}
	if exitPrice <= 0 {
		logInfo("executor", "[平仓] %s %s 已平仓但成交价未知(fills+reconcile均无记录) 原因=%s 写入待对账记录",
			symbol, pos.Side, reason)
		if e.onCloseLog != nil {
			e.closeLogAsync(fmt.Sprintf("[平仓] %s %s 成交价待核对 原因=%s", symbol, pos.Side, reason))
		}
		// [2026-08-29 F-05 Fix] 拿不到真实成交价时不放弃记账，写 PENDING_RECONCILE 临时记录
		// 避免 trades.db 大面积缺失平仓记录导致盈亏统计失真；SyncFromOKX/看门狗后续用真实成交价补全
		// [2026-09-28] 统一走 recordPending: 带 fills 反推的 entry_time + 指纹去重。
		e.recordPending(pos, reason)
		e.mu.Lock()
		e.setCooldownLocked(symbol, 5*time.Minute)
		e.mu.Unlock()
		return nil
	}

	// 计算盈亏
	var pnl float64
	if pos.Side == "buy" {
		pnl = (exitPrice/pos.EntryPrice - 1) - e.fee*2
	} else {
		pnl = (1 - exitPrice/pos.EntryPrice) - e.fee*2
	}

	log.Printf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s",
		symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason)

	// 推送平仓日志到前端（红圈显示）
	closeMsg := fmt.Sprintf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s",
		symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason)
	if e.onCloseLog != nil {
		e.closeLogAsync(closeMsg)
	}

	// 写入交易记录
	e.recordTrade(pos, exitPrice, pnl, reason, withExitTs(exitTs))
	e.setCooldownByPnl(symbol, pnl, pos.Side)

	return nil
}

// marketCloseFallback 市价平仓兜底：先复位 Closing 再调 ClosePosition。
// [2026-08-19 修复P0-1] ClosePositionLimit 全程持有 Closing=true，直接调
// ClosePosition 会被其入口的 Closing 防重入检查拒掉（返回"已在平仓中"，
// 且错误被 go 调用丢弃、日志不可见）→ 三个市价兜底全部是死代码
// （8/13 O-USDT 循环11次、8/19 CRO 14:10起35分钟+实证，仓位8小时平不掉）。
// 复位后由 ClosePosition 自己重新置位 Closing 接管防重入，无保护窗口。
//
// [2026-08-27 修复] 51108 死循环：ClosePosition 遇 51108 转 ClosePositionLimit，
// ClosePositionLimit 限价不成交又调 marketCloseFallback → ClosePosition → 又 51108...
// 修复：51108 时不再调 ClosePosition，而是拆单平仓（分多笔小单，每笔在限额内）。
func (e *Executor) marketCloseFallback(symbol, reason string) error {
	e.mu.Lock()
	if p, ok := e.positions[symbol]; ok {
		p.Closing = false
	}
	e.mu.Unlock()
	return e.ClosePosition(symbol, reason)
}

// closePositionSplit 拆单平仓：51108 仓位超限时分多笔小单逐笔平，每笔在限额内。
// 修复：ClosePosition不支持指定张数，改用 PlaceOrderReduceOnly 限价平仓。
func (e *Executor) closePositionSplit(symbol, reason string) error {
	e.mu.Lock()
	pos, ok := e.positions[symbol]
	if !ok {
		e.mu.Unlock()
		return fmt.Errorf("无持仓: %s", symbol)
	}
	e.mu.Unlock()

	const perBatch = 1000.0
	sz := pos.Size
	if sz <= perBatch {
		// [2026-09-12 P1修复] 原实现回调 e.ClosePosition, 而 ClosePosition 遇到 51108
		// (单次平仓超限) 又会回到本函数 -> 小仓位下无栈终止递归(进程崩溃)。
		// 小仓位本就无需拆单: 返回错误由上层(看门狗/盈利保护)下一轮重试, 服务端OCO仍在保护。
		logInfo("executor", "[平仓-拆单] %s 仓位%.0f张未超单批上限%.0f, 无需拆单(原逻辑会递归回调ClosePosition导致栈溢出)", symbol, sz, perBatch)
		return fmt.Errorf("仓位%.0f张无需拆单(<=%.0f)", sz, perBatch)
	}

	batches := int(sz / perBatch)
	if sz > float64(batches)*perBatch {
		batches++
	}
	side := "sell"
	if pos.Side == "sell" {
		side = "buy"
	}
	logInfo("executor", "[平仓-拆单] %s 仓位%d张分%d批限价平仓(side=%s)", symbol, int(sz), batches, side)

	// 获取当前价用于限价
	px, pxErr := e.client.GetTickerPrice(symbol)
	if pxErr != nil {
		// [吞错清理] 取价失败此前静默, 补上下文(symbol/操作名), 回退逻辑不变
		logWarn("executor", "[平仓-拆单] %s GetTickerPrice取限价失败: %v, 回退入场价", symbol, pxErr)
	}
	if px <= 0 {
		px = pos.EntryPrice
	}
	// 限价设±0.5%确保成交（做空平→低于入场价，做多平→高于入场价）
	if side == "sell" {
		px = px * 0.995
	} else {
		px = px * 1.005
	}
	pxStr := formatPriceTickSz(px, e.tickSzOf(symbol))

	for i := 0; i < batches; i++ {
		batchSz := perBatch
		if i == batches-1 {
			batchSz = sz - float64(i)*perBatch
		}
		szStr := formatSize(batchSz, e.lotSzOf(symbol))
		if _, err := e.client.PlaceOrderReduceOnly(symbol, side, "limit", szStr, pxStr); err != nil {
			logError("executor", "[平仓-拆单] %s 第%d批失败: %v", symbol, i+1, err)
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
	// [P1-⑦] 拆单平仓同样原来没有残留单清理。但这里不能照搬 cancelOrdersForClose:
	// 它的第③路(GetPendingOrders 全撤)会把刚挂出的 reduce-only 限价平仓单自己撤掉,
	// 而此刻仓位还没平完 —— 立即撤保护单还会造出"撤了保护 but 还没平掉"的裸奔窗口
	// (2026-09-25 修复明令禁止)。改用延迟撤单变体: 等本地记录消失(=限价平仓完成)后再撤
	// 无 reduceOnly 的保护单, 防其平仓后触发反向开仓; 60s 窗口没等到即放弃, 重启清理段兜底。
	go e.delayedCancelLeftoverProtectWaitGone(symbol)
	// [P2-17] 成交确认: 拆单限价可能被跳空穿过不成交, 返回nil="已平"会让调用方不再重试。
	// 3s后按反向成交累加确认, 不满即返回err让上层(看门狗/超时)继续兜底。
	time.Sleep(3 * time.Second)
	if fills, ferr := e.client.GetFills(symbol, 100); ferr == nil {
		sum := 0.0
		nowMs := time.Now().UnixMilli()
		for _, f := range fills {
			if f.Symbol == symbol && f.Side != pos.Side && nowMs-f.Timestamp < 300000 {
				sum += f.Size
			}
		}
		if sum+pos.Size*0.01 < pos.Size {
			logWarn("executor", "[平仓-拆单] %s 成交确认 %.4f < %.4f, 返回未完成让上层兜底", symbol, sum, pos.Size)
			return fmt.Errorf("拆单平仓未完全成交: %s %.4f/%.4f", symbol, sum, pos.Size)
		}
	}
	// [P2-② 拆单收尾] 成功原来只 return nil: 本地记录不删、不记账、不冷却 → 记录幽灵滞留、
	// 同币立即重开、trades.db 整笔丢失。改走 settleFilledClose 收尾(查fills记账 + 删本地记录
	// + 按盈亏冷却/连亏 + 残留单清理), 与限价平仓成功路径同款。
	// 不回调 ClosePosition: 它遇 51108 又会转回本函数 = 无栈终止递归(见上方 2871 注释)。
	return e.settleFilledClose(symbol, reason)
}

// sumFillsContracts 按张数累加"本平仓单"的成交: 优先按 ordID 精确匹配(同 ordID 的
// 成交行必然都是本单, 不设时间窗), 拿不到 ordID 才退回 方向+15秒时间窗 旧口径。
// [P1-④] "平完没有"是张数问题不是笔数问题 —— 部分成交必须继续平剩余, 不得删记录。
func sumFillsContracts(fills []okx.Fill, ordID, symbol, side string, nowMs int64) float64 {
	var sum float64
	for _, f := range fills {
		if f.Symbol != symbol {
			continue
		}
		if ordID != "" {
			if f.OrderID == ordID {
				sum += f.Size
			}
			continue
		}
		if f.Side == side && nowMs-f.Timestamp < 15000 && f.Price > 0 {
			sum += f.Size
		}
	}
	return sum
}

// ClosePositionLimit 超时平仓专用: 先尝试限价maker平仓(吃0.02%费率, 比市价taker0.05%省),
// 若15秒内未成交则撤单转市价兜底(ClosePosition自带完整销账)。
// 其他平仓路径(盈利回撤/移动止损/SL触发)仍走 ClosePosition(市价, 保证止损速度), 本函数只服务超时分支。
//
// 严谨性: 限价成交后走 settleFilledClose 销账(查fills记账), 不重复下市价单; 未成交才转 ClosePosition。
// 不改动 ClosePosition 任何逻辑, 避免其他路径行为分叉。
func (e *Executor) ClosePositionLimit(symbol, reason string) error {
	// [2026-10-26 纯影子·占床] 影子仓超时: 直接按现价结算(不做 maker/taker 两段, 影子无真实撮合)
	e.mu.RLock()
	sp := e.positions[symbol]
	e.mu.RUnlock()
	if sp != nil && sp.Shadow {
		px, err := e.client.GetTickerPrice(symbol)
		if err != nil || px <= 0 {
			return fmt.Errorf("影子超时平仓取价失败 %s: %v", symbol, err)
		}
		e.shadowClose(sp, reason, px)
		return nil
	}
	// [2026-10-24 观察模式] 不主动平仓(超时平仓等分支同样短路)
	if observeOnly.Load() {
		logObserveClose(symbol, reason)
		return nil
	}
	e.mu.Lock()
	pos, ok := e.positions[symbol]
	if !ok {
		e.mu.Unlock()
		return fmt.Errorf("无持仓: %s", symbol)
	}
	if pos.Closing {
		e.mu.Unlock()
		return fmt.Errorf("已在平仓中: %s", symbol)
	}
	pos.Closing = true
	e.mu.Unlock()
	// [2026-11-20] 同上: 平仓发起即登记"刚平仓"（限价平仓路径同样会删本地仓→同步滞后快照可重建）。
	e.noteCloseIntent(symbol)
	defer func() {
		e.mu.Lock()
		if p, ok := e.positions[symbol]; ok && p == pos {
			p.Closing = false
		}
		e.mu.Unlock()
	}()

	// 1. 取消OCO单与挂单(避免限价平仓单与残留挂单冲突, 同 ClosePosition 逻辑)
	// [P1-⑦] 改调 cancelOrdersForClose: 原手写循环 `algos, _ :=` 把查询错误整个吞掉,
	// 查询失败 = 保护单/挂单没撤干净就挂平仓单, 处处被挡; 统一入口含本地 AlgoID 直撤、
	// 半份列表 fail-closed 与逐条错误日志。
	e.cancelOrdersForClose(symbol, pos)
	// [P1-A 看门狗失明修复] 保护已撤 → 立即清 AlgoID(+NeedsStopGuard) 交看门狗接管:
	// 旧实现撤了保护却留着 p.AlgoID, 而本函数任何平仓失败分支(取价失败/限价挂单失败/
	// 15秒未成交转市价又失败)都不清理 → nakedSuspects 因 AlgoID!='' 跳过 = 看门狗对
	// "零保护的仓"失明(3623 行), 裸奔到超时才被发现。清掉 AlgoID 后:
	//   - 平仓成功: 记录由 settleFilledClose/ClosePosition 删除, 无残留;
	//   - 平仓失败: Closing 复位后 nakedSuspects 立即可见(NeedsStopGuard=5s 加急),
	//     看门狗下一轮强平兜底 —— 任何失败分支都绝不再留"假保护"状态。
	e.UpdatePositionField(symbol, func(p *Position) {
		if p == pos {
			p.AlgoID = ""
			p.NeedsStopGuard = true
		}
	})

	// 2. 取当前价, 挂限价maker平仓单(平仓方向与持仓相反)
	// [2026-08-19 修复P0-2] 用 PlaceOrderReduceOnly：net模式下普通限价平仓单占新保证金，
	// 满仓时51008永远挂不出(CRO 8/19实证)。reduceOnly平仓单不占新保证金。
	px, perr := e.client.GetTickerPrice(symbol)
	if perr != nil || px <= 0 {
		logError("executor", "[平仓-限价] %s 取价失败(%v), 转市价兜底", symbol, perr)
		return e.marketCloseFallback(symbol, reason)
	}
	closeSide := "sell"
	if pos.Side == "sell" {
		closeSide = "buy"
	}
	szStr := formatSize(pos.Size, e.lotSzOf(symbol))
	pxStr := formatPriceTickSz(px, e.tickSzOf(symbol))
	ordRes, oerr := e.client.PlaceOrderReduceOnly(symbol, closeSide, "limit", szStr, pxStr)
	if oerr != nil {
		logError("executor", "[平仓-限价] %s 限价挂单失败(%v), 转市价兜底", symbol, oerr)
		return e.marketCloseFallback(symbol, reason)
	}
	limitOrdID := ""
	if ordRes != nil {
		limitOrdID = ordRes.OrderID
	}
	logInfo("executor", "[平仓-限价] %s %s 限价挂单 px=%s 尝试maker平仓(省手续费)", symbol, pos.Side, pxStr)

	// 3. 等15秒查成交(限价单需时间撮合, 开仓限价单实测最多80秒, 平仓流动性更好通常数秒)
	time.Sleep(15 * time.Second)
	// [吞错清理] fills查询失败此前静默(按未成交处理), 补上下文(symbol/操作名)
	fills, fillsErr := e.client.GetFills(symbol, 100)
	if fillsErr != nil {
		logWarn("executor", "[平仓-限价] %s 查fills(确认限价成交)失败: %v", symbol, fillsErr)
	}
	now := time.Now().UnixMilli()
	// [P1-④] 判"是否平完"必须按张数累加对照 pos.Size, 不能"任意一笔成交即判 filled":
	// 原实现一笔小成交就 settleFilledClose 删记录, 没平掉的剩余仓位变成无记录裸仓。
	filledSz := sumFillsContracts(fills, limitOrdID, symbol, closeSide, now)
	if filledSz >= pos.Size-1e-9 {
		logInfo("executor", "[平仓-限价] %s %s 限价成交 %.4g/%.4g张, 销账", symbol, pos.Side, filledSz, pos.Size)
		return e.settleFilledClose(symbol, reason)
	}
	if filledSz > 0 {
		// 部分成交: 不删记录不销账, 撤掉剩余限价单后转市价平掉剩余仓位,
		// 由 ClosePosition 完整销账(记录在真正平完后才删除)。
		logWarn("executor", "[平仓-限价] %s 仅部分成交 %.4g/%.4g张, 撤余单转市价平剩余(不删记录)", symbol, filledSz, pos.Size)
		if limitOrdID != "" {
			if _, cerr := e.client.CancelOrder(symbol, limitOrdID); cerr != nil {
				logWarn("executor", "[平仓-限价] %s 撤剩余限价单失败 ordId=%s: %v(市价平仓遇51115会再撤)", symbol, limitOrdID, cerr)
			}
		}
		return e.marketCloseFallback(symbol, reason)
	}

	// 4. 未成交: 撤限价单转市价兜底(市价单保证平仓成功, 自带完整销账)
	if orders, err := e.client.GetPendingOrders(symbol); err != nil {
		// [吞错清理] 查pending挂单失败此前静默跳过, 补上下文(symbol/操作名), 逻辑不变
		logWarn("executor", "[平仓-限价] 转市价前查pending挂单失败 %s: %v(本轮跳过)", symbol, err)
	} else {
		for _, ord := range orders {
			if ordId, ok := ord["ordId"]; ok {
				if id, ok := ordId.(string); ok && id != "" {
					// [吞错清理] 撤单返回值此前被整体丢弃(连错误都没有), 补错误日志(symbol/ordId)
					if _, cerr := e.client.CancelOrder(symbol, id); cerr != nil {
						logWarn("executor", "[平仓-限价] 转市价前撤限价单失败 %s ordId=%s: %v", symbol, id, cerr)
					}
				}
			}
		}
	}
	logInfo("executor", "[平仓-限价] %s %s 15秒未成交, 转市价兜底", symbol, pos.Side)
	return e.marketCloseFallback(symbol, reason)
}

// settleFilledClose 限价平仓成交后的销账: 查fills取真实成交价记账, 不重复下市价单。
// 与 ClosePosition 成功路径的记账逻辑一致(盈亏公式/fee/冷却/同步), 但避免调用 ClosePosition 导致二次市价平仓。
func (e *Executor) settleFilledClose(symbol, reason string) error {
	e.mu.Lock()
	pos, ok := e.positions[symbol]
	if !ok {
		e.mu.Unlock()
		return nil
	}
	e.mu.Unlock()

	time.Sleep(1 * time.Second)
	// [吞错清理] fills查询失败此前静默(平仓价退0), 补上下文(symbol/操作名)
	fills, fillsErr := e.client.GetFills(symbol, 100)
	if fillsErr != nil {
		logWarn("executor", "[平仓] %s 查fills(settleFilledClose平仓价)失败: %v", symbol, fillsErr)
	}
	exitPrice := 0.0
	exitTs := time.Time{}
	now := time.Now().UnixMilli()
	// [2026-10-21 必修②] 与 ClosePosition 同口径: 统一 selectExitForSettle(入场锚定版)。
	//   旧"60s窗口第一笔反向成交"与 pickExitFromFills 两条挑价规则会在部分/多段成交时
	//   挑出不同出价 → 同一平仓指纹失配 → trades.db 双行。
	if len(fills) > 0 {
		if px, ts, ok := selectExitForSettle(fills, pos, now); ok {
			exitPrice = px
			exitTs = ts
		}
	}
	if exitPrice <= 0 {
		// [2026-09-28 记账漏洞修复] "删记录不记账"= trades.db 整笔丢失:
		// 改为写 PENDING_RECONCILE 占位行(笔数不丢, 统计仍按 exit_price>0 排除)。
		logInfo("executor", "[平仓-限价] %s %s 已成交但成交价未知(fills无60秒内记录), 删记录并写PENDING占位行", symbol, pos.Side)
		e.recordPending(pos, reason+"(限价已成交,成交价未知)")
		e.mu.Lock()
		e.retirePos(symbol)
		e.mu.Unlock()
		// [P1-⑦] 限价平仓不走 ClosePosition, 原来没有任何残留单清理: 无 reduceOnly 的
		// 保护单(OCO/条件单)平仓后再触发 = net 模式反向开仓。尾部补 cancelOrdersForClose
		// + 60s×12 延迟撤单(参照 ClosePosition 现成模式)。
		e.cancelOrdersForClose(symbol, pos)
		go e.delayedCancelLeftoverProtect(symbol)
		if e.onCloseSync != nil {
			go e.onCloseSync()
		}
		return nil
	}
	var pnl float64
	if pos.Side == "buy" {
		pnl = (exitPrice/pos.EntryPrice - 1) - e.fee*2
	} else {
		pnl = (1 - exitPrice/pos.EntryPrice) - e.fee*2
	}
	log.Printf("[平仓-限价] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s",
		symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason)
	if e.onCloseLog != nil {
		e.closeLogAsync(fmt.Sprintf("[平仓-限价] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s",
			symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason))
	}
	e.recordTrade(pos, exitPrice, pnl, reason, withExitTs(exitTs))
	e.setCooldownByPnl(symbol, pnl, pos.Side)
	e.mu.Lock()
	e.retirePos(symbol)
	e.mu.Unlock()
	// [P1-⑦] 同上: 尾部补 cancelOrdersForClose + 60s×12 延迟撤单
	e.cancelOrdersForClose(symbol, pos)
	go e.delayedCancelLeftoverProtect(symbol)
	if e.onCloseSync != nil {
		go e.onCloseSync()
	}
	return nil
}

// setCooldownByPnl 按盈亏设开仓冷却：盈利 3 分钟（=1根5m），亏损 15 分钟。
//
// 必须在「每一条」平仓路径末尾调用。旧代码只在正常平仓路径设冷却，
// 51023（OCO/强平已成交）那条路径只 delete 持仓不设冷却 ——
// 实测 BEAT 19:20:46 止损平掉，19:20:54 隔 8 秒就反手又开一笔，
// 30 秒后信号反转再亏一次，两笔合计 -$2.26。
// setCooldownByPnl 按盈亏设开仓冷却: 盈利 3 分钟(=1根5m), 亏损 15 分钟(多单 4h), 并计逐币连亏。
// ★ [2026-09-22 逐币连亏冷却] 同一币连续亏损 N 笔 -> 该币单独冷却 CD 小时。
//
//	依据: exp192 独立段验证(前70%挑参->后30%验证, 两段同向):
//	  全期权益 91.79->229.34, 最大回撤 79.4%->58.4%, 成交仅 -1.5%, PF 1.28->1.34
//	机制: 连亏=该币当前状态不适合本模型 -> 避开它, 其余 418 币照常交易(非全局停机)
//	参数: LOSS_STREAK_N(默认2, 0=关闭) / LOSS_STREAK_CD_H(默认24小时)
func (e *Executor) setCooldownByPnl(symbol string, pnl float64, side string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.setCooldownByPnlLocked(symbol, pnl, side)
}

// reentryCooldownMin [2026-10-28] 平仓后同币重开冷却 —— 与回测口径对齐。
//
//	回测器(bt_live_1026 / bt_mom_1028b): 出场后 free_after[ci] = 出场根 + GAP(6根5m)
//	= **30 分钟, 不分盈亏**。
//	引擎旧实现: 盈利 3 分钟(=1根) / 亏损(空) 15 分钟 —— 比回测宽 10 倍 / 2 倍。
//
//	后果(实盘实证 2026-10-27~28): TRAIL 让盈利平仓变多, 每笔只锁 3 分钟 ->
//	同一币反复开仓(DOOD 一天 7 次 / APR 6 次), 每笔多付一次往返费,
//	且第 6 次 APR 撞上反向暴走 -12.52%, 把前 5 次 +7.04% 全吐回。
//	实盘单量结构因此系统性偏离回测 = 回测成绩不可复现的第二大原因(第一是 tick 级 TRAIL)。
//
//	现改 30 分钟(env 可覆盖, 便于将来回测验证新值后再调):
//
//	WIN_REENTRY_CD_MIN       盈利平仓(默认 30 分钟)
//	LOSS_REENTRY_CD_MIN      亏损平仓·空单(默认 30 分钟)
//	LONG_REENTRY_CD_H        亏损平仓·多单(默认 4 小时; 10-22 回测: 多单 30分-2h 重开胜率仅 6%)
func reentryCooldownMin(pnl float64, side string) time.Duration {
	if pnl >= 0 {
		return time.Duration(envFloat("WIN_REENTRY_CD_MIN", 30) * float64(time.Minute))
	}
	if side == "buy" {
		return time.Duration(envFloat("LONG_REENTRY_CD_H", 4) * float64(time.Hour))
	}
	return time.Duration(envFloat("LOSS_REENTRY_CD_MIN", 30) * float64(time.Minute))
}

// setCooldownByPnlLocked 同 setCooldownByPnl, 但调用方必须已持有 e.mu。
// [10-09] 给 SyncFromOKX 补记路径专用: 原来为防死锁整段跳过冷却/连亏计数 ->
//
//	OKX端止损(OCO触发)平仓后 无冷却无连亏计数, MAGIC 22:32亏平 22:41 就重开再挨一刀(-15U/h)。
//	连亏冷却对止损路径失效 = 最常见的亏损路径全裸奔, 必须补记。
func (e *Executor) setCooldownByPnlLocked(symbol string, pnl float64, side string) {
	// [2026-11-22 残单弃单中性] 执行弃单不是策略亏损: 连亏计数不动(既不++也不清零),
	// 单币当日亏损闸/滚动战绩不累计; 冷却统一 30 分钟(与盈利平仓同档)防自转。
	// 记账(recentCloses 防幽灵仓/风险状态落盘)照常 —— 幽灵仓防线不能少。
	if e.discardCdOnce != nil && e.discardCdOnce[symbol] {
		cd := time.Duration(envFloat("WIN_REENTRY_CD_MIN", 30) * float64(time.Minute))
		e.setCooldownLocked(symbol, cd)
		e.recentClosesMu.Lock()
		e.recentCloses[symbol] = time.Now().Unix()
		e.recentClosesMu.Unlock()
		e.saveRiskStateLocked()
		logInfo("executor", "[残单弃单] %s 冷却%.0f分钟, 连亏计数不动(执行弃单中性)", symbol, cd.Minutes())
		return
	}
	cooldown := reentryCooldownMin(pnl, side)
	if e.lossStreak == nil { // 防御: 不经 NewExecutor 构造的实例(含单测)也安全
		e.lossStreak = make(map[string]int)
	}
	if pnl < 0 {
		e.lossStreak[symbol]++
		n := int(envFloat("LOSS_STREAK_N", 2))
		if n > 0 && e.lossStreak[symbol] >= n {
			cdH := envFloat("LOSS_STREAK_CD_H", 24) // [10-23 canonical 复测] 默认回 24h: C方案(0.27/0.72-0.80) 24h +1603.2% vs 关冷却 +1717.2% vs 6h(旧口径)+566.4%;
			//   6h 只买到"多28%利润"却把最长连亏从9拉到11笔(宽止损下单笔-4.8%), 24h 是能睡着的档
			cooldown = time.Duration(cdH * float64(time.Hour))
			e.lossStreak[symbol] = 0
			logWarn("executor", "[连亏冷却] %s 连亏 %d 笔 -> 该币冷却 %.1f 小时", symbol, n, cdH)
		}
	} else {
		e.lossStreak[symbol] = 0 // 盈利: 连亏计数清零
	}
	e.setCooldownLocked(symbol, cooldown)

	// [动态空闸 2026-10-15] 滚动战绩入环(纯内存, 无IO): 失败模式=刹车失灵退回现状, 不影响平仓主流程。
	e.noteRecentPnlLocked(pnl)
	// [10-22 招二形态闸] 单币当日累计亏损(只累负): longRegimeGate 的输入源。
	e.noteCoinDayLossLocked(symbol, pnl)
	// 记录平仓时间（防幽灵仓重新导入）
	e.recentClosesMu.Lock()
	e.recentCloses[symbol] = time.Now().Unix()
	e.recentClosesMu.Unlock()
	// [10-09] 状态落盘: 重启不清零连亏/冷却(MAGIC 22:58重启后连亏2笔记录蒸发又开仓)
	e.saveRiskStateLocked()
}

// ghostImportWindow 同步侧"刚平仓禁止反查重建"窗口。与旧内联 5 分钟同口径。
const ghostImportWindow = 5 * time.Minute

// noteCloseIntent 平仓【发起】即登记 recentCloses（防幽灵仓重导）。
//
// [2026-11-20 P1 幽灵仓事故] PROS 实盘：21:09:37 TRAIL 触发平仓 → 市价单成交、本地仓删除 →
// 21:09:38 SyncFromOKX 读到 OKX 的滞后持仓快照（仓已平、交易所列表未刷新）→ 走"新持仓导入"
// 分支把同一笔仓重建 555 张，并对它真挂了一笔 OCO（algoId 4116383203137028096），靠后续
// 两轮查无此仓才清掉，存活 67 秒。
//
// 根因是登记时机：旧实现只在 setCooldownByPnlLocked（平仓全流程结束后）写 recentCloses，
// 而"发市价单 → 等成交 → 撤 OCO → 打印平仓行 → 记账"是秒级链路，同步 goroutine 恰好能
// 插在这个窗口里，此时 recentCloses 还是空的 → 5 分钟过滤形同虚设。
//
// 修法：把登记前移到 Closing=true 的同一时刻（ClosePosition / ClosePositionLimit 两处入口）。
// 平仓失败**不清除**登记，理由：①失败时仓位仍在 e.positions，同步走"已有仓位"分支更新，
// 不受本过滤影响；②宁可在极端异常的 5 分钟里少重建一次，也绝不再造幽灵仓（已造成真实
// 虚假算法单）。与 setCooldownByPnlLocked 的重复写入是幂等覆盖。
func (e *Executor) noteCloseIntent(symbol string) {
	if e == nil || symbol == "" {
		return
	}
	e.recentClosesMu.Lock()
	if e.recentCloses == nil { // 防御: 不经 NewExecutor 构造的实例(含单测)也安全
		e.recentCloses = make(map[string]int64)
	}
	e.recentCloses[symbol] = time.Now().Unix()
	e.recentClosesMu.Unlock()
}

// ghostImportBlocked 该币是否处于"刚平仓"窗口 —— 同步侧见到 OKX 滞后仓位快照时禁止当新仓导入。
func (e *Executor) ghostImportBlocked(symbol string) bool {
	if e == nil || symbol == "" {
		return false
	}
	e.recentClosesMu.Lock()
	lastClose, hasClose := e.recentCloses[symbol]
	e.recentClosesMu.Unlock()
	return hasClose && time.Since(time.Unix(lastClose, 0)) < ghostImportWindow
}

// parseProtectAlgoIDs 消费 GetPendingAlgos 结果: 全部条目都要能取出 algoId,
// 任一条目取不到即整表按"半份列表"作废。纯函数便于单测。[P1-⑥]
func parseProtectAlgoIDs(all []map[string]interface{}) ([]string, bool) {
	ids := make([]string, 0, len(all))
	for _, a := range all {
		id, _ := a["algoId"].(string)
		if id == "" {
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

// pendingProtectAlgoRows 查该合约全部挂起保护单(oco + conditional)的【完整原始行】。
// ok=false 表示"查不全/半份列表"。认领(回填 AlgoID/复用)前必须拿整行做
// ValidProtectAlgo 四重校验, 只有 algoId 列表不够 —— 孤儿单只有一个 id 是认不出来的。
func (e *Executor) pendingProtectAlgoRows(symbol string) ([]map[string]interface{}, bool) {
	if e.client == nil {
		return nil, false
	}
	oco, err1 := e.client.GetPendingAlgos(symbol, "oco")
	cond, err2 := e.client.GetPendingAlgos(symbol, "conditional")
	if err1 != nil || err2 != nil {
		return nil, false
	}
	rows := append(append([]map[string]interface{}{}, oco...), cond...)
	if _, ok := parseProtectAlgoIDs(rows); !ok {
		return nil, false // [P1-⑥] 条目缺 algoId = 半份列表, fail-closed
	}
	return rows, true
}

// pendingProtectAlgoIDs 查该合约全部挂起保护单(oco + conditional), 返回 algoId 列表。
// ok=false 表示"查不全/半份列表"。[P1-⑥] GetPendingProtectAlgos 的合并层会把
// 单类查询失败掩盖成空/半份结果(err=nil): 防重场景消费方会把半份列表当"无单"双挂 OCO
// (两单都触发时第二单在 net 模式反向开仓), 清理场景会漏撤残留单且误报"已清干净"。
// 调用方一律 fail-closed: ok=false 就跳过本轮, 交重试链/看门狗兜底。
func (e *Executor) pendingProtectAlgoIDs(symbol string) ([]string, bool) {
	rows, ok := e.pendingProtectAlgoRows(symbol)
	if !ok {
		return nil, false
	}
	return parseProtectAlgoIDs(rows)
}

// cleanupLeftoverProtectOrders 平仓路径尾部的保护单清理(原 ClosePosition 现成模式):
// 同步撤本地 posAlgoID + OKX 残留保护单, 再起 60s×12 延迟撤单兜底"OCO 在平仓完成后
// 才上链"的 race(异步挂单 goroutine 被 API 拥塞延迟, 同步兜底查不到→孤儿单残留)。
// [P1-⑦] 保护单(OCO/条件单)不是 reduceOnly: 仓位平掉后残留的保护单再触发 =
// net 模式反向开仓。settleFilledClose / ClosePosition 尾部共用。
func (e *Executor) cleanupLeftoverProtectOrders(symbol, posAlgoID string) {
	if posAlgoID != "" {
		if err := e.client.CancelAlgos(posAlgoID, symbol); err != nil {
			logWarn("executor", "[平仓] 最终撤OCO重试 %s algoId=%s: %v", symbol, posAlgoID, err)
		} else {
			logWarn("executor", "[平仓] 最终撤OCO成功(持仓层) %s algoId=%s", symbol, posAlgoID)
		}
	}
	// 兜底: 查OKX该币所有pending OCO并撤(覆盖race中AlgoID为空但OCO已上链的情况)
	if ids, ok := e.pendingProtectAlgoIDs(symbol); !ok {
		// [P1-⑥] 半份列表 fail-closed: 不把不完整结果当已清理, 延迟撤单兜底
		logWarn("executor", "[平仓] 最终兜底查pending OCO失败/半份列表 %s: 本轮跳过(延迟重试兜底)", symbol)
	} else {
		for _, aid := range ids {
			if cerr := e.client.CancelAlgos(aid, symbol); cerr != nil {
				logError("executor", "[平仓] 最终兜底撤OCO失败 %s algoId=%s: %v", symbol, aid, cerr)
			} else {
				logWarn("executor", "[平仓] 最终兜底撤OCO成功 %s algoId=%s", symbol, aid)
			}
		}
	}
	go e.delayedCancelLeftoverProtect(symbol)
}

// delayedCancelLeftoverProtect 60s×12 延迟撤单(12次×5秒窗口), 只盯本 symbol 零风暴。
func (e *Executor) delayedCancelLeftoverProtect(symbol string) {
	e.delayedCancelLeftoverProtectEx(symbol, false)
}

// delayedCancelLeftoverProtectWaitGone 同 delayedCancelLeftoverProtect, 但先等本地持仓
// 记录消失(=平仓完成)再撤 —— closePositionSplit 专用: 它的 reduce-only 限价单还在撮合,
// 过早撤掉保护单会让尚未平完的仓位裸奔。60s 窗口内没等到即本轮放弃(重启清理段兜底)。
func (e *Executor) delayedCancelLeftoverProtectWaitGone(symbol string) {
	e.delayedCancelLeftoverProtectEx(symbol, true)
}

func (e *Executor) delayedCancelLeftoverProtectEx(symbol string, waitGone bool) {
	for attempt := 0; attempt < 12; attempt++ {
		time.Sleep(5 * time.Second)
		if waitGone {
			e.mu.RLock()
			_, alive := e.positions[symbol]
			e.mu.RUnlock()
			if alive {
				continue // 本地记录还在(限价平仓未完成), 保留保护单
			}
		}
		ids, ok := e.pendingProtectAlgoIDs(symbol)
		if !ok {
			// [P1-⑥] 半份列表 fail-closed: 本轮跳过, 不误当已清理
			logWarn("executor", "[平仓] 延迟撤OCO查询失败/半份列表 %s (第%d/12次)", symbol, attempt+1)
			continue
		}
		cleaned := false
		for _, aid := range ids {
			if cerr := e.client.CancelAlgos(aid, symbol); cerr == nil {
				logWarn("executor", "[平仓] 延迟撤OCO成功 %s algoId=%s (第%d次重试)", symbol, aid, attempt+1)
				cleaned = true
				// 本地记录若还挂着同一 algoId(拆单路径仓还没平完), 清掉让看门狗接管,
				// 防"本地以为有保护、交易所其实已撤"的永久裸奔。
				e.UpdatePositionField(symbol, func(p *Position) {
					if p.AlgoID == aid {
						p.AlgoID = ""
					}
				})
			}
		}
		if cleaned {
			return
		}
	}
}

// setCooldownLocked 统一冷却写入口 [P0-B2]: 取 max(已有到期, now+dur) 并落盘。
//
// 所有 e.cooldowns 写入必须收敛到这里。此前 6 处直接 map 赋值(2243/2304/2313/
// 2377/2393/2511)有两类事故:
//
//	① 不落盘 —— 重启即蒸发, 51023/超时/对账各路径的冷却全部无罪释放;
//	② 后写的短冷却覆盖先写的长冷却 —— recordGhostClose 尾部的 5min 直接盖掉
//	   setCooldownByPnl 刚写的 15min/24h 连亏冷却, MAGIC 事故(止损平 9 分钟后
//	   重开再挨刀)正是这条路径。
//
// max 语义保证冷却只会被延长不会被缩短。调用方必须已持有 e.mu。
func (e *Executor) setCooldownLocked(sym string, dur time.Duration) {
	if sym == "" {
		return
	}
	if e.cooldowns == nil {
		e.cooldowns = make(map[string]time.Time)
	}
	until := time.Now().Add(dur)
	if cur, ok := e.cooldowns[sym]; ok && cur.After(until) {
		until = cur
	}
	e.cooldowns[sym] = until
	e.saveRiskStateLocked()
}

// setBlacklistLocked 黑名单统一写入口: 同 setCooldownLocked(max 语义 + 落盘)。
// 调用方必须已持有 e.mu。原 5 处直接 map 赋值(2270/2462/3023/3542/3890)全部不落盘,
// 重启后"平完 30 分钟内禁开同币"整段失效。
func (e *Executor) setBlacklistLocked(sym string, dur time.Duration) {
	if sym == "" {
		return
	}
	if e.blacklist == nil {
		e.blacklist = make(map[string]time.Time)
	}
	until := time.Now().Add(dur)
	if cur, ok := e.blacklist[sym]; ok && cur.After(until) {
		until = cur
	}
	e.blacklist[sym] = until
	e.saveRiskStateLocked()
}

// riskStateFile 冷却/连亏/黑名单/记账指纹持久化 — [10-09] 重启无罪释放根治。
// [P0-B1 路径根治] 文件名不变, 但按绝对路径读写(与 trades.db 同目录):
// 原相对路径随进程 CWD 漂移 —— 换目录启动 = 读不到旧状态, 冷却/连亏整表蒸发。
// [2026-10-11 E组] 文件名带账户后缀(riskStateFileName): demo↔live 两个账户共用
// 一份文件 = 切账户后旧账户的冷却/连亏/记账指纹渗入新账户。旧版无后缀文件账户不可考
// (加载时无法校验账户不符) → 按 fail-safe 弃用不迁移(见 LoadRiskState)。
const riskStateFile = "risk_state.json"

// riskStateJSON 落盘格式。[P1-②] recordedKeys(记账去重指纹)并入同一文件:
// 原只存内存, 重启即失忆 → 同一笔平仓被两条路径各记一行, 盈亏双计。
type riskStateJSON struct {
	Cooldowns  map[string]int64 `json:"cooldowns"`
	Blacklist  map[string]int64 `json:"blacklist"`
	LossStreak map[string]int   `json:"lossStreak"`
	Recorded   map[string]int64 `json:"recordedKeys"` // 指纹 → 首记时间(UnixNano), 24h 外自动丢
	HaltDay    string           `json:"haltDay"`      // [日亏熔断 2026-10-12] 熔断触发日(CST); ""=未熔断, 重启后同日仍熔断
	RecentPnl  []float64        `json:"recentPnl"`    // [动态空闸 2026-10-15] 滚动战绩缓冲(旧→新), 重启不清零
	// [2026-11-29 A2] 原先纯内存、重启即清零的两个状态:
	//   coinDayLoss 日内单币累计已实现亏损(供 longRegimeGate 判"该币今天亏掉多少点权益");
	//     跨日由 CoinDayLossU() 按 CST 自然日自动返回空表, 所以恢复旧日期的表无害。
	//   recentCloses 平仓时间戳(防幽灵仓重导的 5 分钟窗口); 过去的时间戳自然失效。
	CoinDayLoss    map[string]float64 `json:"coinDayLoss"`
	CoinDayLossDay string             `json:"coinDayLossDay"`
	RecentCloses   map[string]int64   `json:"recentCloses"`
	SavedAt        int64              `json:"savedAt"`
}

// riskStateFileName 风险状态文件名。[2026-10-11 E组] 带账户后缀: demo↔live 状态不串。
//
// [2026-10-29 影子冷却跨重启] 观察模式用独立文件 shadow_risk.<acct>.json:
//
//	2026-10-26 的版本在 observeOnly 时直接 return 不落盘, 防住了"影子连亏冷却切回实盘
//	把真仓锁死(最长 24h 幽灵冷却)", 但引入了新缺陷: 冷却是纯内存 → 每次重启归零 →
//	刚平仓的币立刻重复开仓, 违反 reentryCooldownMin 的 30 分钟再入冷却(实测 MVLL 16 分钟、
//	SAMSUNG 4 分钟即重开), 影子统计因此被污染。
//
// 分成两个文件后两侧意图同时成立: 实盘文件绝不被影子写入; 影子冷却/连亏跨重启可恢复。
func (e *Executor) riskStateFileName() string {
	if observeOnly.Load() {
		return "shadow_risk." + e.accountTag() + ".json"
	}
	return "risk_state." + e.accountTag() + ".json"
}

// riskStatePath 风险状态文件的绝对路径: 优先 trades.db 同目录(生产 db=exeRelative("trades.db")),
// 无 db 时退 os.Executable() 目录, 都取不到才退相对名(仅兜底)。读写必须走同一函数, 防读写两个文件。
func (e *Executor) riskStatePath() string {
	if d := os.Getenv("RISK_STATE_DIR"); d != "" { // 单测隔离用(与 SHADOW_STATE_DIR 同款)
		return filepath.Join(d, e.riskStateFileName())
	}
	if e.db != nil {
		if p := e.db.Path(); p != "" {
			return filepath.Join(filepath.Dir(p), e.riskStateFileName())
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return filepath.Join(filepath.Dir(exe), e.riskStateFileName())
	}
	return e.riskStateFileName()
}

// riskFileMu 保存/恢复的文件级互斥: 异步持久化与同步保存并发时防 .tmp 互踩。
var riskFileMu sync.Mutex

// saveRiskStateLocked 落盘风险状态。调用方必须已持有 e.mu。
// [P0-B1] 原 os.WriteFile 是 O_TRUNC 非原子写: 写到一半被杀 = 半截 JSON →
// Load 解析失败静默整表丢弃(冷却/连亏/黑名单全蒸发); 错误还被 `_ =` 吞掉。
// 现: 旧文件先复制为 .bak → 写同目录 .tmp → os.Rename 原子替换;
// 任何一步失败 logWarn 并保留旧文件(rename 不发生则主文件始终是完整旧版)。
// [2026-10-21 必修③ 锁约定] e.mu 持锁段内只许本地磁盘IO(saveRiskState 写 json), 绝不许网络。
//
//	网络(GetFills/GetInstruments/GetTickerPrice/下单/查询)一律锁外预取后带数据进锁。
//	本函数是唯一允许的锁内IO例外(纯本地 json 落盘, 毫秒级), 不得在此加任何网络调用。
func (e *Executor) saveRiskStateLocked() {
	// [2026-10-26 纯影子·占床] 原版在此处 `if observeOnly.Load() { return }` 完全不落盘,
	//   防住了"影子连亏冷却切回实盘锁死真仓", 但影子自己的冷却/连亏也随之每次重启归零。
	// [2026-10-29] 改为文件名分流: 观察模式写 shadow_risk.<acct>.json, 实盘写 risk_state.<acct>.json
	//   (见 riskStateFileName), 两个意图同时成立 —— 实盘文件绝不被影子写, 影子状态跨重启可恢复。
	out := riskStateJSON{
		Cooldowns:  map[string]int64{},
		Blacklist:  map[string]int64{},
		LossStreak: map[string]int{},
		Recorded:   map[string]int64{},
		SavedAt:    time.Now().Unix(),
	}
	for k, t := range e.cooldowns {
		out.Cooldowns[k] = t.Unix()
	}
	for k, t := range e.blacklist {
		out.Blacklist[k] = t.Unix()
	}
	for k, n := range e.lossStreak {
		out.LossStreak[k] = n
	}
	out.HaltDay = e.dailyHaltDay                           // [日亏熔断 2026-10-12] 调用方已持 e.mu
	out.RecentPnl = append([]float64(nil), e.recentPnl...) // [动态空闸 2026-10-15]
	// [2026-11-29 A2] 日内单币亏损表 + 幽灵仓防重导窗口一并落盘(原纯内存, 重启即清零)。
	//   锁序: 调用方持 e.mu, 此处再取 recentClosesMu —— 全工程无「持 recentClosesMu 再取 e.mu」的反序路径。
	out.CoinDayLoss = map[string]float64{}
	for k, v := range e.coinDayLoss {
		out.CoinDayLoss[k] = v
	}
	out.CoinDayLossDay = e.coinDayLossDay
	out.RecentCloses = map[string]int64{}
	e.recentClosesMu.Lock()
	for k, ts := range e.recentCloses {
		if time.Since(time.Unix(ts, 0)) <= 24*time.Hour { // 24h 外的窗口早已失效, 不落盘防无限膨胀
			out.RecentCloses[k] = ts
		}
	}
	e.recentClosesMu.Unlock()
	// recordedKeys 在其独立锁下复制: markRecorded 只持 recordedKeysMu 不持 e.mu,
	// 锁序恒为 e.mu → recordedKeysMu, 无反序死锁。
	e.recordedKeysMu.Lock()
	for k, t0 := range e.recordedKeys {
		if time.Since(time.Unix(0, t0)) <= 24*time.Hour {
			out.Recorded[k] = t0
		}
	}
	e.recordedKeysMu.Unlock()
	b, err := json.Marshal(out)
	if err != nil {
		logError("executor", "[风险状态] 序列化失败, 保留旧文件: %v", err)
		return
	}
	path := e.riskStatePath()
	riskFileMu.Lock()
	defer riskFileMu.Unlock()
	// 每次保存前把旧文件复制为 .bak: 主文件损坏时 Load 可回退, 不整表蒸发
	if old, rerr := os.ReadFile(path); rerr == nil {
		if werr := os.WriteFile(path+".bak", old, 0644); werr != nil {
			logWarn("executor", "[风险状态] 写备份失败 %s.bak: %v(主文件不受影响)", path, werr)
		}
	}
	tmp := path + ".tmp"
	if werr := os.WriteFile(tmp, b, 0644); werr != nil {
		logWarn("executor", "[风险状态] 写临时文件失败 %s: %v — 保留旧文件", tmp, werr)
		return
	}
	if rerr := os.Rename(tmp, path); rerr != nil {
		logWarn("executor", "[风险状态] 原子替换失败 %s: %v — 保留旧文件", path, rerr)
		_ = os.Remove(tmp)
	}
}

// saveRiskState 不持锁持久化入口。
func (e *Executor) saveRiskState() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saveRiskStateLocked()
}

// SetDailyLossHalt [日亏熔断 2026-10-12] 记录熔断触发日("2006-01-02", CST 自然日)并落盘 risk_state.json
// (现有 .bak→.tmp→rename 原子写基础设施)。重启后同日仍熔断(LoadRiskState 恢复), 次日自动失效。
// 调用方(engine.checkDailyLossHalt)只在触发瞬间调一次; 拦截本身在 risk.Pipeline.dailyLossHaltGate。
func (e *Executor) SetDailyLossHalt(day string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dailyHaltDay = day
	e.saveRiskStateLocked()
}

// DailyLossHaltDay 当前熔断触发日; ""=未熔断。
func (e *Executor) DailyLossHaltDay() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.dailyHaltDay
}

// persistRiskState 记账后的风险状态落盘。muHeld: 调用方是否已持有 e.mu ——
// 记账路径有的持锁(settleVanishedPosLocked 链)有的不持, 锁态必须显式传入,
// 不能猜(异步 goroutine 会与 t.TempDir 清理/进程退出竞态, 同步持锁调用又会自锁)。
func (e *Executor) persistRiskState(muHeld bool) {
	if muHeld {
		e.saveRiskStateLocked()
		return
	}
	e.saveRiskState()
}

// LoadRiskState 启动时恢复(过期冷却/黑名单自动丢弃; 连亏/记账指纹原样保留)。
// [P0-B1] 解析失败读 .bak 回退并 logError(原来静默 return 整表丢弃);
// 主文件不存在时兼容读一次旧相对路径 risk_state.json(老版本写在 CWD)。
func (e *Executor) LoadRiskState() {
	path := e.riskStatePath()
	b, err := os.ReadFile(path)
	if err != nil {
		// [2026-10-11 E组] 旧版无账户后缀文件(risk_state.json)账户不可考, 无法校验账户不符
		//   → 弃用不迁移(fail-safe: 宁可状态从零开始+告警, 不把旧账户状态认领给当前账户)。
		if lb, lerr := os.ReadFile(riskStateFile); lerr == nil && len(lb) > 0 {
			logWarn("executor", "[风险状态] 发现旧版无账户标记文件 %s, 账户不可验, 弃用不迁移(当前账户=%s)", riskStateFile, e.accountTag())
		}
		return
	}
	var in riskStateJSON
	if jerr := json.Unmarshal(b, &in); jerr != nil {
		logError("executor", "[风险状态] %s 解析失败: %v — 尝试 .bak 回退", path, jerr)
		bb, berr := os.ReadFile(path + ".bak")
		if berr != nil {
			logError("executor", "[风险状态] 备份 %s.bak 也不可读: %v — 放弃恢复(冷却/连亏从零开始)", path+".bak", berr)
			return
		}
		in = riskStateJSON{}
		if jerr2 := json.Unmarshal(bb, &in); jerr2 != nil {
			logError("executor", "[风险状态] 备份 %s.bak 也解析失败: %v — 放弃恢复", path+".bak", jerr2)
			return
		}
		logInfo("executor", "[风险状态] 主文件损坏, 已从备份 %s.bak 恢复", path+".bak")
	}
	now := time.Now()
	e.mu.Lock()
	if e.cooldowns == nil {
		e.cooldowns = make(map[string]time.Time)
	}
	if e.blacklist == nil {
		e.blacklist = make(map[string]time.Time)
	}
	if e.lossStreak == nil {
		e.lossStreak = make(map[string]int)
	}
	for k, u := range in.Cooldowns {
		if t := time.Unix(u, 0); t.After(now) {
			e.cooldowns[k] = t
		}
	}
	for k, u := range in.Blacklist {
		if t := time.Unix(u, 0); t.After(now) {
			e.blacklist[k] = t
		}
	}
	for k, n := range in.LossStreak {
		if n > 0 {
			e.lossStreak[k] = n
		}
	}
	// [日亏熔断 2026-10-12] 熔断触发日原样恢复: 重启后同日仍熔断, 次日自动失效(gate 按 CST 自然日比较)。
	e.dailyHaltDay = in.HaltDay
	// [动态空闸 2026-10-15] 滚动战绩缓冲原样恢复(≤16, 旧→新)。
	e.recentPnl = append([]float64(nil), in.RecentPnl...)
	if len(e.recentPnl) > 16 {
		e.recentPnl = e.recentPnl[len(e.recentPnl)-16:]
	}
	// [2026-11-29 A2] 日内单币亏损表恢复。跨日由 CoinDayLossU() 判空表, 故旧日期恢复无害。
	if in.CoinDayLossDay != "" && len(in.CoinDayLoss) > 0 {
		if e.coinDayLoss == nil {
			e.coinDayLoss = make(map[string]float64, 8)
		}
		for k, v := range in.CoinDayLoss {
			e.coinDayLoss[k] = v
		}
		e.coinDayLossDay = in.CoinDayLossDay
	}
	// [2026-11-29 A2] 幽灵仓防重导窗口恢复(只留 24h 内且不在未来的, 防时钟漂移写入脏值)。
	e.recentClosesMu.Lock()
	if e.recentCloses == nil {
		e.recentCloses = make(map[string]int64)
	}
	nRC := 0
	for k, ts := range in.RecentCloses {
		if ts > 0 && ts <= now.Unix() && now.Sub(time.Unix(ts, 0)) <= 24*time.Hour {
			e.recentCloses[k] = ts
			nRC++
		}
	}
	e.recentClosesMu.Unlock()
	e.recordedKeysMu.Lock()
	if e.recordedKeys == nil {
		e.recordedKeys = make(map[string]int64)
	}
	nRec := 0
	for k, t0 := range in.Recorded {
		if t0 > 0 && now.Sub(time.Unix(0, t0)) <= 24*time.Hour {
			e.recordedKeys[k] = t0
			nRec++
		}
	}
	e.recordedKeysMu.Unlock()
	nCD, nBL, nLS := len(e.cooldowns), len(e.blacklist), len(e.lossStreak)
	e.mu.Unlock()
	logInfo("executor", "[风险状态恢复] %s 冷却%d个/黑名单%d个/连亏%d个币/记账指纹%d个", path, nCD, nBL, nLS, nRec)
}

// noteRecentPnlLocked 滚动战绩入环(≤16笔, 旧→新)。[动态空闸 2026-10-15]
// 纯内存累加无 IO, 裸实例(不经 NewExecutor)安全; 调用方持 e.mu。
func (e *Executor) noteRecentPnlLocked(pnl float64) {
	e.recentPnl = append(e.recentPnl, pnl)
	if len(e.recentPnl) > 16 {
		e.recentPnl = e.recentPnl[len(e.recentPnl)-16:]
	}
}

// RecentPnls 返回滚动战绩快照(最近已实现盈亏 U, 旧→新, ≤16 笔)。[动态空闸 2026-10-15]
// 供 engine 组 risk.PortfolioState; 拷贝返回, 无锁外引用。
func (e *Executor) RecentPnls() []float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]float64(nil), e.recentPnl...)
}

// execCST 执行器侧自然日时区(北京, 固定 UTC+8 无 DST)。[10-22 招二形态闸]
var execCST = time.FixedZone("CST", 8*3600)

// noteCoinDayLossLocked [10-22 招二形态闸] 记录本币当日累计已实现亏损(U)。
//
//	只累负: 盈利不清零 —— 语义是"这个币今天已经亏过多少钱", 不是净盈亏。
//	北京自然日切换时整表重置(与 DayPnl/HaltDay 同口径)。
//	纯内存无 IO, 裸实例(不经 NewExecutor)安全; 调用方持 e.mu。
func (e *Executor) noteCoinDayLossLocked(symbol string, pnl float64) {
	day := time.Now().In(execCST).Format("2006-01-02")
	if e.coinDayLossDay != day {
		e.coinDayLoss = make(map[string]float64, 8)
		e.coinDayLossDay = day
	}
	if e.coinDayLoss == nil {
		e.coinDayLoss = make(map[string]float64, 8)
	}
	if pnl < 0 {
		e.coinDayLoss[symbol] += -pnl
	}
}

// CoinDayLossU 返回各币当日累计已实现亏损(U)快照。[10-22 招二形态闸]
//
//	供 engine 组 risk.PortfolioState.SymDayLossU; 拷贝返回, 无锁外引用。
//	跨日未写时视为空(下一次 noteCoinDayLossLocked 会重置整表), 不必在此清状态。
func (e *Executor) CoinDayLossU() map[string]float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]float64, len(e.coinDayLoss))
	if e.coinDayLossDay != time.Now().In(execCST).Format("2006-01-02") {
		return out // 跨日: 空表
	}
	for k, v := range e.coinDayLoss {
		out[k] = v
	}
	return out
}

// nakedSuspect 一个疑似裸奔（无 OCO 保护）的持仓
type nakedSuspect struct {
	Symbol string
	Age    time.Duration
	// Urgent 该仓位已被本地判定为「OCO 挂单失败」(NeedsStopGuard)。
	// 这类仓位不需要等满常规 timeout —— 它已经历 3 次重试 + 1 次延迟重试全部失败，
	// 再等 60 秒只是把无保护的敞口时间拉长。
	Urgent bool
}

// urgentNakedTimeout NeedsStopGuard 仓位的裸奔判定阈值。
// 该标记只在「placeOCO 3 次重试 + 5 秒延迟重试全失败」后才置位，
// 也就是说本地已经 4 次拿不到保护单，此时再等 30 秒没有意义。
const urgentNakedTimeout = 5 * time.Second

// nakedSuspects 挑出「已成交、无 AlgoID、不在平仓中、且成交后超过 timeout」的仓位。
// 单独拆出来是为了能脱离交易所做单元验证。
//
// 必须同时看 Filled 和 FilledAt：
//   - 只看 AlgoID=="" 会把还在盘口排队的限价单也算进来（positions 记录在挂单
//     那一刻就写了），15 秒一到就撤单，实测 07-31 有 20/119 张单是这么没的。
//   - age 必须从 FilledAt 起算。用 EntryTime 的话，一张排了 80 秒才成交的单
//     刚成交就 age=80s > 15s，OCO 还没挂完就被平掉。
func (e *Executor) nakedSuspects(now time.Time, timeout time.Duration) []nakedSuspect {
	e.prefetchEntryTimes() // [必修①] 锁外预热 fills 反推锚点(网络不进锁)
	e.mu.RLock()
	defer e.mu.RUnlock()
	var out []nakedSuspect
	for sym, p := range e.positions {
		if p.AlgoID != "" || p.Closing {
			continue
		}
		// [2026-08-12修复] placeOCO goroutine 正在挂单的仓位不算裸奔。
		// 限价单刚成交、placeOCO 还在轮询+重试挂单期间，看门狗若提前判定裸奔，
		// 且此刻 GetPendingAlgos 因限流返回空，会误强平正在获得保护的仓位(实测ALLO/QNT类误杀)。
		if p.OCOManaging {
			continue
		}
		if !p.Filled {
			continue // 限价单还在盘口排队，交易所根本没仓位，没什么可裸的
		}
		since := p.FilledAt
		if since.IsZero() {
			// [必修①] 超时锚点统一 resolveEntryTime 口径(缓存读, 锁内零网络):
			//   fills 反推的真实开仓时刻比合成 EntryTime 更早 → 裸奔 age 该从真实成交起算。
			//   旧码直接用 p.EntryTime(导入时刻) → age 偏小 → 裸奔确认被推迟(晚平)。
			since = e.entryTimeCachedOnly(p) // 引擎重启由 SyncFromOKX 恢复的老仓位没有 FilledAt
		}
		age := now.Sub(since)
		// [2026-09-25] NeedsStopGuard 是最高优先级：本地已 4 次挂不上保护单，
		// 不等常规 timeout（否则一个确定无保护的仓位还要再裸奔 30 秒）。
		lim := timeout
		urgent := p.NeedsStopGuard
		if urgent && urgentNakedTimeout < lim {
			lim = urgentNakedTimeout
		}
		if age > lim {
			out = append(out, nakedSuspect{sym, age, urgent})
		}
	}
	return out
}

// bumpNakedQueryFail 累计一次「查询保护单失败」，返回累计次数与持续时长。
//
// 拆成纯函数是为了能脱离交易所做单测（CheckNakedPositions 内部要调
// e.client.GetPendingProtectAlgos，单测里没法真的打网络）。
//
// 注意：调用方必须持有 e.mu 或在 UpdatePositionField 闭包内调用。
func bumpNakedQueryFail(p *Position, now time.Time) (fails int, elapsed time.Duration) {
	p.NakedQueryFails++
	if p.NakedQueryFailSince.IsZero() {
		p.NakedQueryFailSince = now
	}
	return p.NakedQueryFails, now.Sub(p.NakedQueryFailSince)
}

// nakedQueryFailMax / nakedQueryFailWindow：查询保护单连续失败到什么程度就升级。
//   - 只看次数不行：主循环最快 2 秒一轮，3 轮只有 6 秒，限流还没恢复就强平了；
//   - 只看时长也不行：主循环慢的时候一轮 50 秒，1 轮就 50 秒但可能只是偶发抖动。
//     两个条件同时满足，既不误杀也不漏判。
const (
	nakedQueryFailMax    = 3
	nakedQueryFailWindow = 60 * time.Second
)

// shouldEscalateQueryFailure 查询保护单连续失败是否该升级为「按裸奔处理」。
// 纯函数，便于单测。
func shouldEscalateQueryFailure(fails int, elapsed time.Duration) bool {
	return fails >= nakedQueryFailMax && elapsed >= nakedQueryFailWindow
}

// CheckNakedPositions OCO裸奔看门狗：任何持仓超过阈值仍没有 OCO 保护就强制平仓。
//
// placeOCO 里的重试链只覆盖「开仓这条路径」。SyncFromOKX 恢复的持仓、
// OCO 被交易所自动撤销、重试成功但 algoId 后来失效，都会留下裸仓位。
// 实测 6 笔「OCO挂单失败无保护」共亏 $9.34（YB 两笔 -$6.74/-$2.58，
// 22 秒跌 30%），占全部真实盈利的 61%。裸奔不是可以容忍的状态。
//
// 阈值 15 秒：给正常挂单链（1s 轮询 + 3 次重试 × 2s）留足时间，
// 超过就说明这条链已经失败或根本没跑。
// closeStopCrossed [2026-09-12 P0] 平掉"开仓时止损已被价格穿过"的仓位。
// 先在锁内收集符号, 出锁后再平(ClosePosition 自身要加锁, 持锁调用会死锁)。
func (e *Executor) closeStopCrossed() {
	e.mu.RLock()
	var syms []string
	for sym, p := range e.positions {
		if p != nil && p.StopCrossedAtOpen && p.Filled && !p.Closing {
			syms = append(syms, sym)
		}
	}
	e.mu.RUnlock()
	for _, sym := range syms {
		logInfo("executor", "[止损穿越] %s 开仓时止损已被最新价穿过 -> 立即平仓(原逻辑留给看门狗150s无保护)", sym)
		if err := e.ClosePosition(sym, "止损穿越"); err != nil {
			logError("executor", "[止损穿越] %s 平仓失败: %v (下一轮重试)", sym, err)
		} else {
			e.UpdatePositionField(sym, func(p *Position) { p.StopCrossedAtOpen = false })
		}
	}
}

// forceCloseNaked 确认裸奔之后的收尾（加黑名单 + 异步平仓）。
//
// 黑名单是必须的：ClosePosition 完成后 SyncFromOKX 可能又把该仓位从 OKX 导回来
// （成交回报有延迟），看门狗会再次触发 → 死循环（实测 CFX 2026-08-06 循环 25 次）。
func (e *Executor) forceCloseNaked(symbol, reason string) {
	logInfo("executor", "[OCO看门狗] %s %s -> 强制平仓", symbol, reason)
	e.mu.Lock()
	e.setBlacklistLocked(symbol, 30*time.Minute)
	e.mu.Unlock()
	go e.ClosePosition(symbol, "OCO看门狗:裸奔无保护")
}

func (e *Executor) CheckNakedPositions() {
	// [2026-10-26 纯影子·占床] 影子仓 OCO 模拟: 每轮(主循环 ~2s)比对最新价与 SL/TP, 命中按触发价结算。
	//   放在最前面: 它是唯一让影子仓有"出场"的地方(实盘这里由交易所 OCO 服务端触发)。
	e.CheckShadowPositions()
	// [补保护 2026-10-12 W裸奔事故] 保护单覆盖校验钩子: 逐仓比对交易所持仓张数 vs
	// 保护单总张数, 缺口>lotSz 立即补挂同款 OCO(内部 30s 节流+指数退避, 不加负担)。
	// 裸奔看门狗只管"整仓无保护"; 事故里 W 是 1944/3834 部分覆盖, 不在它视野内。
	e.CheckProtectCoverage()
	// [2026-09-12 P0修复] 开仓瞬间止损已被价格穿过的仓位: 立即平, 不走裸奔判定
	e.closeStopCrossed()
	// [2026-08-19 Fix] nakedTimeout 15s→60s：placeOCO 最长跑120s（3s轮询×40次），
	//   原15s阈值在正常挂单期间就会触发误判。
	// [2026-09-25 修复] 60s→30s：placeOCO 期间仓位带 OCOManaging 标记，nakedSuspects
	//   本来就跳过它（不会误杀）；等它跑完再等 60 秒纯属白等。而裸奔的代价是
	//   实测 YB 22 秒跌 30% —— 每多等 30 秒就多 30 秒无保护敞口。
	//   误杀成本≈一次市价平的滑点+手续费(约20bp)，裸奔成本≈数个百分点，不在一个量级。
	const nakedTimeout = 30 * time.Second
	// [2026-08-19 Fix] suspectWindow 30s→90s：需要连续2轮都查到空列表才判裸奔。
	// [2026-09-25 修复] 90s→40s：与 nakedTimeout 同理。40 秒仍覆盖 ≥2 轮
	//   （主循环 2 秒一轮），足以跨过一次限流抖动；再长就是拿真裸奔的风险去换
	//   "限流持续 1-2 分钟"这种低频场景。
	const suspectWindow = 40 * time.Second
	// NeedsStopGuard 的仓位已经过 3 次重试 + 1 次延迟重试全部失败，
	// 不需要再等两轮确认：一轮空列表就够。
	const urgentSuspectWindow = 10 * time.Second

	now := time.Now()
	for _, s := range e.nakedSuspects(now, nakedTimeout) {
		// 本地 AlgoID 为空不等于交易所没单（重试成功但回写失败、引擎重启丢内存）。
		// 先查交易所，确认真的裸着才平。
		// [P1-⑥] 半份列表(单类查询失败被合并层掩盖/条目缺 algoId)按查询失败处理:
		// 空的半份列表曾被当"确认无保护"→ 误杀其实有保护的仓位; fail-closed 跳过本轮。
		// [2026-10-11 P1 孤儿保护单] 认领需要完整 algo 行做四重校验, 不只 id 列表。
		rows, okIDs := e.pendingProtectAlgoRows(s.Symbol)
		qErr := error(nil)
		if !okIDs {
			qErr = fmt.Errorf("GetPendingProtectAlgos 查询失败/半份列表")
		}
		if qErr != nil {
			// [2026-08-12修复] 单次查询失败(限流/抖动): 查不到≠没单，不立即平，不误杀。
			// [2026-09-25修复] 但"不误杀"不能等于"永远不管"。旧代码这里 continue 后就
			//   没有任何计数，接口持续报错时该仓位永久裸奔且日志只是一条无关痛痒的
			//   "保守跳过"。现改为累计连续失败次数与持续时长，双条件达标才升级。
			var fails int
			var elapsed time.Duration
			e.UpdatePositionField(s.Symbol, func(p *Position) {
				fails, elapsed = bumpNakedQueryFail(p, now)
			})
			if shouldEscalateQueryFailure(fails, elapsed) {
				e.forceCloseNaked(s.Symbol, fmt.Sprintf(
					"查询OCO连续失败%d次/持续%.0f秒，无法确认保护状态，按裸奔处理", fails, elapsed.Seconds()))
			} else {
				logInfo("executor", "[OCO看门狗] %s 查询OCO失败(err=%v) 第%d次/已持续%.0f秒，"+
					"达到%d次且≥%.0f秒则按裸奔处理",
					s.Symbol, qErr, fails, elapsed.Seconds(),
					nakedQueryFailMax, nakedQueryFailWindow.Seconds())
			}
			continue
		}
		// 查询成功: 清零失败计数(连续失败的定义要求连续)
		e.UpdatePositionField(s.Symbol, func(p *Position) {
			p.NakedQueryFails = 0
			p.NakedQueryFailSince = time.Time{}
		})
		// [2026-10-11 P1 孤儿保护单] 交易所有单 ≠ 本仓有保护: 认领前四重校验
		//   (方向/张数±25%/触发价带/年代)。校验不过 = 孤儿旧单 —— 不回填 AlgoID、
		//   不清 NeedsStopGuard、不重置嫌疑计时, 继续嫌疑计时(孤儿单不保护本仓)。
		if len(rows) > 0 {
			e.mu.RLock()
			claimPos := e.positions[s.Symbol]
			e.mu.RUnlock()
			if claimPos == nil {
				continue // 本地记录已消失, 无可认领对象
			}
			if id, ok := FirstValidProtectAlgo(rows, claimPos.Side, claimPos.Size, claimPos.EntryPrice, PosOpenTimeFor(claimPos)); ok {
				e.UpdatePositionField(s.Symbol, func(p *Position) {
					p.AlgoID = id
					// [2026-09-25] NeedsStopGuard 终于被真正读取: 交易所确实有单,
					//   说明之前是"挂上了但回写失败", 撤掉挂单失败标记。
					p.NeedsStopGuard = false
				})
				logInfo("executor", "[OCO看门狗] %s 交易所已有OCO，回填 algoId=%s", s.Symbol, id)
				// 有单: 重置嫌疑时间戳, 下一轮重新计时
				e.UpdatePositionField(s.Symbol, func(p *Position) { p.NakedSuspectSince = time.Time{} })
				continue
			}
			logWarn("executor", "[OCO看门狗] %s 交易所保护单未过四重校验(疑孤儿单), 不回填不清NeedsStopGuard, 继续嫌疑计时", s.Symbol)
		}
		// 空列表: 可能真裸奔, 也可能OKX限流返回空(非err)。不立即判裸奔。
		// 记录首次嫌疑时间, 超过窗口仍为空才强平。
		firstSuspect := false
		e.UpdatePositionField(s.Symbol, func(p *Position) {
			if p.NakedSuspectSince.IsZero() {
				p.NakedSuspectSince = now
				firstSuspect = true
			}
		})
		if firstSuspect && !s.Urgent {
			logWarn("executor", "[OCO看门狗] %s 空列表(疑似裸奔)，首次标记，等下一轮确认(防限流误杀)", s.Symbol)
			continue
		}
		var since time.Time
		e.UpdatePositionField(s.Symbol, func(p *Position) { since = p.NakedSuspectSince })
		window := suspectWindow
		if s.Urgent {
			window = urgentSuspectWindow
		}
		if now.Sub(since) < window {
			// 窗口未到: 再等等, 给OKX限流恢复留窗口
			continue
		}
		// 窗口内持续空列表 → 确认裸奔, 强平
		e.forceCloseNaked(s.Symbol, fmt.Sprintf("持续%.0f秒空列表无OCO保护", now.Sub(since).Seconds()))
	}
}

// shouldExtendLoss 超时点是否走「亏损延长」分支（extMult<=0 = 功能关闭）。
//
// [2026-09-25 1-4] 判定写成 !(pnlPct >= 3.0) 而不是 pnlPct < 3.0，两者只在
// pnlPct 为 NaN 时不同：NaN 的任何比较都是 false ——
//
//	pnlPct < 3.0   → false → 落入"盈利≥3%，按超时落袋"
//	!(pnlPct>=3.0) → true  → 落入"未达落袋线，延长持有"
//
// 数据坏掉时宁可延长也不能假装它已经赚到 +3%：假装盈利会把坏数据当决策依据。
// 拆成纯函数是为了脱离交易所单测（CheckPositions 要查价）。
func shouldExtendLoss(extMult, pnlPct float64) bool {
	return extMult > 0 && !(pnlPct >= 3.0)
}

// shouldExtendLossFor 在 shouldExtendLoss 之上再加「仓位资格」闸:
// 只有 lossExtend=true 的仓位(当前仅 lr_short 信号)才允许续期。
// 目的: extreme_dip_long(780min 买腿, 若续期会变 39h) 与 funding_short 的出场行为
// 一律不受本次改动影响 —— 这两条腿没做过续期回测。
func shouldExtendLossFor(lossExtend bool, extMult, pnlPct float64) bool {
	return lossExtend && shouldExtendLoss(extMult, pnlPct)
}

// defaultLossExtX [2026-11-03] 超时亏损续期默认倍数: 到 hold_max 时浮盈 <+3% 则续到 (1+X)×hold_max。
// X=2 → lr_short 360min 上限 1080min(18h)。
// 回测(OKX 419币 2023-09~2026-10, 与生产同参 POSX0.84/THR0.36/TP_ATR999/TRAIL1.25-0.10/拉盘闸80):
//
//	关闭: 3403笔 每笔+0.630% PF1.87 胜率87.0% 全期MDD-47.1%
//	X=2 : 3237笔 每笔+0.710% PF1.96 胜率92.6% 全期MDD-41.6%   ← 采用
//
// 配对检验 312 笔 +0.804pp t=3.4; 第二套逐 bar 独立实现(基线逐笔偏差 0.000000) 339 笔 +0.726pp t=4.0;
// 13 个季度 9 为正; 前后段(2026-06-07 切)同向 +0.071/+0.090pp。
// 9/12/18/24h 各档每笔 +0.691~+0.710 = 平台(差异是噪音, 不要宣称某档最优);
// X≥4(30h) 全期 MDD 崩到 -51.8% → 上限必须 ≤24h。
// 代价: 笔数 -166(-4.9%, 续期占床更久); 24% 续期单变差(最差 -12.4pp)。
// 可用 env LOSS_EXT_X 覆盖(0=关闭)。仅对 pos.LossExtend=true(lr_short) 生效。
//
// [2026-11-05 关闭] 上面那批证据是 TP_ATR=999 口径, 在生产出场几何(TP=max(72×ATR,4%))
// 下不成立。同一批数据按生产全套配置(blend 模型 + 拉盘闸80% + 日亏熔断30% + 深度感知仓位
// + 真实滑点)重跑:
//
//	开 X=2 : 2746笔 每笔+0.578% PF1.75 胜率90.3% 全期MDD-19.3% 2026全年+749%
//	关闭   : 2804笔 每笔+0.576% PF1.77 胜率87.7% 全期MDD-16.6% 2026全年+761%
//
// 利润+12pp、回撤-2.7pp、笔数+2%, 全项更优; 唯胜率-2.6pp —— 续期把"多笔小亏"换成
// "少笔大亏", 是化妆不是改善, 且尾部(最差5笔-62%)本就是当前最大隐患。
// 附带收益: 关掉后 [超时延长] 每5秒刷屏分支永不触发(单仓18h ≈1.3万行日志)。
// 若日后改 TP 倍数或持仓时长, 本条结论需重测。
const defaultLossExtX = 0.0

// [2026-10-21 用户拍板] 恢复仓/手动仓超时与策略同口径: 多180min / 空360min。
//
//	修复前恢复仓走旧链(env MAX_HOLD_MIN=360)→手动/导入多单6h才平(10-21 ISRG/FWDI/IREN 实证, 用户拍板对齐)。
const (
	recoveredHoldMinLong  = 180
	recoveredHoldMinShort = 1080 // [2026-12-02 1m双窗口验证] 720→1080: 3年期末 103515→110874 / 11月 250→302
	//   1260 六项指标全输(每笔 +0.35 vs +0.80 / MDD -28.1 vs -22.7 / 撞SL 19.6 vs 11.6), 故回滚。
	//   与 configs/config.flex.json strategies.lr_short.exec.hold_min 保持同步; 恢复仓/手动仓兜底走本常量。
	// 恢复仓/手动仓常量随之对齐 —— 否则重启会把在途仓静默降回旧时长, 与策略口径不一致。
	// 依据(1m 逐笔重放, armcmp6_hold.py, 8 档): 每笔/剔尾后每笔/PF/胜率 四项随持有时长单调上升,
	// 720 vs 600 = 期末 +26% / 每笔 +17% / MDD 好 2.1pp / 中途最低权益最高($429 vs $328)。
)

// holdMaxMinFor [2026-10-21 超时口径修复] 解析持仓硬超时分钟, 优先级:
//
//  1. HoldFixed(策略声明值: lr_long=180 / lr_short=360 / funding_short=360; 恢复仓多180/空360)—— 权威, 不吃
//     ATR分桶/HOLD_SCALE/MAX_HOLD_MIN env 碾压。修复前超时检查被 env(lr_short pack=360)
//     无条件覆盖, config.lr_long.hold_min=180 从未生效(X21 判决的出场几何没落地)。
//  2. 旧链(未声明值): ATR分桶(多单)→HOLD_SCALE→MAX_HOLD_MIN env 兜底。
//
// 注意: 同步导入的恢复仓(手动开仓)2026-10-21 起也置 HoldFixed(多180/空360), 与策略同口径。
func (e *Executor) holdMaxMinFor(pos *Position) int {
	if pos.HoldFixed && pos.HoldMaxMin > 0 {
		return pos.HoldMaxMin
	}
	holdMaxMin := pos.HoldMaxMin
	if pos.EntryATR > 0 && pos.Side != "sell" {
		if pos.EntryATR > 3.0 {
			holdMaxMin = 30
		} else if pos.EntryATR > 2.0 {
			holdMaxMin = 50
		} else if pos.EntryATR > 1.0 {
			holdMaxMin = 90
		} else {
			holdMaxMin = 150
		}
	}
	// [zbt60 2026-09-07] HOLD_SCALE: 出场时长缩放(对齐回测 HOLD_SCALE env)
	// [2026-09-11] 默认 0.5 -> 0.75: 三窗(08-31/08-21/08-12)严格回放 PF 1.28/0.99/1.35 -> 1.38/1.05/1.53
	//   胜率 61.4/57.6/61.5% -> 63.9/62.4/65.4%; 超时平仓占比 63% -> 47%(更多单靠盈利回撤兑付)
	if hs := envFloat("HOLD_SCALE", 0.75); hs > 0 && hs != 1.0 {
		holdMaxMin = int(float64(holdMaxMin) * hs)
	}
	// [2026-09-21] MAX_HOLD_MIN env 显式覆盖(LR 模式 main.go 注入 240):
	//   原评分器路径读它而兜底不读 => LR 240min 持有到期会被 config 90/120min 兜底提前砍掉
	//   (口径错位)。评分器已删, 超时统一走本路径, 以 env 为准(仅限未声明值的旧路径)。
	if v := envFloat("MAX_HOLD_MIN", 0); v > 0 {
		holdMaxMin = int(v)
	}
	return holdMaxMin
}

// CheckPositions 检查持仓超时
func (e *Executor) CheckPositions() {
	// [2026-08-19 修复P1-4] 原代码在 e.mu.Lock() 内循环调 GetTickerPrice（网络请求），
	// 持仓多+网络慢时一次冻结 executor 数秒~数十秒，开仓/看门狗/前端全堵。
	// 改为：锁内只收集超时候选（纯内存），锁外查价决策。
	e.prefetchEntryTimes() // [必修①] 锁外预热 fills 反推锚点(网络不进锁)
	e.mu.Lock()
	now := time.Now()
	type timeoutCand struct {
		sym        string
		side       string
		entry      float64
		holdMin    float64
		holdMaxMin int
		lossExtend bool   // [2026-11-03] 仅 lr_short 仓为 true
		src        string // [2026-11-30 A3] 超时值来源: 策略声明值(HoldFixed) / 回退链(分桶→HOLD_SCALE→env)
	}
	var cands []timeoutCand
	for sym, pos := range e.positions {
		// [2026-08-24 修复] 常规超时(做多/做空均120min, 取自config mr_max_hold_min_*)已交给评分器timeTerm动态处理。
		// 此处仅保留极端兜底: 持仓超 HoldMaxMin 仍不平(评分器永久不触发/管线挂了)→强制平, 防裸奔到强平。
		// [必修①] 超时计时锚点统一 resolveEntryTime 口径(缓存读, 锁内零网络):
		//   fills 反推的真实开仓时刻优先; 旧码用 pos.EntryTime(导入/合成时刻) → 导入仓晚平。
		holdMin := now.Sub(e.entryTimeCachedOnly(pos)).Minutes()
		if pos.Closing {
			continue
		} // [P0-1 Fix] 跳过已处于Close流程的持仓, 防重复强平
		// [2026-09-29 UNH幽灵止盈修复] 未成交限价挂单不当持仓超时平仓:
		//   挂单记录 Filled=false, 交易所无仓位, 超时平仓只会走"OKX仓位已不存在"
		//   的清理路径刷垃圾日志(实测 UNH 12:12 [平仓]幽灵记录)。
		//   未成交单由 maker 超时 goroutine 200s 撤单兜底, 不归超时平仓管。
		if !pos.Filled {
			continue
		}
		// 动态持仓：高ATR短持仓（快进快出），低ATR长持仓（让利润奔跑）
		// [2026-09-17 P0 口径修复] 空单不做 ATR 分桶: 回测 aligned_rigid.py:571-574
		//   对空单是【固定 90 * HOLD_SCALE】(不分桶), 而此处原先对空单也按 ATR 分桶,
		//   导致高ATR空单兜底上限 30/50/90*0.75 与回测规格不符。
		holdMaxMin := e.holdMaxMinFor(pos) // [2026-10-21] HoldFixed(策略声明值)优先, 否则旧链(分桶→HOLD_SCALE→env)
		// [2026-11-30 A3] 超时值来源随单携带: 两分支日志此前共用「兜底上限」字样,
		//   ROBO 600/720 分叉排查只能靠时间戳倒推是哪条链生效。
		src := "回退链"
		if pos.HoldFixed && pos.HoldMaxMin > 0 {
			src = "策略声明值"
		}
		if holdMin >= float64(holdMaxMin) {
			cands = append(cands, timeoutCand{sym: sym, side: pos.Side, entry: pos.EntryPrice, holdMin: holdMin, holdMaxMin: holdMaxMin, lossExtend: pos.LossExtend, src: src})
		}
	}
	e.mu.Unlock()

	// 锁外逐个查价决策
	for _, c := range cands {
		px, perr := e.client.GetTickerPrice(c.sym)
		if perr != nil || px <= 0 {
			// [2026-09-18 fix A2] 取价失败不强平 — OCO SL 已在交易所侧兜底。
			// 原逻辑"保守强平"在 API 瞬时抖动时会误杀健康仓位+吃taker费。
			// 下一轮扫描会重试取价；若长时间不可用，OCO SL 兜底。
			continue
		}
		// [2026-09-25 1-4] 入场价为 0 时盈亏比是 ±Inf，不是"赚了"也不是"亏了"：
		//   空单 pnlPct = 1 - px/0 = -Inf → 命中下面的 <3.0 分支 → 被"亏损延长"
		//   逻辑按浮亏处理（LOSS_EXT_X 开启时可一路挽留到 4x 上限）。
		//   入场价坏掉不构成"继续持有"的理由 —— 超时本身就是平仓理由，直接落袋。
		if c.entry <= 0 {
			logInfo("executor", "[超时平仓] %s %s 持仓%.0f分钟>上限%dmin(%s)，入场价异常(%.8f)无法算盈亏 → 强制平",
				c.sym, c.side, c.holdMin, c.holdMaxMin, c.src, c.entry)
			go e.ClosePositionLimit(c.sym, fmt.Sprintf("超时平仓:兜底上限%dmin(%s,入场价异常)", c.holdMaxMin, c.src))
			continue
		}
		var pnlPct float64
		if c.side == "buy" {
			pnlPct = (px/c.entry - 1) * 100
		} else {
			pnlPct = (1 - px/c.entry) * 100
		}
		// [2026-11-03] 默认倍数见 defaultLossExtX(2.0 = 18h 上限); env LOSS_EXT_X 可覆盖(0=关闭)。
		//   作用范围: 只对 c.lossExtend=true 的仓(仅 lr_short)生效, 见 shouldExtendLossFor。
		extMult := defaultLossExtX
		// [2026-09-05 旧注] 那次是单窗口(08-18~08-28)扫描; 2026-11-03 已用 3 年 + 2026 + 近30天三窗口复核,
		//   过拟合嫌疑解除(①标签视野 90min 与 ③funding 未建模仍成立, 但 funding 对空头是收钱=偏保守)。
		if v := os.Getenv("LOSS_EXT_X"); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
				extMult = f
			}
		}
		if shouldExtendLossFor(c.lossExtend, extMult, pnlPct) {
			// [2026-09-05 亏损不超时+延长落袋门槛3%] 回测 exit_exp4-7(628580笔OOS 08-18~08-28):
			// 超时点浮亏仓延长至 4x dynHold, 恢复至 +3% 才落袋(门槛扫描 0.6~5.0, EV 峰值在 3.0):
			// EV 0.929→1.306(+40.6%), 总盈亏 563660→820809(+45.6% vs 线上), PF→12.146, WR→87.7。
			// 期间 SL/TP/盈利回撤/防裸奔全部照常; 4x 仍 <3% → 强制平(防裸奔兜底)。
			// 注: 门槛3.0与空单盈利回撤gate(3.0)对称; 多单gate为1.0但落袋门槛统一3.0(回测最优)。
			if c.holdMin < float64(c.holdMaxMin)*(1+extMult) {
				logInfo("executor", "[超时延长] %s %s 持仓%.0f分钟 现浮盈亏%.2f%% (<+3%%落袋线) → 延长持有(上限%d分钟/%.0fx)",
					c.sym, c.side, c.holdMin, pnlPct, int(float64(c.holdMaxMin)*(1+extMult)), 1+extMult)
				continue
			}
			logInfo("executor", "[超时平仓] %s %s 持仓%.0f分钟(续期上限%.0fx, %s) 现浮盈亏%.2f%% → 强制平(防裸奔)",
				c.sym, c.side, c.holdMin, 1+extMult, c.src, pnlPct)
			go e.ClosePositionLimit(c.sym, fmt.Sprintf("超时平仓:兜底上限%dmin(%s,%.0fx)", c.holdMaxMin, c.src, 1+extMult))
			continue
		}
		// 盈利>=3%: 按超时落袋
		// [2026-09-17] 补日志(原实现此处静默平仓, 事后无法区分兜底路径的触发上限)
		log.Printf("[超时平仓] %s %s 持仓%.0f分钟>上限%dmin(%s) 现浮盈亏%.2f%% → 强制平",
			c.sym, c.side, c.holdMin, c.holdMaxMin, c.src, pnlPct)
		go e.ClosePositionLimit(c.sym, fmt.Sprintf("超时平仓:兜底上限%dmin(%s)", c.holdMaxMin, c.src))
	}
}

// GetPositions 获取当前持仓（返回副本，线程安全）
func (e *Executor) GetPositions() map[string]*Position {
	e.mu.RLock()
	defer e.mu.RUnlock()
	result := make(map[string]*Position, len(e.positions))
	for k, v := range e.positions {
		// 深拷贝：复制值而非指针，防止外部修改影响内部状态
		cp := *v
		result[k] = &cp
	}
	return result
}

// GetShadowPositions 影子持仓快照(深拷贝)。[2026-11-24 分表] 影子仓不再在 e.positions 里,
// 面板/统计要单独取; 调用方拿到的是指向副本的指针, 改动不影响内部状态。
func (e *Executor) GetShadowPositions() map[string]*Position {
	e.mu.RLock()
	defer e.mu.RUnlock()
	result := make(map[string]*Position, len(e.shadowPos))
	for k, v := range e.shadowPos {
		if v == nil {
			continue
		}
		cp := *v
		result[k] = &cp
	}
	return result
}

// GetTotalMarginUsed 返回所有持仓锁定的保证金总和(用于总杠杆刹车)
// Position无Margin字段, 动态算: 保证金 = 持仓名义值/杠杆 = size×entryPrice×ctVal/leverage
func (e *Executor) GetTotalMarginUsed() float64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var total float64
	for _, v := range e.positions {
		// [2026-09-13 P0-3 审计修复] 原条件 `&& v.Filled` 把 maker 未成交挂单排除在刹车外:
		//   挂单存活最长120s跨多个扫描周期, 对杠杆刹车不可见 => 名义值可静默超限。
		//   未成交记录由 [maker超时]/placeOCO 120s 兜底清理, 存活期短; 计入是保守正确的
		//   (宁可高估已用保证金, 不可低估 —— 与 2216 行 ctVal 缺失的处理同一哲学)。
		if v.Leverage > 0 {
			// [P2-14] 优先持仓自带CtVal(纯内存): ctValOf冷缓存会在RLock下走网络冻结写者
			ctVal := v.CtVal
			if ctVal <= 0 {
				ctVal = e.ctValOf(v.Symbol)
			}
			if ctVal <= 0 {
				// [2026-09-12 P1修复] 原实现按 0 计入 -> 该仓保证金算成 0 -> 总杠杆刹车以为还有空间 -> 超开。
				// 改用持仓自带 CtVal 或 1.0 作保守估计(宁可高估已用保证金, 不可低估), 并告警。
				ctVal = 1.0 // v.CtVal已试过
				logInfo("executor", "[保证金告警] %s ctVal缺失(规格缓存失效?), 按 %.4f 保守估计(原按0计会低估已用保证金)", v.Symbol, ctVal)
			}
			// [P2复查] Size带符号(空单为负): 求和必须取绝对值, 否则空单抵减已用保证金
			total += math.Abs(v.Size) * v.EntryPrice * ctVal / float64(v.Leverage)
		}
	}
	return total
}

// GetPosition 获取单个持仓（返回副本，线程安全）
func (e *Executor) GetPosition(symbol string) *Position {
	e.mu.RLock()
	defer e.mu.RUnlock()
	v, ok := e.positions[symbol]
	if !ok || v == nil {
		return nil
	}
	// 深拷贝：复制值而非指针，防止外部修改影响内部状态
	cp := *v
	return &cp
}

// TrackExtremes [2026-11-28 P0 观测列] 维护持仓期最大浮盈/最大浮亏。纯函数, 只动这两个字段。
//
//	HighestPnl: 持仓明细日志展示 + TRAIL 判定共用(原有语义不变)。
//	LowestPnl: 只用于落库归因, 不参与任何出场判定。初值 0 → "从没浮亏过"恒 0。
//	返回是否创出浮盈新高(调用方据此决定要不要落盘/打日志)。
//	实盘 159 笔实测(2026-11-28): 曾跌破 -5% 的 27 笔胜率 36.4% 合计 -383.6U,
//	全程没跌破 -2% 的 90 笔胜率 97.4% 合计 +245.4U —— 这是判别力最强的观测值, 故抽成纯函数单测钉死。
func TrackExtremes(p *Position, pnlPct float64) (newHigh bool) {
	if p == nil {
		return false
	}
	// [2026-11-29 P3-3] 首个观测值起算, 不再拿 0 当初值。
	//   旧实现: 一笔【全程浮亏】的单 HighestPnl 恒为 0.00%, 面板/日志显示「最高 0.00%」
	//   被误读成「曾经打平过」—— 实际从没转正; 现在首值即真峰值, 该单会如实显示负值。
	//   恢复仓/手动仓例外: 它们的 HighestPnl 由 LoadHighestPnl 从 pos_stops 读回(非零),
	//   不能覆盖 —— 覆盖会让重启丢掉峰值, 进而让 TRAIL 交叉校验(engine/trail.go P3-2)误报。
	//   LowestPnl 保持「初值 0 = 从没浮亏过」的旧语义不动(见字段注释), 只修最高那一半。
	if !p.ExtremesInit {
		p.ExtremesInit = true
		if p.HighestPnl == 0 {
			p.HighestPnl = pnlPct
			return pnlPct > 0
		}
	}
	if pnlPct > p.HighestPnl {
		p.HighestPnl = pnlPct
		newHigh = true
	}
	if pnlPct < p.LowestPnl {
		p.LowestPnl = pnlPct
	}
	return newHigh
}

// SetEntryExecObs [2026-11-28 P0 观测列] 补写扫描层才知道的三个执行侧观测值(vol倍数/滞后/缓存龄)。
//
//	SigP/SigScore/DevBp 已在 OpenPosition 里从 sig 落好, 这里只补 executor 拿不到的三项。
//	返回是否写入成功 —— 持仓不在(开仓已回滚/被撤)时必须让调用方知道, 不许静默丢观测值
//	(本项目已三次踩「UpdatePositionField 静默不动作」: HighestPnl 两处 + trailStep)。
func (e *Executor) SetEntryExecObs(symbol string, volRatio, lagS, cacheAgeS float64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	pos, ok := e.positions[symbol]
	if !ok || pos == nil {
		return false
	}
	pos.VolRatio, pos.LagS, pos.CacheAgeS = volRatio, lagS, cacheAgeS
	return true
}

// UpdatePositionField 更新持仓字段（线程安全）
func (e *Executor) UpdatePositionField(symbol string, fn func(*Position)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if pos, ok := e.positions[symbol]; ok {
		fn(pos)
	}
}

// UpdateShadowPositionField [2026-11-24] 影子仓版的 UpdatePositionField。
//
//	分表后 e.positions 只装实盘仓, 影子在 e.shadowPos —— 原 UpdatePositionField 只查实盘表,
//	影子循环(engine_price.go 调 checkPositionPriceEx)写 HighestPnl 时全部落空,
//	于是影子的「最高浮盈」在面板/监控行恒为 0.00%(用户 2026-11-24 看到: 三笔全 0.00% 但现价是正的)。
func (e *Executor) UpdateShadowPositionField(symbol string, fn func(*Position)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if pos, ok := e.shadowPos[symbol]; ok {
		fn(pos)
	}
}

// IsClosing 检查持仓是否正在平仓中（读原始position的Closing标志，非副本）
// 用于checkPositionPrice等场景，防止多个goroutine同时触发平仓
func (e *Executor) IsClosing(symbol string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if pos, ok := e.positions[symbol]; ok {
		return pos.Closing
	}
	return false
}

// RiskStateSnapshot 风控门需要的持仓/冷却快照：一次加锁取全，避免逐币加锁。
//
// 为什么要它：risk.Pipeline 的 lossCooldownGate 读 st.Held 与 st.CdUntil
// （"already held" / "in cooldown"），这两个字段此前在 engine/v2_bridge.go
// 里写死成空 map —— 于是 config 里开着的 loss_cooldown 门永远放行，
// 实际等于没开。Held/CdUntil 必须从真实持仓与冷却表来，不能是常量。
//
// Held 包含未成交挂单：本地一有记录就不能再开第二张（同币同向重复开仓）。
// CdUntil 合并冷却与黑名单，取两者较晚的到期时刻（黑名单更久）。
func (e *Executor) RiskStateSnapshot() (held map[string]bool, cdUntil map[string]int64, lossStreak map[string]int, openCount int) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	held = make(map[string]bool, len(e.positions))
	for sym := range e.positions {
		held[sym] = true
	}
	openCount = len(e.positions)
	cdUntil = make(map[string]int64, len(e.cooldowns)+len(e.blacklist))
	put := func(m map[string]time.Time) {
		for sym, t := range m {
			ms := t.UnixMilli()
			if ms <= 0 {
				continue
			}
			if cur, ok := cdUntil[sym]; !ok || ms > cur {
				cdUntil[sym] = ms
			}
		}
	}
	put(e.cooldowns)
	put(e.blacklist)
	lossStreak = make(map[string]int, len(e.lossStreak))
	for sym, n := range e.lossStreak {
		lossStreak[sym] = n
	}
	return
}

// IsInCooldown 检查持仓是否在冷却中（平仓失败后的5分钟冷却）
func (e *Executor) IsInCooldown(symbol string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if t, ok := e.cooldowns[symbol]; ok && time.Now().Before(t) {
		return true
	}
	return false
}

// UpdateLastPPLog 更新盈利保护日志时间（写回原始position）
func (e *Executor) UpdateLastPPLog(symbol string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if pos, ok := e.positions[symbol]; ok {
		pos.LastPPLog = time.Now()
	}
}

// CleanExpired 清理过期的冷却和黑名单
func (e *Executor) CleanExpired() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	for sym, t := range e.cooldowns {
		if now.After(t) {
			delete(e.cooldowns, sym)
		}
	}
	for sym, t := range e.blacklist {
		if now.After(t) {
			delete(e.blacklist, sym)
		}
	}
	// [2026-08-18] 清理noPosRounds中已不在OKX持仓列表的币种（防map无限膨胀）
	for sym := range e.noPosRounds {
		if _, ok := e.positions[sym]; !ok {
			delete(e.noPosRounds, sym)
		}
	}
}

// IsCooldown 检查币种是否在冷却中
func (e *Executor) IsCooldown(symbol string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t, ok := e.cooldowns[symbol]; ok && time.Now().Before(t) {
		return true
	}
	if t, ok := e.blacklist[symbol]; ok && time.Now().Before(t) {
		return true
	}
	return false
}

// PrepareCooldownSnapshot 预提取冷却/黑名单快照（一次加锁，供scanCycle Phase 1无锁读取）
// [2026-08-18 Fix] 使用 atomic.Value 消除并发读写 data race
func (e *Executor) PrepareCooldownSnapshot() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	snap := make(map[string]bool)
	for sym, t := range e.cooldowns {
		if now.Before(t) {
			snap[sym] = true
		}
	}
	for sym, t := range e.blacklist {
		if now.Before(t) {
			snap[sym] = true
		}
	}
	e._cooldownSnap.Store(snap)
}

// IsCooldownFast 无锁检查冷却（使用PrepareCooldownSnapshot预提取的快照）
func (e *Executor) IsCooldownFast(symbol string) bool {
	v := e._cooldownSnap.Load()
	if v == nil {
		return false
	}
	snap, ok := v.(map[string]bool)
	if !ok {
		return false
	}
	return snap[symbol]
}

// SetClient 设置OKX客户端（模式切换用）。
// [2026-10-11 E组] demo↔live 切换 = 换账户: 旧账户 per-symbol 状态(持仓/冷却/黑名单/连亏/
// 最近平仓/maker冷却/记账指纹)必须整表清空, 否则渗入新账户(旧冷却误拦新账户开仓、
// 记账指纹误吞新账户首笔、旧持仓被记到新账户头上)。同模式重设(同账户重连/重启)不清。
func (e *Executor) SetClient(c *okx.Client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	oldDemo := e.client != nil && e.client.IsDemo()
	newDemo := c != nil && c.IsDemo()
	e.client = c
	if oldDemo != newDemo {
		// [2026-10-27] 清表时保留影子仓: 影子仓不属于任何交易所账户,
		//   demo/live 切换不该把只存在于本地的影子镜像删掉(否则仓位蒸发+保证金不释放)。
		kept := make(map[string]*Position, len(e.positions))
		for sym, p := range e.positions {
			if p != nil && p.Shadow {
				kept[sym] = p
			}
		}
		e.positions = kept
		e.cooldowns = make(map[string]time.Time)
		e.blacklist = make(map[string]time.Time)
		e.lossStreak = make(map[string]int)
		e._cooldownSnap.Store(map[string]bool{}) // 快照同步清, 防旧冷却经 IsCooldownFast 漏一轮
		e.recentClosesMu.Lock()
		e.recentCloses = make(map[string]int64)
		e.recentClosesMu.Unlock()
		e.makerFailMu.Lock()
		e.makerFailUntil = make(map[string]time.Time)
		e.makerFailMu.Unlock()
		e.recordedKeysMu.Lock()
		e.recordedKeys = make(map[string]int64)
		e.recordedKeysMu.Unlock()
		logWarn("executor", "账户切换, 状态已清(demo=%v→%v: 持仓/冷却/黑名单/连亏/最近平仓/maker冷却/记账指纹)", oldDemo, newDemo)
	}
}

// SetDB 设置交易记录数据库
// [P0-B1] risk_state.json 与 trades.db 同目录: db 在 NewExecutor 之后才注入,
// 首次 LoadRiskState 走的是 exe 目录兜底 → 挂载 db 后按权威目录再恢复一次(合并幂等)。
func (e *Executor) SetDB(db *TradeDB) {
	e.db = db
	e.LoadRiskState()
}

// SetVersion 设置当前引擎版本标识(写入trades.db区分版本数据)
func (e *Executor) SetVersion(v string) {
	e.Version = v
}

// SetCfgHash 设置配置指纹(模型+阈值+risk段的 sha256 前12位), 写入trades.db.
// [2026-09-14] 与 SetVersion 配合使用: 分析时按 (version, cfg_hash) 双键分组,
// 这样"同一份代码 + 不同模型/阈值/风控"会被正确切成不同的组。
func (e *Executor) SetCfgHash(h string) {
	e.CfgHash = h
}

// accountTag 当前下单客户端对应的 trades.account 取值.
// [2026-09-16] 统计一律按账户过滤, 避免 demo/live 混算.
func (e *Executor) accountTag() string {
	if e.client != nil && e.client.IsDemo() {
		return "demo"
	}
	return "live"
}

// GetTradeStats 获取交易统计 (按当前账户过滤)
func (e *Executor) GetTradeStats() (int, int, int, float64) {
	if e.db == nil {
		return 0, 0, 0, 0
	}
	total, wins, losses, pnl, gerr := e.db.GetTradeStats(e.accountTag())
	if gerr != nil {
		// [吞错清理] DB读取失败此前静默返回0值, 补上下文(操作名/账户), 返回值不变
		logWarn("executor", "[统计] GetTradeStats查询失败(account=%s): %v", e.accountTag(), gerr)
	}
	return total, wins, losses, pnl
}

// GetAdvancedStats 获取高级交易分析 (按当前账户过滤; profit_factor=标准总盈/总亏)
func (e *Executor) GetAdvancedStats() map[string]interface{} {
	if e.db == nil {
		return nil
	}
	stats, gerr := e.db.GetAdvancedStats(e.accountTag())
	if gerr != nil {
		// [吞错清理] DB读取失败此前静默返回nil, 补上下文(操作名/账户), 返回值不变
		logWarn("executor", "[统计] GetAdvancedStats查询失败(account=%s): %v", e.accountTag(), gerr)
	}
	return stats
}

// GetPendingCount 获取pending限价单数（本地计数，不调API）
func (e *Executor) GetPendingCount() int {
	return int(atomic.LoadInt32(&e.pendingCount))
}

// GetActiveCount 获取活跃仓位数（持仓数；同一把锁内原子返回）
// [2026-08-19 修复P2-1] 不再加 pendingCount：挂单记录已含在 positions 里，避免双重计数。
func (e *Executor) GetActiveCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.positions)
}

// GetRecentTrades 获取最近交易 (按当前账户过滤)
func (e *Executor) GetRecentTrades(limit int) []map[string]interface{} {
	if e.db == nil {
		return nil
	}
	trades, gerr := e.db.GetRecentTrades(limit, e.accountTag())
	if gerr != nil {
		// [吞错清理] DB读取失败此前静默返回nil, 补上下文(操作名/账户/limit), 返回值不变
		logWarn("executor", "[统计] GetRecentTrades查询失败(account=%s limit=%d): %v", e.accountTag(), limit, gerr)
	}
	return trades
}

// AddBlacklist 加入黑名单
func (e *Executor) AddBlacklist(symbol string, duration time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.setBlacklistLocked(symbol, duration)
}

// closeLogAsync 异步推送平仓日志回调(与 go e.onCloseSync() 同款惯例)。
// [2026-11-20 P0-1 死锁修复] 原 10 处同步 e.onCloseLog(...) 会在 executor.e.mu 持锁段
// (settleVanishedPosLocked 等)内进入 addLog(engine.e.mu), 与 GetStatus
// (engine.e.mu → executor.GetPositions) 构成锁序环 → 平仓补记撞上 /api/status 轮询
// 即双向永久死锁(全冻结只能重启)。改为 go 异步发, 断开锁链。
// onCloseLog 只在构造期经 SetOnCloseLog 绑定一次后只读, goroutine 内取用安全。
func (e *Executor) closeLogAsync(msg string) {
	if e.onCloseLog != nil {
		go e.onCloseLog(msg)
	}
}

// SetOnCloseSync 设置平仓后回调
func (e *Executor) SetOnCloseSync(fn func()) {
	e.onCloseSync = fn
}

// SetOnCloseLog 设置平仓日志回调
func (e *Executor) SetOnCloseLog(fn func(string)) {
	e.onCloseLog = fn
}

// ClearPositions 清空所有本地持仓记录（启动时用，防止幽灵持仓）
func (e *Executor) ClearPositions() {
	e.mu.Lock()
	defer e.mu.Unlock()
	// [2026-10-27 影子仓不参与启动清理] 这里清的是"OKX 已无仓但本地还留着的幽灵记录";
	// 影子仓只存在本地镜像, 交易所从来就没有它们, 清了就是凭空蒸发:
	// 实测启动顺序 = RestoreShadowPositions(装回2仓) → 本函数(清空) → 扫描重新开仓,
	// 于是"重启后仓位消失+重新开仓+保证金累加+持仓时间重置"同时发生。
	next := make(map[string]*Position, len(e.positions))
	kept := 0
	for sym, p := range e.positions {
		if p != nil && p.Shadow {
			next[sym] = p
			kept++
		}
	}
	count := len(e.positions) - kept
	e.positions = next
	if count > 0 {
		logInfo("executor", "[同步] 清空%d个本地持仓记录(保留影子仓 %d 个)", count, kept)
	}
}

// [10-09 重启重复开仓根治] 同步未知窗口: 启动时 GetPositions 20s 超时逃生门放行后,
// e.positions 是空表 → "已有持仓"检查形同虚设 → 同币重复开仓(15:14 EWZ 二仓实锤)。
// 窗口内每笔开仓前查一次 OKX 真仓, 有仓/查不到一律拒开(fail-closed)。
var _posSyncUnknown int32
var _posSyncUnknownAt int64 // [10-22] 窗口起点(unix nano), 关窗时算持续时长
var _posSyncBlocked int64   // [10-22] 窗口内拒开笔数, 关窗时汇报

func (e *Executor) SetPosSyncUnknown(v bool) {
	if v {
		if atomic.LoadInt32(&_posSyncUnknown) == 0 {
			atomic.StoreInt64(&_posSyncUnknownAt, time.Now().UnixNano())
			atomic.StoreInt64(&_posSyncBlocked, 0)
		}
		atomic.StoreInt32(&_posSyncUnknown, 1)
	} else {
		atomic.StoreInt32(&_posSyncUnknown, 0)
		atomic.StoreInt64(&_posSyncUnknownAt, 0)
	}
}

// followupSyncDelay [2026-11-29 A1] 首轮防抖后的复核间隔。
// 选 4 秒: 足够拉开两次独立采样(避免同一瞬间的 API 抖动被重复采到), 又远小于常规 30s 周期。
// var 而非 const: 单测要把间隔压到 1ms 才不用真等 4 秒。
var followupSyncDelay = 4 * time.Second

// tryTakeFollowupSlot 尝试占用复核轮槽位(合并重复派发)。返回 true = 本次由我派发。
func (e *Executor) tryTakeFollowupSlot() bool {
	return atomic.CompareAndSwapInt32(&e.syncFollowBusy, 0, 1)
}

// releaseFollowupSlot 释放复核轮槽位(复核轮结束时必须调, 否则后续防抖永不派发)。
func (e *Executor) releaseFollowupSlot() {
	atomic.StoreInt32(&e.syncFollowBusy, 0)
}

// scheduleFollowupSync [2026-11-29 A1] 首轮防抖命中后 4 秒补跑一轮 SyncFromOKX。
//
//	为什么补跑整轮而不是复制删除/补记逻辑: 第二轮的 noPosRounds 已=1, 会走完全同一条
//	被 2026-11-20 幽灵仓事故验证过的路径(删除 + recordTrade 补记), 这里只改"等 31 秒"→"等 4 秒",
//	不改任何判定语义。
//	并发安全: SyncFromOKX 入口有 _syncFlight singleflight, 并发调用共享同一轮结果,
//	不会并发写 e.positions。CAS 只用于合并重复派发(一轮同步里多个币命中防抖 → 只补跑一次)。
//	实证动机: GRVT 2026-11-29 03:23:17 同步已判"OKX查无此仓", 03:23:50 才落账,
//	中间 33 秒面板报 -12.62%(真实 -11.23%)且床位被已平仓位占着。
func (e *Executor) scheduleFollowupSync(n int) {
	if !e.tryTakeFollowupSlot() {
		return
	}
	go func() {
		defer e.releaseFollowupSlot()
		defer func() {
			if r := recover(); r != nil {
				buf := make([]byte, 4096)
				m := runtime.Stack(buf, false)
				logError("executor", "[PANIC-goroutine] 防抖复核轮 %v\n%s", r, buf[:m])
			}
		}()
		time.Sleep(followupSyncDelay)
		logInfo("executor", "[同步] 首轮防抖复核: %d 个币 4s 后补跑一轮(第二采样确认)", n)
		if err := e.SyncFromOKX(); err != nil {
			logWarn("executor", "[同步] 防抖复核轮失败: %v (回落常规 30s 周期)", err)
		}
	}()
}

// [P2-④] SyncFromOKX 三路并发 singleflight: 启动同步(engine_core)/主循环 30s 周期同步/
// 看门狗补同步 + handlers 平仓后补同步会并发打进来, 每路都拉全量持仓做 diff/写库/补挂,
// 并发时同一批仓位互相踩(重复销账/重复补挂/并发写 e.positions)且白耗私有限流。
// 收敛为经典 singleflight: 并发调用共享同一次执行的结果。
// 与 engine 侧 _syncingPos CAS(直接跳过)不同: 启动路径(P0-C2)需要真实 err 判定
// SetPosSyncUnknown, 跳过会假报成功 —— 迟到者必须拿到在途那次的真实结果。
var _syncFlight struct {
	mu   sync.Mutex
	busy bool
	done chan struct{} // busy 期间非 nil; close 表示本轮结束
	err  error         // 本轮结果, close(done) 前写入
}

// SyncFromOKX 从OKX同步持仓状态(并发入口收敛, 见 _syncFlight)
func (e *Executor) SyncFromOKX() error {
	_syncFlight.mu.Lock()
	if _syncFlight.busy {
		done := _syncFlight.done
		_syncFlight.mu.Unlock()
		<-done // 已有同步在途: 等它跑完共享结果, 不再并发跑第二份
		_syncFlight.mu.Lock()
		err := _syncFlight.err
		_syncFlight.mu.Unlock()
		return err
	}
	_syncFlight.busy = true
	_syncFlight.err = nil
	done := make(chan struct{})
	_syncFlight.done = done
	_syncFlight.mu.Unlock()

	var err error
	defer func() { // 无论正常返回还是 panic 都放行等待者(防 busy 永久卡死)
		_syncFlight.mu.Lock()
		_syncFlight.err = err
		_syncFlight.busy = false
		close(done)
		_syncFlight.mu.Unlock()
	}()
	err = e.syncFromOKXOnce()
	return err
}

// syncFromOKXOnce 原 SyncFromOKX 主体(单次执行; 并发收敛由 SyncFromOKX 入口负责)
// ghostSymsFrom 判定哪些本地仓位是"幽灵仓"(交易所查不到的本地记录)。
//
// [2026-10-27 影子仓不是幽灵] 影子仓(Shadow=true)只存在于本地镜像, 交易所永远查不到;
// 旧实现把本地所有不在 OKX 的币都当幽灵仓删掉, 于是影子仓会在下一次同步时凭空消失:
//
//	① 仓位没了但 6h 超时/止损/止盈全部失效(不会再有平仓日志, 用户只看到"仨变俩")
//	② shadowMarginUsed 不释放 → 每重启/每同步累积一次, 实测 2 仓真实占用 $208 显示 $748
//	③ 重新开仓时 FilledAt 变成当前时刻 → 持仓时间重置
//
// 因此: 影子仓一律不参与幽灵判定。
func ghostSymsFrom(local map[string]*Position, okxSyms map[string]bool) map[string]bool {
	out := make(map[string]bool)
	for sym, p := range local {
		if p != nil && p.Shadow {
			continue // 影子仓不可能是幽灵仓
		}
		if !okxSyms[sym] {
			out[sym] = true
		}
	}
	return out
}

func (e *Executor) syncFromOKXOnce() error {
	positions, err := e.client.GetPositions("SWAP")
	if err != nil {
		logError("executor", "[同步] 获取OKX持仓失败: %v", err)
		return err
	}
	// [10-24 日志治理] 与下一行"从OKX同步N个持仓"重复, 降 DEBUG 避免每次同步打两行
	logDebug("executor", "[同步] OKX返回%d个持仓", len(positions))
	// [2026-10-26 纯影子] 观察模式: 只读, 绝不导入本地仓/不补挂OCO/不改保证金(用户要求"只跑影子记录, 不进行任何操作")
	if observeOnly.Load() {
		// [2026-10-26 日志降噪] 只在持仓个数变化时打一条(原每 30s 一条 WARN, 51 分钟 95 条噪音)
		if n := int64(len(positions)); atomic.LoadInt64(&e.shadowLastSyncN) != n {
			atomic.StoreInt64(&e.shadowLastSyncN, n)
			if n > 0 {
				// [2026-11-20 P1-11] 观察模式下存在真实持仓 = live→observe 切换遗留的在途仓:
				// ClosePosition/超时/TRAIL/看门狗/滑点平仓全部 observe 短路, 只剩交易所侧
				// OCO 兜底 —— 必须醒目告警(旧实现只记数, 失管无痕)。
				logError("executor", "[观察模式·在途真实仓] OKX有 %d 个真实持仓但引擎处于观察模式: 引擎侧超时/TRAIL/看门狗监控全部停用, 仅交易所OCO兜底!请人工处置(手动平仓或切回实盘)", n)
			} else {
				logInfo("executor", "[影子·只读同步] 观察模式: OKX持仓 %d 个(仅记录, 不导入本地表/不挂OCO/不动保证金与杠杆)", n)
			}
		}
		return nil
	}

	// 先收集OKX上的symbol集合（不持锁）
	okxSyms := make(map[string]bool)
	for _, p := range positions {
		if p.Symbol != "" {
			okxSyms[p.Symbol] = true
		}
	}

	// 找出需要检查pending的symbol（不持锁，调API）
	ghostSyms := make(map[string]bool)
	e.mu.RLock()
	ghostSyms = ghostSymsFrom(e.positions, okxSyms)
	e.mu.RUnlock()

	// API调用在锁外完成
	pendingSyms := make(map[string]bool)
	for sym := range ghostSyms {
		if pending, pErr := e.client.GetPendingLimitOrders(sym); pErr == nil && len(pending) > 0 {
			pendingSyms[sym] = true
		}
	}

	// === 锁外预取网络数据（避免持锁调用API冻结执行器）===
	// 1) 幽灵持仓补记：对本地Filled且EntryPrice>0的, 预先调reconcileByFills+GetTickerPrice拿真实平仓价
	type ghostReconcile struct {
		sym        string
		side       string
		entryPrice float64
		exitPx     float64    // 尽力而为的平仓价: fills成交价 > ticker现价 > 入价兜底
		exitTs     time.Time  // fills 真实平仓时刻(fillOk 时有效) — 落库 exit_time 用
		fillOk     bool       // exitPx 来自真实成交记录
		tickerOk   bool       // exitPx 来自 ticker 兜底(现价≈平仓价, Sync 30s一轮)
		fills      []okx.Fill // [必修③] 预取阶段已拿的成交快照, 随补记传入记账(锁内零网络)
	}
	// [2026-09-28 记账漏洞修复] 预取范围扩大, 覆盖三条此前零记账的删除路径:
	//   ① 原幽灵仓(OKX无仓位+本地有记录);
	//   ② OKX 返回 size=0 行(疑似已平)的本地持仓 —— "连续2轮 size=0 确认平仓"分支
	//      此前只 delete 不记账(09-28 微止损单全丢的主嫌: OKX 平仓后短暂返回 0 仓位行,
	//      symbol 仍在 okxSyms 里 → 不走幽灵补记 → 记录被删且 trades.db 零行);
	//   ③ 本地未标 Filled 的挂单记录(限价单成交+止损在两次同步间隙内走完 →
	//      无任何平仓链路会记账)。
	zeroSizeSyms := make(map[string]bool)
	for _, p := range positions {
		if p.Symbol != "" && p.Size == 0 && p.Pos == 0 {
			zeroSizeSyms[p.Symbol] = true
		}
	}
	var toReconcile []ghostReconcile
	e.mu.RLock()
	for sym := range ghostSyms {
		lp := e.positions[sym]
		if lp != nil && lp.EntryPrice > 0 {
			toReconcile = append(toReconcile, ghostReconcile{sym: sym, side: lp.Side, entryPrice: lp.EntryPrice})
		}
	}
	for sym := range zeroSizeSyms {
		lp := e.positions[sym]
		if lp != nil && lp.EntryPrice > 0 {
			toReconcile = append(toReconcile, ghostReconcile{sym: sym, side: lp.Side, entryPrice: lp.EntryPrice})
		}
	}
	e.mu.RUnlock()
	// 在锁外执行网络查询(含reconcileByFills内部的Sleep+GetFills)
	for i := range toReconcile {
		r := &toReconcile[i]
		// 构造临时Position供reconcileByFills使用(它只读Side/EntryPrice/Symbol)
		tmp := &Position{Symbol: r.sym, Side: r.side, EntryPrice: r.entryPrice}
		// [必修③] fills 只在这里查一次: 快照存 r.fills, 随补记传入记账路径(锁内零网络)。
		time.Sleep(1 * time.Second) // 等 OKX 把 OCO/强平成交落库(常延迟, 原在 reconcileByFillsTS 内)
		fills, fErr := e.fetchFills(r.sym, 100)
		if fErr == nil {
			r.fills = fills
		}
		exitPx, exitTs, ok := selectExitForSettle(r.fills, tmp, time.Now().UnixMilli())
		if ok {
			r.exitPx = exitPx
			r.exitTs = exitTs
			r.fillOk = true
			continue
		}
		// [2026-08-19 修复P2-3] reconcile 查不到(限流/未落库)时：
		// 优先用当前 ticker 价(Sync每30s跑一次, 现价≈平仓价, 比拿入价记0盈亏更接近真实)，
		// ticker 也拿不到才退化为入价(记0盈亏)。旧注释写"记为0盈亏"但实现已用ticker，
		// 注释与代码不符，现已对齐。
		if px, perr := e.client.GetTickerPrice(r.sym); perr == nil && px > 0 {
			r.exitPx = px
			r.tickerOk = true
		} else {
			r.exitPx = r.entryPrice
		}
	}

	// 2) 新持仓导入需要的ctVal(锁外查, 冷缓存走网络)
	ctValCache := make(map[string]float64)
	for _, p := range positions {
		if p.Symbol != "" && p.Size != 0 {
			ctValCache[p.Symbol] = e.ctValOf(p.Symbol)
		}
	}

	// 3) [2026-09-28 entry_time 修复] 待导入仓位/近似入场时间的仓位, 锁外预取 fills 反推真实开仓时刻。
	//    原实现 entryTime := time.Now() → trades.db 的 entry_time 是同步/重启时刻而非真实开仓
	//    (实测 KIOXIA/ONE/GRAM/GRT DB 记 22:38 开仓, engine.log 实际 16:19/17:18/17:19/19:01)。
	//    Fill.Timestamp 是唯一真实来源; 查不到才退回合成时间并标 EntryTimeApprox。
	entryTimes := make(map[string]time.Time)
	for _, p := range positions {
		if p.Symbol == "" {
			continue
		}
		e.mu.RLock()
		lp := e.positions[p.Symbol]
		e.mu.RUnlock()
		if lp != nil && !lp.EntryTimeApprox && !lp.EntryTime.IsZero() {
			continue // 本地开仓链路记录的 EntryTime 可信, 不需要反推
		}
		anchor := time.Now()
		side := "buy"
		entryPx := p.AvgPrice
		if p.Pos < 0 || p.Size < 0 {
			side = "sell"
		}
		if lp != nil {
			if lp.Side != "" {
				side = lp.Side
			}
			if lp.EntryPrice > 0 {
				entryPx = lp.EntryPrice
			}
			if !lp.EntryTime.IsZero() {
				anchor = lp.EntryTime
			}
		}
		if fills, fErr := e.client.GetFills(p.Symbol, 100); fErr == nil {
			if t, ok := pickEntryFillTime(fills, p.Symbol, side, entryPx, anchor, true); ok {
				entryTimes[p.Symbol] = t
			}
		}
	}

	// 4) [P2 持锁段网络IO移出锁外] 新持仓导入(恢复仓)所需的网络数据, 原先全在
	//    e.mu.Lock() 之后的导入分支里调(GetTickerPrice / GetAllPendingProtectAlgos /
	//    clampSLToLiquidation→GetMMR), 持锁做网络往返会把全局锁压住数秒,
	//    开仓/看门狗/ClosePosition/前端全部冻结。改为锁外按 symbol 预取, 锁内纯内存应用。
	type importPrep struct {
		avgPx       float64 // OKX 返回的 AvgPrice 原值(告警日志用)
		entry       float64 // 入场价: AvgPrice>0 用之, 否则 ticker 兜底(0=都取不到)
		entryFromTk bool    // entry 来自 ticker 兜底
		tickerErr   error   // ticker 查询错误(entry<=0 且取不到现价时打日志用)
		curPx       float64 // ticker 现价(0=取不到), TP 侧越界校验用
		slPct       float64 // SL%: OKX 保护单反查成功用之, 否则 config 默认
		tpPct       float64
		fromAlgo    bool // 命中 OKX 保护单反查(对应原循环的 break 点)
	}
	// 一次网络调用拿全部保护单, 供所有恢复仓反查 SL/TP(原实现每仓各查一次)
	allAlgos, allAlgosErr := e.client.GetAllPendingProtectAlgos()
	if allAlgosErr != nil {
		logError("executor", "[同步] 查挂起保护单失败(%v), 恢复仓用 config 默认 SL/TP", allAlgosErr)
	}
	importPreps := make(map[string]importPrep, len(positions))
	for _, p := range positions {
		if p.Symbol == "" {
			continue
		}
		prep := importPrep{avgPx: p.AvgPrice, entry: p.AvgPrice, slPct: e.defaultSLPct, tpPct: e.defaultTPPct}
		if cp, tErr := e.client.GetTickerPrice(p.Symbol); tErr == nil && cp > 0 {
			prep.curPx = cp
		} else {
			prep.tickerErr = tErr
		}
		if prep.entry <= 0 && prep.curPx > 0 {
			prep.entry = prep.curPx
			prep.entryFromTk = true
		}
		slOK, tpOK := false, false
		if prep.entry > 0 && allAlgosErr == nil {
			// [2026-10-11 P1 孤儿保护单] 认领前四重校验(方向/张数±25%/触发价带/年代):
			//   命中 instId 但校验不过 = 孤儿旧单, 不得置 fromAlgo 认领它,
			//   按"无保护单"走 per-leg 兜底几何(校验过的合法行才认领)。
			posSide := "buy"
			if p.Pos < 0 || p.Size < 0 {
				posSide = "sell"
			}
			posSz := math.Abs(p.Size)
			if posSz == 0 {
				posSz = math.Abs(float64(p.Pos))
			}
			// 开仓时刻用于④年代校验: fills 反推值优先, 其次本地可信 EntryTime, 都无=不可验
			openT, hasOpen := entryTimes[p.Symbol]
			if !hasOpen {
				e.mu.RLock()
				if lp := e.positions[p.Symbol]; lp != nil && !lp.EntryTime.IsZero() && !lp.EntryTimeApprox {
					openT = lp.EntryTime
					hasOpen = true
				}
				e.mu.RUnlock()
			}
			if !hasOpen {
				openT = time.Time{}
			}
			for _, a := range allAlgos {
				if fmt.Sprint(a["instId"]) != p.Symbol {
					continue
				}
				if !ValidProtectAlgo(a, posSide, posSz, prep.entry, openT) {
					logWarn("executor", "[同步] %s 保护单校验不过(疑孤儿单: 方向/张数/价带/年代), 不认领, 走兜底几何", p.Symbol)
					continue
				}
				if v, ok := a["slTriggerPx"].(string); ok {
					if slPx, e1 := strconv.ParseFloat(v, 64); e1 == nil && slPx > 0 {
						prep.slPct = math.Abs(prep.entry-slPx) / prep.entry * 100
						slOK = true
					}
				}
				if v, ok := a["tpTriggerPx"].(string); ok {
					if tpPx, e2 := strconv.ParseFloat(v, 64); e2 == nil && tpPx > 0 {
						prep.tpPct = math.Abs(tpPx-prep.entry) / prep.entry * 100
						tpOK = true
					}
				}
				prep.fromAlgo = true
				break
			}
		}
		// [2026-10-11 P0-2尾] 任一腿拿不到真实触发价(反查全miss、或命中但该腿字段缺失/解析失败),
		//   该腿换策略上限几何 SL=8%/TP=24% —— 绝不回落 config 默认 2%/3% 假几何
		//   (TIA假止损-3.82U / MAGIC假止盈大鱼收小鱼 的出生地; 单侧缺失是旧修复的盲区:
		//   只要 fromAlgo=true 旧代码就跳过兜底, 单腿保留 2%/3%)。pos_stops 命中时导入块仍会覆盖。
		fbSL, fbTP := importFallbackStopsPct()
		if !slOK {
			prep.slPct = fbSL
		}
		if !tpOK {
			prep.tpPct = fbTP
		}
		// [2026-10-11 铁律①止损不收窄] 恢复仓强平钳块整块废止(旧: liqDist<=0 塞 0.5% 贴身止损
		//   / liqDist>0 收窄目标几何 —— TIA假止损-3.82U 同类, 止损被外部因素改窄)。
		//   止损 = 回测目标值(或兜底 8%/24%)照挂; 强平距放不下由本路径 OCO goroutine 成功后
		//   EnsureStopMargin 加保证金/降杠杆把强平线推远(锁外), 绝不平仓、绝不改窄。
		//   liqDist<=0 = 强平线贴着止损: logError 告警不猜, 不塞 0.5% 贴身止损。
		if lev := int(p.Leverage); lev > 0 {
			mmr := e.client.GetMMR(p.Symbol, p.Size) // [2026-10-11] 按真实张数取分层mmr
			liqDist := (1.0/float64(lev) - mmr) * 100
			if liqDist <= 0 {
				logError("executor", "[同步告警] %s %dx 理论强平距%.3f%%<=0(mmr=%.3f%%): 止损%.3f%%照挂原值不收窄, "+
					"由 EnsureStopMargin 加保证金/降杠杆推远强平线, 绝不塞0.5%%贴身止损",
					p.Symbol, lev, liqDist, mmr*100, prep.slPct)
			}
		}
		importPreps[p.Symbol] = prep
	}

	// === 持锁应用（纯内存读写，不调网络）===
	e.mu.Lock()
	// [2026-11-29 A1] 首轮防抖命中 → 4 秒后补跑一轮同步(见 scheduleFollowupSync)。
	//   旧行为: 必须等下一个 30s 周期(实测间隔 31s)才做第二采样 → 面板白报假亏损、
	//   床位空占、期间还可能对已平仓位发平仓单(GRVT 2026-11-29 03:23 实测 33 秒)。
	//   defer 顺序: 本 defer 先注册、Unlock 后注册 → LIFO 下 Unlock 先执行, 本 defer 不持锁。
	var followSyms []string
	defer func() {
		if len(followSyms) > 0 {
			e.scheduleFollowupSync(len(followSyms))
		}
	}()
	defer e.mu.Unlock()

	// 删除幽灵持仓（包括有pending限价单的）
	// ⚠️ 旧逻辑会"保护"有pending限价单的本地持仓，导致：
	//   OKX返回N个 + 本地pending1个 = positions膨胀到N+1 → 超过max_positions(当前5)
	//   placeOCO goroutine 自己会处理pending订单（成交→sync下次补回, 超时→删除）
	//
	// 但如果 placeOCO goroutine 还在运行（OCOManaging==true），不能删：
	// 删了会导致 placeOCO 的身份校验（cur != myPos）失败→OCO被放弃→
	// 已成交的仓位变成裸仓→重复开仓→堆积→强平（实测 ACU 10:14~11:03 堆了4个被强平）。
	//
	// [2026-08-18 Fix] OCOManaging超时保护：若placeOCO goroutine因panic退出但OCOManaging仍true，
	// 或goroutine卡死超过3分钟仍未完成，强制清除标记并删本地记录，防止幽灵持仓永久残留。
	const ocoManagingTimeout = 3 * time.Minute
	if e.noPosRounds == nil { // 防御: 不经 NewExecutor 构造的实例(含单测)也安全
		e.noPosRounds = make(map[string]int)
	}
	for sym := range ghostSyms {
		localPos := e.positions[sym]
		if localPos != nil && localPos.OCOManaging {
			// 检查是否超时：从EntryTime起算超过3分钟
			if time.Since(localPos.EntryTime) > ocoManagingTimeout {
				logWarn("executor", "[同步] %s OCOManaging超过%v未清除，强制清理（疑似placeOCO goroutine异常退出）", sym, ocoManagingTimeout)
				localPos.OCOManaging = false
				e.noPosRounds[sym] = 1 // 3分钟超时已是最强确认, 免再等一轮防抖
				// fallthrough to delete below
			} else {
				logWarn("executor", "[同步] %s placeOCO运行中，跳过不删", sym)
				continue
			}
		}
		// [P2 幽灵清理两轮防抖] OKX 查无此仓先计数保留, 连续2轮都查无才删。
		// GetPositions 偶发抖动/限流会把还在的仓漏报, 单轮删除会把真实持仓当幽灵销账
		// (Filled 仓被误记"OKX端强平/OCO触发"+误删 → 平仓链路全失效/重复开仓)。
		// Filled 仓绝不单轮删; 与 size=0 分支共用 noPosRounds 计数(同为"OKX无仓"证据)。
		if localPos != nil && e.noPosRounds[sym] < 1 {
			e.noPosRounds[sym]++
			followSyms = append(followSyms, sym) // [2026-11-29 A1] 交给 4s 复核轮做第二采样
			if localPos.Filled {
				logWarn("executor", "[同步] %s OKX查无此仓但本地Filled(首轮防抖,绝不单轮删), 保留下一轮确认", sym)
			} else {
				logInfo("executor", "[同步] %s OKX查无此仓(首轮防抖), 保留本地记录待下一轮确认", sym)
			}
			continue
		}
		if pendingSyms[sym] {
			logInfo("executor", "[同步] %s 有pending限价单但OKX无仓位，删除本地记录(由placeOCO处理)", sym)
			e.retirePos(sym)
			e.noPosRounds[sym] = 0
			continue
		}
		// 本地已成交(Filled)的持仓，OKX端却没了 → 被强平/止损/OCO触发平掉了。
		// 引擎自己没调 ClosePosition（OCO 是OKX端触发，不走引擎平仓链），
		// 不补记会导致真实亏损永远不入账，trades.db 与实盘权益脱节，
		// 并让组合回撤熔断被「真实回撤」误触发（实测 VIRTUAL/INTW 强平漏记，
		// $19.94→$14.40 的差额全是这类隐形单）。
		if localPos != nil && localPos.Filled {
			// 真实平仓价已在锁外预取(存入toReconcile), 这里只做补记(写DB不持锁安全)
			// [2026-09-28 记账漏洞修复] 统一走 settleVanishedPos: 查不到可信平仓价时
			// 写 PENDING_RECONCILE 占位行, 不再"不记账"整笔丢失。
			var r0 *ghostReconcile
			for i := range toReconcile {
				if toReconcile[i].sym == sym {
					r0 = &toReconcile[i]
					break
				}
			}
			if r0 != nil {
				// [P1-③] tickerOk 不算真实平仓价: 现价≠平仓价, 进真账会污染盈亏统计,
				// 按"成交价未知"走 PENDING_RECONCILE 占位行(exit_price=0, 不进统计)。
				e.settleVanishedPosLocked(localPos, r0.exitPx, r0.exitTs, r0.fillOk, "OKX端强平/OCO触发(同步补记)", withPrefill(r0.fills, true))
			} else {
				e.recordPendingLocked(localPos, "OKX端强平/OCO触发(同步补记)")
			}
		} else if localPos != nil {
			// [2026-09-28 记账漏洞修复] 本地未确认成交(!Filled)的记录也是平仓路径:
			// 限价单成交+微止损在两次同步间隙内走完 → 没有任何平仓链路会记账
			// (09-28 TTMI/APD/BX 微止损单全丢的主嫌之一)。
			// 只有 fills 查到真实平仓成交才落账; 查不到=挂单被撤/从未成交, 不留假行。
			var r0 *ghostReconcile
			for i := range toReconcile {
				if toReconcile[i].sym == sym {
					r0 = &toReconcile[i]
					break
				}
			}
			if r0 != nil && r0.fillOk {
				logInfo("executor", "[同步] %s 本地未标Filled但fills确认成交且已平, 按fills补记", sym)
				e.settleVanishedPosLocked(localPos, r0.exitPx, r0.exitTs, true, "OKX端已平(未确认成交,按fills补记)", withPrefill(r0.fills, true))
			} else {
				logInfo("executor", "[同步] 清除幽灵持仓(未确认成交,无fills): %s", sym)
			}
		}
		// [2026-08-19 修复P2-4] 幽灵清理（含补记平仓）后必须加黑名单30分钟。
		// 旧代码只 delete 不设冷却/黑名单 → SL 刚止损完，同一币下一轮 scanCycle
		// 立即反手重开（BEAT 实测8秒反手两亏）。ClosePosition 路径修过，
		// SyncFromOKX 这条路径漏了。
		e.setBlacklistLocked(sym, 30*time.Minute)
		e.retirePos(sym)
		e.noPosRounds[sym] = 0 // 记录已删, 防抖计数归零(下次新记录从首轮重新数)
	}

	for _, p := range positions {
		if p.Symbol == "" {
			continue
		}
		// [2026-08-15 修复] net模式持仓方向/张数兜底:
		// OKX对活跃持仓偶发返回 posSz=null(posSz,string→0)，方向信息在 pos 字段(pos=-2=空2张)。
		// 旧逻辑只靠 p.Size(<0→sell) 判断，posSz=null 时 Size=0 走"防抖删除"分支 → 误删成失明(PIEVERSE实证)。
		// 新逻辑: 优先用 p.Pos 定方向，张数 = abs(posSz) 缺失时用 abs(pos) 兜底。
		side := "buy"
		effSize := math.Abs(p.Size)
		if p.Pos != 0 {
			// net模式真实持仓: 方向看 pos 符号, 张数优先 posSz, 缺失用 pos 兜底
			if p.Pos < 0 {
				side = "sell"
			}
			if effSize == 0 {
				effSize = math.Abs(float64(p.Pos))
			}
		} else if p.Size < 0 {
			side = "sell"
		} else if p.Size == 0 {
			// pos==0 且 size==0: 偶发查询抖动(AVNT实证)，走防抖不立即删
			if lp, ok := e.positions[p.Symbol]; ok {
				if e.noPosRounds[p.Symbol] < 1 {
					e.noPosRounds[p.Symbol]++
					logInfo("executor", "[同步] %s OKX返回size=0(首轮, 暂保留本地记录防抖动)", p.Symbol)
				} else {
					logInfo("executor", "[同步] %s 连续2轮OKX返回size=0，确认平仓, 删除本地记录", p.Symbol)
					// [2026-09-28 记账漏洞修复] "确认平仓+删记录"就是平仓路径, 此前零记账:
					// symbol 还在 okxSyms 里 → 不走幽灵补记 → trades.db 整笔丢失
					// (09-28 微止损单 TTMI/APD/BX 全丢的主嫌)。统一销账: 有 fills 真实
					// 成交价按真实盈亏落库, 否则写 PENDING_RECONCILE 占位行。
					var r0 *ghostReconcile
					for i := range toReconcile {
						if toReconcile[i].sym == p.Symbol {
							r0 = &toReconcile[i]
							break
						}
					}
					if r0 != nil {
						e.settleVanishedPosLocked(lp, r0.exitPx, r0.exitTs, r0.fillOk, "OKX返回size=0确认平仓(同步补记)", withPrefill(r0.fills, true))
					} else {
						e.recordPendingLocked(lp, "OKX返回size=0确认平仓(同步补记)")
					}
					e.retirePos(p.Symbol)
					e.noPosRounds[p.Symbol] = 0 // 记录已删, 防抖计数归零
				}
			}
			continue
		}

		// 已有本地持仓：只更新 Size，保留本地 SL/TP/EntryTime/HighestPnl/Trailing
		// （SyncFromOKX 会用 config 默认 SL/TP 覆盖信号的 SL/TP，是已知 bug）
		if existing, ok := e.positions[p.Symbol]; ok {
			existing.Size = effSize
			e.noPosRounds[p.Symbol] = 0 // 有真实持仓→重置防抖计数
			// [2026-09-28 entry_time 修复] 重启恢复时合成的近似入场时间就地修正:
			// 用锁外从 fills 反推的真实开仓时刻覆盖, 并清掉近似标记
			// (否则平仓落库 entry_time 仍是同步时刻 —— KIOXIA/ONE/GRAM/GRT 实测差3~6.5小时)。
			if existing.EntryTimeApprox {
				if et, ok := entryTimes[p.Symbol]; ok {
					existing.EntryTime = et
					if existing.FilledAt.IsZero() || existing.EntryTimeApprox {
						existing.FilledAt = et
					}
					existing.EntryTimeApprox = false
					logInfo("executor", "[同步] %s 修正入场时间: fills真实开仓时刻=%s", p.Symbol, et.Format("2006-01-02 15:04:05"))
				}
			}
			// OKX 上真有仓位 → 一定已成交。补打 Filled，让看门狗能管到它
			// （否则「限价单成交了但 placeOCO 那条链挂了」的仓位会永久裸奔）。
			if !existing.Filled {
				existing.Filled = true
				existing.FilledAt = time.Now()
			}
			// 仅当 EntryPrice 未设置或偏差>1% 时更新
			// [2026-09-12 P0修复] 守卫 p.AvgPrice<=0: OKX偶发返回null/0,
			//   除零使条件退化为 +Inf>0.01 恒真 -> 把已有入场价覆盖成0
			//   -> 后续 pnlPct=+Inf / dd=NaN -> 评分器与回撤保护对该仓永久静默失效
			if p.AvgPrice <= 0 {
				logInfo("executor", "[同步告警] %s OKX返回AvgPrice=%.8f(非正), 保留原入场价%.8f", p.Symbol, p.AvgPrice, existing.EntryPrice)
			} else if existing.EntryPrice == 0 || math.Abs(existing.EntryPrice-p.AvgPrice)/p.AvgPrice > 0.01 {
				existing.EntryPrice = p.AvgPrice
			}
			// [2026-12-04 保证金口径TRAIL] 同步回写杠杆与真实保证金。
			//   旧实现从不更新这两个字段 —— 实测 O-USDT-SWAP 引擎记 3x 而 OKX 是 4x
			//   (反算 199.86/49.965=4.00 自证)。保证金口径的武装线 = 价格峰值×杠杆,
			//   杠杆错 33% 等于门槛错 33%。OKX 的 lever/margin 是权威值。
			//   影子仓不走这条路径(它们在 local 集合里但 Shadow=true 由上方分支另行处理)。
			if !existing.Shadow {
				if p.Leverage > 0 {
					existing.Leverage = int(p.Leverage)
				}
				if p.Margin > 0 {
					existing.Margin = p.Margin
				}
			}
			// [P0-2 SL强平距断言·防线②] 已有本地持仓对照 OKX 实际强平价(liqPx)复核 SL:
			// SL 距强平价 <15%×强平距 → 异步撤旧OCO换挂收紧SL, logWarn("[SL越界]")。
			// 纯数学预检在锁内完成, 命中越界才起 goroutine(内含网络)。
			// placeOCO 链路仍在管理(OCOManaging)的仓位由 placeOCO 自身防线②负责, 不重复处理。
			if p.LiquidPrice > 0 && existing.StopLoss > 0 && !existing.OCOManaging && !existing.Closing {
				if _, bad := tightenSLToActualLiqPx(existing.Side, existing.EntryPrice, p.LiquidPrice, existing.StopLoss); bad {
					go e.retightenSLAgainstLiq(p.Symbol, existing, p.LiquidPrice)
				}
			}
			continue
		}

		// 【P1修复】幽灵仓过滤：如果该币种5分钟内有过平仓记录，跳过导入
		// [2026-11-20] 判定抽成 ghostImportBlocked（与 noteCloseIntent 成对），登记时机已前移到
		// 平仓发起(Closing=true)，避免"平仓成交 → 记账完成"这段秒级窗口漏过本防线。
		if e.ghostImportBlocked(p.Symbol) {
			logWarn("executor", "[同步] %s OKX返回持仓但5分钟内有平仓记录，跳过（防幽灵仓）", p.Symbol)
			continue
		}

		// 新持仓（引擎重启恢复）：SL/TP 两级来源
		// [2026-09-21 P1-6 修复] 原逻辑直接用 config 默认 → 若开仓用的是信号自带
		//   逐币动态 SL/TP(LR 线: SL8×ATR cap8% / TP16×ATR; v6 线同理), 恢复后
		//   全部退化为 config 固定值 = 止损止盈偏离训练口径。
		//   修复: 重启前挂的 OCO/条件单在 OKX 上还活着 → 先反查它(交易所真相),
		//   把 slTriggerPx/tpTriggerPx 换算回相对入场价的 %; 查不到才落 config 默认。
		// [P2 持锁段网络IO移出锁外] 本分支所需网络数据(GetTickerPrice/GetAllPendingProtectAlgos/
		// GetMMR)已由上方 importPreps 在锁外预取, 这里只做纯内存应用。
		prep, hasPrep := importPreps[p.Symbol]
		if !hasPrep {
			// 防御: 预取对所有 p.Symbol!="" 的行都建了条目, 正常不会缺; 缺了退纯数据, 不在锁内补网络。
			// [2026-10-11 P1] SL/TP 取 importFallbackStopsPct(8%/24% 策略上限几何),
			//   绝不用 e.defaultSLPct/defaultTPPct(2%/3% 假几何 —— TIA假止损-3.82U 事故根因)。
			fbSL, fbTP := importFallbackStopsPct()
			prep = importPrep{avgPx: p.AvgPrice, entry: p.AvgPrice, slPct: fbSL, tpPct: fbTP}
		}
		slPct := prep.slPct
		tpPct := prep.tpPct
		// [2026-09-25 1-4] 入场价兜底。OKX 偶发返回 avgPx=0/null（引擎重启恢复时
		//   尤其容易碰到，实测 2026-09-12 已见过一次）。后果链：
		//     EntryPrice=0 → calcStops 算出 sl=tp=0 → OCO 挂 0 价被拒 → 仓位裸奔；
		//     且 px/0 = ±Inf → 空单被超时逻辑按"浮亏"延长挽留（见 CheckPositions）。
		//   用当前 ticker 价兜底：真实入场价拿不到，用现价的误差 = 该仓从开仓到现在
		//   的价格变动，比 0 好几个量级。取不到现价就保持 0，由看门狗兜底。
		entry := prep.entry
		if prep.avgPx <= 0 {
			if prep.entryFromTk {
				logInfo("executor", "[同步告警] %s OKX返回AvgPrice=%.8f(非正), 用现价%.8f兜底入场价(误差=开仓至今涨幅)",
					p.Symbol, prep.avgPx, prep.curPx)
			} else {
				logInfo("executor", "[同步告警] %s OKX返回AvgPrice=%.8f 且取现价失败(err=%v)，"+
					"SL/TP 将退化为0，该仓由看门狗兜底", p.Symbol, prep.avgPx, prep.tickerErr)
			}
		}
		if entry > 0 && prep.fromAlgo {
			logInfo("executor", "[同步] %s 恢复仓从OKX保护单反查 SL=%.3f%% TP=%.3f%% (entry=%.8f)",
				p.Symbol, slPct, tpPct, entry)
		}
		// [2026-09-25 1-5] 恢复仓的止损同样要夹进取平线内。
		//   开仓路径（OpenPosition）走的是 clampSLToLiquidation，唯独这条
		//   "引擎重启后从 OKX 恢复"的路径直接拿 config 默认或从 OKX 反查的 SL%，
		//   没有夹取。高杠杆币上 config 默认（如 8%）可能整个落在强平线外，
		//   恢复出来的仓位于是挂着一张永远不触发的止损单 —— 直到被强平。
		//   [2026-10-11 铁律①] 该收窄钳块已废止: 止损不得被强平距改窄(见上方预取段注释),
		//   放不下宽止损 = OCO 落地后 EnsureStopMargin 加保证金/降杠杆推远强平线。
		sl, tp := calcStops(entry, side, slPct, tpPct)
		// [P0-2 SL强平距断言·防线②] SyncFromOKX 恢复仓: OKX 返回了实际强平价 liqPx,
		// SL 距强平价 <15%×强平距 → 收紧到 0.85×强平距并 logWarn("[SL越界]"),
		// 随后本函数挂的 OCO 即用收紧后的 SL(只收紧不放宽; sell 方向强平价在上侧)。
		if p.LiquidPrice > 0 {
			if newSL, bad := tightenSLToActualLiqPx(side, entry, p.LiquidPrice, sl); bad {
				logWarn("executor", "[SL越界] %s 恢复仓 SL=%s 距实际强平价%s 不足强平距15%%(强平距%.2f%%), 收紧SL→%s",
					p.Symbol, formatPrice(sl), formatPrice(p.LiquidPrice),
					math.Abs(p.LiquidPrice-entry)/entry*100, formatPrice(newSL))
				sl = newSL
			}
		}
		// [P1-C 防线②地板闸] 强平距倒逼的收窄是唯一允许的收窄(铁律④); 收窄后 SL<2% 地板 =
		// 拒挂+告警(绝不开 <2% 贴身止损仓), 也绝不放宽回宽值(铁律③)。恢复仓不挂 OCO,
		// 标 NeedsStopGuard 交看门狗按无保护接管。
		slFloorReject := false
		if slBelowFloor(entry, sl) {
			logError("executor", "[SL地板拒挂] %s 恢复仓防线②收窄后SL=%s 距锚%s<%.1f%%地板, 拒挂OCO(不开贴身止损仓, 不放宽), 标NeedsStopGuard交看门狗",
				p.Symbol, formatPrice(sl), formatPrice(entry), slFloorPct)
			slFloorReject = true
		}
		// [2026-08-24 修复] 同步回来的仓位价格可能已大幅移动:
		// 做空仓若现价已跌破TP触发价(TP≥现价), OKX拒绝挂OCO(51277) → 仓位裸奔.
		// 用当前ticker价校验, TP越过现价则降到现价下方0.1%(至少能挂上), 仍不合法则只挂SL.
		// (现价已在锁外预取 prep.curPx, 不在锁内调网络)
		if curPx := prep.curPx; curPx > 0 {
			if side == "sell" && tp >= curPx {
				tp = curPx * 0.999
				if tp >= curPx {
					tp = 0
				}
			} else if side == "buy" && tp <= curPx {
				tp = curPx * 1.001
				if tp <= curPx {
					tp = 0
				}
			}
		}
		// [2026-10-21 用户拍板] 恢复仓/手动仓超时与策略同口径: 多180min/空360min(HoldFixed 权威值, 不吃env 360)。
		holdMin := recoveredHoldMinLong
		if side == "sell" {
			holdMin = recoveredHoldMinShort
		}
		ctVal := ctValCache[p.Symbol]
		// [2026-08-20 P0修复] SyncFromOKX 同步回来的仓位此前只填本地 SL/TP，
		// 不向 OKX 挂 OCO 保护单 → AlgoID 空 → 看门狗 60s 嫌疑+90s 确认→强平。
		// 修：创建 Position 时置 OCOManaging=true，启动 goroutine 挂 OCO，
		// goroutine 结束后清标记 + 回填 AlgoID。若挂单失败则标 NeedsStopGuard。
		// [P2-1 Fix] OKX Position 无时间戳字段, 只能用 time.Now()。
		// [2026-09-28 entry_time 修复] 不再无条件用 time.Now(): 优先用锁外从 fills
		// 反推的真实开仓时刻(取自 Fill.Timestamp), 反推不到才退回同步时刻并标
		// EntryTimeApprox —— 落库前 resolveEntryTime 还会再反推一次。
		// 原"EntryTime=重启/同步时间"导致 trades.db entry_time 全是同步时刻
		// (KIOXIA/ONE/GRAM/GRT 实测 DB 22:38 vs engine.log 16:19/17:18/17:19/19:01),
		// HoldMaxMin 超时起算点也因此不准。
		entryTime := time.Now()
		entryApprox := true
		if et, ok := entryTimes[p.Symbol]; ok {
			entryTime = et
			entryApprox = false
			logInfo("executor", "[同步] %s 真实开仓时刻(fills)=%s", p.Symbol, et.Format("2006-01-02 15:04:05"))
		} else if ets, ok := e.LoadEntryAnchor(p.Symbol); ok {
			// [2026-11-30 超时口径修复] fills 未就绪时用 pos_stops 开仓锚点反推, 不再用同步时刻:
			//   同步时刻与落盘记录差数小时 → Load*(串仓偏差校验)把自家记录全部拒掉
			//   → SL/TP/TRAIL/hold 一起退默认值(ROBO 11-28 实证: hold 落盘 600 被拒退 720 常量,
			//   同仓影子 600min/实盘 720min 分叉, 单笔差 7.2pp)。
			entryTime = time.Unix(ets, 0)
			entryApprox = false
			logInfo("executor", "[同步] %s 真实开仓时刻(pos_stops锚点)=%s", p.Symbol, entryTime.Format("2006-01-02 15:04:05"))
		}
		// [2026-10-11 止损原值恢复] 同步导入的仓位按开仓时刻(entryTime)读回真实触发价,
		//   覆盖默认2%/3%几何(10-11 TIA假止损-3.82U/MAGIC假止盈0.09%事故根因)。
		//   记录与开仓时刻差>30min 视为串仓不认。注意: 本块在 calcStops/强平距收紧之后
		//   只做"取原值", 不再收紧 —— 原值挂出时已经过同一套钳制, 语义等价。
		if s, t, ok := e.LoadPosStopsAt(p.Symbol, entryTime); ok {
			sl, tp = s, t
			logInfo("executor", "[同步] %s 止损止盈恢复原值 SL=%.6g TP=%.6g (pos_stops)", p.Symbol, sl, tp)
		}
		// [2026-11-20 实盘TRAIL跨重启] 已武装的仓必须带着原 best/档位继续追踪:
		//   旧实现 TrailArmed/TrailBest 只在内存, 重启后归零 → TRAIL 从开仓价重算,
		//   价格回落不平仓, 该锁的利润飞掉(11-19 实盘首日重启 10 次, 每次都在赌)。
		trailBest, trailArmed, trailArmPct, trailOK := e.LoadTrailState(p.Symbol, entryTime)
		if trailOK {
			logInfo("executor", "[同步] %s 追踪止损状态恢复 best=%.6g armed=%v armPct=%.2f%% (pos_stops)",
				p.Symbol, trailBest, trailArmed, trailArmPct)
		}
		// [2026-11-20] 最高浮盈同样跨重启(last 口径), 否则监控行「最高0.00%」误导判断。
		highestPnl, highOK := e.LoadHighestPnl(p.Symbol, entryTime)
		if highOK {
			logInfo("executor", "[同步] %s 最高浮盈恢复 %.2f%% (pos_stops)", p.Symbol, highestPnl)
		}
		// [2026-11-20] 持仓上限优先读落盘值: 常量只是"记录缺失"时的兜底。
		// 否则策略 hold_min 改过一次, 每次重启都把在途仓降回旧时长(账单看不出差异)。
		if hm, ok := e.LoadHoldMin(p.Symbol, entryTime); ok {
			holdMin = hm
			logInfo("executor", "[同步] %s 持仓上限恢复 %dmin (pos_stops)", p.Symbol, hm)
		}
		newPos := &Position{
			Symbol:          p.Symbol,
			Side:            side,
			EntryPrice:      entry,
			StopLoss:        sl,
			TakeProfit:      tp,
			Size:            effSize,
			EntryTime:       entryTime,
			HoldMaxMin:      holdMin,
			HoldFixed:       true, // [2026-10-21] 恢复仓同口径: 多180/空360 权威值, 不吃env碾压
			Filled:          true,
			FilledAt:        entryTime,
			CtVal:           ctVal,
			Leverage:        int(p.Leverage),
			OCOManaging:     true,
			EntryTimeApprox: entryApprox,
			TrailBest:       trailBest,
			TrailArmed:      trailArmed,
			TrailArmPct:     trailArmPct,
			HighestPnl:      highestPnl,
		}
		e.positions[p.Symbol] = newPos
		e.noPosRounds[p.Symbol] = 0 // 新记录从首轮重新数(防旧计数让幽灵清理单轮误删)
		logInfo("executor", "[同步] %s 新持仓导入(size=%.4g %s), 启动OCO挂单goroutine", p.Symbol, effSize, side)

		go func(pos *Position) {
			sym := pos.Symbol
			defer func() {
				if r := recover(); r != nil {
					logError("executor", "[同步OCO异常] %s panic: %v", sym, r)
				}
				e.mu.Lock()
				if cur, ok := e.positions[sym]; ok && cur == pos {
					pos.OCOManaging = false
				}
				e.mu.Unlock()
			}()

			// 先查交易所是否已有保护单（防重启前已挂但本地丢状态）
			if algos, exErr := e.client.GetPendingProtectAlgos(sym); exErr == nil && len(algos) > 0 {
				// [2026-10-11 P1 孤儿保护单] 回填前四重校验(方向/张数±25%/触发价带/年代),
				//   取代旧"只查张数±25%"单点校验: 校验不过 = 孤儿旧单, 不回填 AlgoID,
				//   落到下方本地价补挂(placeOCOWithPrice 查重链负责撤旧挂新),
				//   绝不把孤儿单认领成本仓保护(=本仓裸奔+孤儿触发反向开仓)。
				if id, ok := FirstValidProtectAlgo(algos, pos.Side, pos.Size, pos.EntryPrice, PosOpenTimeFor(pos)); ok {
					e.mu.Lock()
					if cur, ok := e.positions[sym]; ok && cur == pos {
						pos.AlgoID = id
						pos.OCOManaging = false
					}
					e.mu.Unlock()
					logInfo("executor", "[同步OCO] %s 交易所已有保护单, 回填algoId=%s", sym, id)
					// [2026-10-11 铁律①] 保护已落地 → 同样做止损保证金保障(锁外):
					//   强平距放不下目标止损时加保证金/降杠杆推远强平线, 绝不改窄止损。
					e.ensureImportStopMargin(pos, slPct)
					return
				}
				logWarn("executor", "[同步OCO] %s 现有保护单均未过四重校验(疑孤儿单), 不回填, 补挂新OCO(撤旧挂新)", sym)
			}

			// [P1-C 防线②地板闸] 收窄后 SL<2% 地板: 拒挂(绝不开贴身止损仓, 不放宽), 交看门狗接管。
			if slFloorReject {
				e.mu.Lock()
				if cur, ok := e.positions[sym]; ok && cur == pos {
					pos.NeedsStopGuard = true
					pos.OCOManaging = false
				}
				e.mu.Unlock()
				return
			}

			// 用本地价挂 OCO（同步仓位已成交，AvgPrice 即成交价）
			// [P0-2 占位TP语义] 用内部 placeOCOWithPrice 拿 placedTP: 占位腿=0 回写 pos.TakeProfit,
			// 不再把占位价/越价TP 当真实止盈; reused(查重复用旧单)时不动本地 SL/TP(P1-2b)。
			if algoID, reusedSync, placedTP := e.placeOCOWithPrice(sym, side, effSize, sl, tp); algoID != "" {
				tpShown := tp
				e.mu.Lock()
				if cur, ok := e.positions[sym]; ok && cur == pos {
					pos.AlgoID = algoID
					if !reusedSync {
						pos.TakeProfit = placedTP
					}
					tpShown = pos.TakeProfit
					pos.OCOManaging = false
				}
				e.mu.Unlock()
				log.Printf("[同步OCO] %s 挂OCO成功 algoId=%s SL=%s TP=%s",
					sym, algoID, formatPrice(sl), formatPrice(tpShown))
				// [2026-10-11 铁律①] OCO 成功后(锁外)止损保证金保障: 强平距放不下宽止损
				//   → 一次加保证金 → 失败一次降杠杆 → 都失败告警照挂目标止损, 绝不平仓/绝不改窄。
				e.ensureImportStopMargin(pos, slPct)
			} else {
				logError("executor", "[同步OCO] %s 挂OCO失败, 标记NeedsStopGuard交看门狗", sym)
				e.mu.Lock()
				if cur, ok := e.positions[sym]; ok && cur == pos {
					pos.NeedsStopGuard = true
					pos.OCOManaging = false
				}
				e.mu.Unlock()
			}
		}(newPos)
	}
	logInfo("executor", "[同步] 从OKX同步%d个持仓", len(e.positions))
	// [10-22] 关窗汇报: 未知窗口持续多久/拒开几笔 —— 排障"为什么刚才不开仓"的唯一痕迹
	if atomic.LoadInt32(&_posSyncUnknown) == 1 {
		if at := atomic.LoadInt64(&_posSyncUnknownAt); at > 0 {
			blocked := atomic.LoadInt64(&_posSyncBlocked)
			age := time.Since(time.Unix(0, at)).Round(time.Second)
			if blocked > 0 {
				logWarn("executor", "[同步未知期解除] 持续%v, 期间拒开%v笔(本地仓位表不可信, 防超配额/重复)", age, blocked)
			} else {
				logInfo("executor", "[同步未知期解除] 持续%v, 期间无开仓请求", age)
			}
		}
	}
	e.SetPosSyncUnknown(false) // 同步成功 → 关闭未知窗口
	return nil
}

func calcStops(price float64, direction string, slPct, tpPct float64) (sl, tp float64) {
	return calcStopsRef(price, 0, direction, slPct, tpPct)
}

// calcStopsRef [P0-3] refClosed>0 时用 max(price, refClosed) 计算保护距离宽度，
// 但仍以 price 为锚点，保证 SL 落在市价正确一侧（避免用更高基准把多单 SL 算到市价上方）。
func calcStopsRef(price, refClosed float64, direction string, slPct, tpPct float64) (sl, tp float64) {
	basis := price
	if refClosed > 0 && refClosed > basis {
		basis = refClosed
	}
	slDist := basis * slPct / 100
	// TP=999 是显式"不挂止盈"标记(返回 0, 挂单层用极远TP占位走OCO)。
	// [2026-10-21 IRYS事故] 原 tpPct>100 一律返回 0: 高ATR币(lr_short TP=36×ATR, ATR>2.78% 即 >100%)
	//   落入"单腿trigger"备用路径, 而 OKX 拒 trigger+reduceOnly(51205) → 保护单永远挂不上 →
	//   裸奔12s被看门狗强平(17:47 IRYS 开仓58秒被平)。>100% 的 TP 数学上不可达, 照常算价(空单钳到99%)。
	if tpPct >= 999 {
		if direction == "buy" {
			return price - slDist, 0
		}
		return price + slDist, 0
	}
	tpDist := basis * tpPct / 100
	if direction == "buy" {
		return price - slDist, price + tpDist
	}
	tp = price - tpDist
	// 空单TP价≥1%入场价(99% TP): TP价≤0 不可挂单(OKX拒)。99% 与 127% 经济等价(都不可达)。
	if tp < price*0.01 {
		tp = price * 0.01
	}
	return price + slDist, tp
}

// placeholderTP [2026-10-21 IRYS事故] 无有效TP时的极远占位TP价(空=1%价, 多=2×价)。
//
//	OCO 必须双腿同挂; 单腿 trigger 备用路径因 OKX 拒 trigger+reduceOnly(51205)是死路, 禁止再走。
//	占位TP 实际不可达, 语义=不挂止盈, 出场由 SL/超时接管。
func placeholderTP(direction string, mkt float64) float64 {
	if direction == "sell" {
		return mkt * 0.01
	}
	return mkt * 1.99
}

// resolveProtectTP [2026-10-21 P0-2] 保护单 TP 腿的唯一语义源 ——
// placeOCO / placeOCOWithPrice / mergeProtectFull 三处挂单点全部走这里,
// 禁止再各自内联第二套"钳0.1%/置0"口径(P2-③ 三套处理统一)。
//
// 返回 (挂单TP价, 是否真实TP):
//   - tp>0 且锚点有效且未越过市价 → 远离市价取整后的真实TP, realTP=true;
//   - 其余一切情况(tp<=0 / TP已越过市价 / 锚点无效) → 极远占位TP(placeholderTP),
//     realTP=false —— 占位=不挂止盈, 本地记录一律存 0(placedTP=0);
//     重建/补保护读到 tp=0 再走本函数, 自然回到占位双腿, 全链只有一套语义。
//
// 任何情况都双腿挂 OCO: 单腿 trigger 备用路径废止(OKX 拒 trigger+reduceOnly=51205,
// 4/4 必败, IRYS 事故根因)。anchor<=0(连占位价都算不出)时返回 (0,false) ——
// 调用方必须拒挂保留旧保护, 绝不退回 trigger 路径。
func resolveProtectTP(direction string, anchor, tp, tickSz float64, anchorValid bool) (float64, bool) {
	slAbove := direction == "sell"
	if tp > 0 && anchorValid && anchor > 0 {
		tpAdj := alignTriggerAway(tp, anchor, tickSz, !slAbove)
		if (slAbove && tpAdj < anchor) || (!slAbove && tpAdj > anchor) {
			return tpAdj, true
		}
		// TP 越过市价(51277 wrong side) → 落到占位腿, 不再"钳回市价内侧0.1%"
		// (0.1% 贴身TP 即触发, 与 placeOCO 旧语义不一致 = 第二套口径)。
	}
	if anchor <= 0 {
		return 0, false
	}
	return alignTriggerAway(placeholderTP(direction, anchor), anchor, tickSz, !slAbove), false
}

// slBelowFloor [P1-C 防线②地板闸·纯函数] 收窄后的 SL 距锚点 < slFloorPct(2%) = 拒挂。
// 强平距倒逼的收窄是唯一允许的收窄(铁律④); 收窄结果贴身(<2%)既不许挂出去
// (绝不开 <2% 贴身止损仓), 也绝不放宽回宽值(铁律③)。拒挂方必须 logError + 交看门狗。
func slBelowFloor(ref, sl float64) bool {
	if ref <= 0 || sl <= 0 {
		return false
	}
	return math.Abs(sl-ref)/ref*100 < slFloorPct
}

// minNotionalUSD 与 okx.checkMinNotional 同阈值（USDT 永续名义下限）。
const minNotionalUSD = 5.0

// ensureLegalOrderSize [P0-1] 缩仓/降档后的最终闸：align lotSz 后必须 ≥minSz 且名义 ≥5 USDT。
// 不合法返回 ok=false，调用方 skip —— 禁止 floor 到 lotSz 后把非法单交给 OKX（51000/51121）。
func ensureLegalOrderSize(size, price, lotSz, minSz, ctVal float64) (float64, bool, string) {
	if lotSz <= 0 {
		lotSz = 1
	}
	if minSz <= 0 {
		minSz = lotSz
	}
	if price <= 0 || ctVal <= 0 {
		return 0, false, "缺价格或面值"
	}
	aligned := math.Floor(size/lotSz+1e-9) * lotSz
	if aligned < minSz {
		return 0, false, fmt.Sprintf("sz %.6g < minSz %.6g", aligned, minSz)
	}
	if notional := aligned * price * ctVal; notional < minNotionalUSD {
		return 0, false, fmt.Sprintf("名义 %.4f USDT < %.0f", notional, minNotionalUSD)
	}
	return aligned, true, ""
}

// alignTriggerAway [P0-2] 保护触发价远离市价取整，并保证距离 ≥ max(3*tickSz, px*0.05%)。
// above=true 表示触发价应在市价上方（空单 SL / 多单 TP）→ Ceil；false → Floor。
// 一律 Floor 会把空单 SL 贴向市价 → 51277/51280 或裸奔。
func alignTriggerAway(target, market, tickSz float64, above bool) float64 {
	if tickSz <= 0 {
		tickSz = 1e-6
	}
	if market <= 0 {
		return target
	}
	minDist := 3 * tickSz
	if d := market * 0.0005; d > minDist {
		minDist = d
	}
	var aligned float64
	if above {
		aligned = math.Ceil(target/tickSz-1e-9) * tickSz
		if aligned < market+minDist {
			aligned = math.Ceil((market+minDist)/tickSz-1e-9) * tickSz
		}
	} else {
		aligned = math.Floor(target/tickSz+1e-9) * tickSz
		if aligned > market-minDist {
			aligned = math.Floor((market-minDist)/tickSz+1e-9) * tickSz
		}
	}
	return aligned
}

// formatSize 按合约最小下单单位(lotSz)格式化张数。
// 向下对齐 lotSz，防止调用方漏对齐时送出非法张数（旧 %.0f 会把 0.076 截成 0 → 51000）。
func formatSize(size, lotSz float64) string {
	if lotSz > 0 {
		aligned := math.Floor(size/lotSz+1e-9) * lotSz
		return strconv.FormatFloat(aligned, 'f', decimalsOf(lotSz), 64)
	}
	return strconv.FormatFloat(size, 'f', 0, 64)
}

func formatPrice(p float64) string {
	if p >= 1000 {
		return fmt.Sprintf("%.1f", p)
	} else if p >= 1 {
		return fmt.Sprintf("%.4f", p)
	} else if p >= 0.01 {
		return fmt.Sprintf("%.6f", p)
	}
	return fmt.Sprintf("%.8f", p)
}

// formatPriceTickSz 按合约 tickSz 格式化价格。tickSz<=0 时回退 formatPrice。
// OKX 对 px/触发价/委托价的小数位敏感: 超出 tickSz 精度会被 51000 Parameter px error 拒单。
// 所有发往交易所的价格字符串必须走本函数；formatPrice 仅用于日志。
func formatPriceTickSz(p, tickSz float64) string {
	if tickSz <= 0 {
		return formatPrice(p)
	}
	decimals := decimalsOf(tickSz)
	// 按 tickSz 对齐(向下), 避免因浮点误差越界
	aligned := math.Floor(p/tickSz+1e-9) * tickSz
	return strconv.FormatFloat(aligned, 'f', decimals, 64)
}

// 注: 开仓限价单超时逻辑已改为"撤单放弃信号, 不再市价追单"(用户2026-08-11要求)。
// 原 marketChaseOpen 函数(限价超时转市价补单)已删除: 它是市价追单滑点 + 接飞刀 + OCO race 的根源。
// 超时未成交的限价单由 maker超时 goroutine 直接撤单清理本地记录, 不补市价单。

// sanitizePendingExitTime [2026-11-23 P0] 占位行(PENDING_RECONCILE)的平仓时刻合法性。
//
// 病根: recordPendingEx 的 when 来自 exitTimeFromFillsPure(fills, pos, 0)，
// 而 fills 查询可能只返回「同币上一笔」的成交（本次平仓的成交还没落库，OKX 有 1-3s 延迟）。
// 于是占位行的 exit_time 被写成上一笔的平仓时刻 —— 早于本次开仓 = 时间倒流，
// 补价程序随后用「距记录平仓时刻 ≤30 分钟」匹配交易所真账，永远匹配不上。
// 实测 2026-11-23 UVXY id=1259: 开仓 19:26 / 占位 exit_time 18:48 / 真账 22:02 → +2.12U 丢失。
//
// 合法条件: 非零 且 不晚于 now+1min 且 严格晚于开仓时刻。任一不满足 → 用 now。
func sanitizePendingExitTime(when, entry, now time.Time) time.Time {
	if when.IsZero() || when.After(now.Add(time.Minute)) {
		return now
	}
	if !entry.IsZero() && !when.After(entry) {
		return now
	}
	return when
}
