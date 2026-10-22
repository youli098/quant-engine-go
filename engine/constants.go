// engine/constants.go — 引擎全局常量, 集中管理替代散落魔法数字
// [2026-09-28 重构] 原代码魔法数字散落 engine.go 各处, 不可配置、不可审计。
package engine

// ===== 交易成本与杠杆 =====
const (
	CostBP           = 21.32 // 单边交易成本(百分点, 21.32bp = 0.2132%)
	DefaultLeverage  = 10    // 默认杠杆(实盘硬约束)
	MaxAccountLevCap = 13    // 账户最大杠杆上限
	LiquidationPct   = 10.0  // 10x 杠杆强平距离(%)
	SLSafety         = 0.95  // 止损安全系数(强平距离 × 0.95 = SL 上限)
)

// ===== 仓位管理 =====
const (
	MaxPos          = 5    // 最大同时持仓数
	DayCap          = 6    // 每日最大开仓数
	GapBars         = 6    // 平仓后冷却(5m bar 数)
	StakePct        = 0.10 // 每仓权益占比
	ScoreBase       = 0.5  // 信号强度基准分
	MarginSafetyPct = 0.95 // 单仓保证金封顶系数
	MinMarginUsd    = 3.0  // [口径澄清] 仅文档参考值, 全工程无代码引用(不参与任何计算)。
	//   真正生效的单仓保证金下限是 engine_types.go 的 minMarginPerPos=$0.10(低于则跳过该候选),
	//   calcPositionSizeFixed 内另有 $1 的 minMarginTarget 抬仓门槛; 配置 min_margin=0.1 同源。
	//   勿把本常量当成 live 闸门改数值——改它没有任何效果。
	MinNotionalUsd = 5.0 // 最小名义价值(OKX 限制)
)

// ===== 止损止盈 =====
const (
	SLMinPct    = 0.2 // 止损百分比下限(防 tick 对齐吃掉)
	TPMinPct    = 0.2 // 止盈百分比下限
	ATRFloorPct = 0.3 // ATR 入场门槛(%, 低于此值不开仓; env ATR_MIN 可覆盖)。
	//   [2026-10-22 重判 0.05→0.3] 旧依据"0.3 对做多侧太狠"已被数据推翻(下面旧注释作废):
	//   按入场 ATR% 分组(真实成本往返+10bp, 生产几何 SL12/TP36/穿仓1.5x):
	//     空单 ATR<0.2% 587笔 每笔-3.8bp(占45%单量); 0.2-1.5% 每笔+53~+202bp。
	//          ATR_MIN 0.2/0.3/0.5% → 每笔 +98.5/+111.2/+108.3bp (0.3 最优档)
	//     多单 ATR<0.4% 1375笔 合计-246%(每笔-18bp); 0.6-4% 合计+359%。
	//          ATR_MIN 0.05/0.2/0.3/0.5% → 合计 +38/+77/+197/+285% (0.3 已翻5倍)
	//   实盘佐证: 空单按名义四分位 Q1-Q3(小额)合计+119U vs Q4(大额, 低ATR被风险闸放大名义)-315U
	//   与 config.json risk.ATR_MIN=0.3 一致(启动时注入 env)。
	//   [旧注释留档] [2026-10-01 P2] 默认 0.3→0.05: 0.3 对做多侧太狠, 0.05 只砍真正的死水(≈0)信号。
)

// ===== 连亏冷却 =====
const (
	LossStreakN = 2   // 连亏 N 笔触发冷却
	LossCoolCD  = 288 // 冷却时长(5m bar 数 = 24 小时)
)

// ===== BTC 日涨暂停(空头) =====
const (
	BTCUpPausePct = 2.0 // BTC 当日涨幅 >= 2% 时暂停开空
)

// ===== 缓存 =====
const (
	Cache5mMaxAge = 12   // 5m 缓存最大有效期(小时)
	Cache1HMaxAge = 24   // 1H 缓存最大有效期(小时)
	Cache4HMaxAge = 24   // 4H 缓存最大有效期(小时)
	MinBars5mLong = 1200 // 做多特征所需最少 5m bar 数(ret1152 + 预热)
	Cache5mDepth  = 1500 // 5m 缓存目标深度
	Cache5mMerge  = 1600 // 5m 合并上限
)

// ===== 扫描 =====
const (
	ScanTopNDefault     = 200 // 扫描池默认上限
	MaxLogs             = 500 // 内存日志条数上限
	No4HLogThrottle     = 300 // 无 4H 缓存日志限流(秒)
	ZeroCandLogThrottle = 300 // 0 候选日志限流(秒)
)

// ===== 4H 预热 =====
const (
	Max4HLagMs     = 6 * 3600 * 1000 // 4H 缓存最大滞后(毫秒)
	Max5mLagMs     = 30 * 60 * 1000  // 5m 缓存最大滞后(毫秒)
	Warmup4HBatch  = 40              // 4H 预热增量落盘批量
	CacheSaveBatch = 50              // 5m/1H 增量落盘批量
)

// ===== 限速 =====
const (
	PublicRateInterval = 120 // 公开限速令牌间隔(ms), 8.3 req/s
	PublicRateBurst    = 2   // 公开限速突发容量
	RateLimitInterval  = 100 // 私有交易限速间隔(ms)
	SyncLimitInterval  = 100 // 私有同步限速间隔(ms)
)
