package trade

import (
	"fmt"
	"log"
	"math"
	"os"
	"quant-engine/okx"
	"quant-engine/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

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
	client          *okx.Client
	noPosRounds     map[string]int // [2026-08-15 对症修复] 某symbol连续2轮OKX返回0持仓才删本地记录, 防SyncFromOKX查询抖动误删成孤儿单
	mu              sync.RWMutex
	positions       map[string]*Position // 当前持仓
	cooldowns       map[string]time.Time // 冷却计时
	blacklist       map[string]time.Time // 黑名单
	_cooldownSnap   atomic.Value         // [2026-08-18 Fix] 冷却/黑名单快照（atomic无锁读取，消除data race）
	maxPos          int
	fee             float64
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
	recentCloses    map[string]int64 // 最近平仓的币种 → 时间戳（防幽灵仓重新导入）
	recentClosesMu  sync.Mutex      // 保护recentCloses
	recordedKeys    map[string]int64 // [2026-09-04] 已记账指纹(symbol|side|入场分钟|pnl)→首记时间, 防双路径重复写DB
	recordedKeysMu  sync.Mutex      // 保护recordedKeys
}

// Position 持仓记录
type Position struct {
	Symbol                 string
	Side                   string // buy/sell
	EntryPrice             float64
	Size                   float64
	StopLoss               float64
	TakeProfit             float64
	AlgoID                 string // OCO单ID
	EntryTime              time.Time
	HoldMaxMin             int       // 最大持仓分钟
	EntryATR               float64   // 入场时ATR%（动态持仓用）
	HighestPnl             float64   // 最高盈利%
	PinProtectedCount      int       // 插针保护暂停计数（>0时暂停止损）
	PinProtectedTotal      int       // 插针保护累计使用次数（防止连续急变造成永久豁免）
	Closing                bool      // 正在平仓中，防重入
	ProfitProtectTriggered bool      // 盈利回撤是否已触发平仓（只触发一次）
	LastPPLog              time.Time // 上次盈利保护日志时间（30秒冷却）
	LotSz                  float64   // 合约最小下单单位，OCO张数格式化用（lotSz<1时不能截成整数）
	TimeoutLogged          bool      // 超时兜底日志已打（防刷屏）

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

	// NakedSuspectSince 首次被判「裸奔嫌疑」的时间戳。【2026-08-13 v1.34.49 P0-2】
	// 空列表(OKX限流返回空非err)不立即判裸奔，连续2轮(≥30s)都查到空且无OCO单才强平，
	// 给OKX限流恢复留窗口，避免误杀正在获得保护的仓位(QNT/ALLO/W/DELL类)。
	NakedSuspectSince time.Time

	// CtVal 合约面值（1 张 = 多少个币）。记账算美元盈亏必须用它：
	// 名义值 = 张数 × 价格 × ctVal。不同币差 100 倍以上
	// （LQTY=1 / BLEND=10 / HOME=100），漏乘就把盈亏金额算错同等倍数。
	CtVal float64

	// Leverage 开仓时实际用的杠杆。之前 InsertTrade 一律写死 10，
	// 而动态杠杆实际在 [2,25] 之间，DB 里的杠杆字段全是假的。
	Leverage int


	// === [2026-08-13 B落地] 实时平仓评分器上下文(Z管线每500ms写入) ===
	RealtimeWickHi  float64
	RealtimeWickLo  float64
	RealtimeMom     float64
	RealtimeOBI     float64
	RealtimeUpdated time.Time
}

// NewExecutor 创建执行器
func NewExecutor(client *okx.Client, maxPos int, fee float64, defaultSLPct, defaultTPPct float64, maxHoldMinLong int, maxHoldMinShort int, maxSpreadPct float64) *Executor {
	return &Executor{
		client:          client,
		positions:       make(map[string]*Position),
		noPosRounds:     make(map[string]int),
		cooldowns:       make(map[string]time.Time),
		blacklist:       make(map[string]time.Time),
		maxPos:          maxPos,
		fee:             fee,
		defaultSLPct:    defaultSLPct,
		defaultTPPct:    defaultTPPct,
		maxHoldMinLong:  maxHoldMinLong,
		maxHoldMinShort: maxHoldMinShort,
		maxSpreadPct:    maxSpreadPct,
		recentCloses:    make(map[string]int64),
	}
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
//   8x  强平距11.5% 配置SL10%（本来安全）：无条件收窄 +2462%→+2141%，白亏321%
//   14x 强平距6.1%  配置SL10%（确实越界）：收窄 +617%→+955%，赚338%
//   汇总20档：无条件收窄 -447%，只在越界时收窄 +976%
// 所以判据是"是否越界"，不是"一律打八折"。
//
// safetyRatio=0.8 只作用于越界后的目标值，留 20% 边际是因为强平价会漂移
// （资金费扣减、标记价与最新价偏离都会把它推近）。
// 实测过更保守的 0.95 触发阈值（SL >= 强平距×0.95 就收窄），汇总 -523%，更差，已否决。
func (e *Executor) clampSLToLiquidation(symbol string, leverage int, slPct float64) float64 {
	if leverage <= 0 || slPct <= 0 {
		return slPct
	}
	const safetyRatio = 0.95 // 5%缓冲（2026-08-17: 用户要求从0.8提到0.95，杠杆优先止损跟着走）
	mmr := e.client.GetMMR(symbol)
	liqDist := (1.0/float64(leverage) - mmr) * 100
	if liqDist <= 0 {
		log.Printf("[止损收窄] %s %dx mmr=%.2f%% 强平距%.2f%%<=0，止损压到0.5%%",
			symbol, leverage, mmr*100, liqDist)
		return 0.5
	}
	// 杠杆定SL：止损=强平价距×95%，永远在强平前触发
	targetSL := liqDist * safetyRatio
	// [P3-3 Fix] minSL 从 1.5% 提高到 2.0%：低波动币（ATR < 1%）的 1.5% 止损
	// 容易被正常波动击穿（如 PEIPEIPEPE 类分钟级 1% 抖动），2.0% 提供合理缓冲
	const minSL = 2.0
	if targetSL < minSL {
		targetSL = minSL
	}
	// 不宽于传入SL（低杠杆时保持原SL不变）
	if targetSL > slPct {
		return slPct
	}
	log.Printf("[止损自适应] %s %dx 强平距%.2f%% → SL %.2f%%（杠杆定SL，5%%缓冲）",
		symbol, leverage, liqDist, targetSL)
	return targetSL
}

// instOf 查合约规格。GetInstruments 内部有 1 小时缓存，不会打 API。
func (e *Executor) instOf(symbol string) *okx.Instrument {
	insts, err := e.client.GetInstruments("SWAP")
	if err != nil {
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

// recordTrade 落库一笔平仓。金额换算和「查不到 ctVal 就记 0」的策略只在这里实现一次。
func (e *Executor) recordTrade(pos *Position, exitPrice, pnl float64, reason string) {
	if e.db == nil {
		return
	}
	// [2026-09-04] 同笔成交去重: ClosePosition 的 51023 平仓路径与 SyncFromOKX 的
	// 「OKX端强平/OCO触发(同步补记)」路径存在竞态, 同一笔平仓会被写两次
	// (2026-09-04 实测 CORE/JTO 各多记一笔, 当日多计亏损 $0.34)。
	// 指纹 = symbol|side|入场分钟|盈亏4位小数; 24h 内重复指纹直接跳过。
	recKey := fmt.Sprintf("%s|%s|%d|%.4f", pos.Symbol, pos.Side, pos.EntryTime.Unix()/60, pnl)
	e.recordedKeysMu.Lock()
	if e.recordedKeys == nil {
		e.recordedKeys = make(map[string]int64)
	}
	if t0, ok := e.recordedKeys[recKey]; ok && time.Since(time.Unix(0, t0)) < 24*time.Hour {
		e.recordedKeysMu.Unlock()
		log.Printf("[记账] %s 跳过重复平仓记录(已于 %s 记账, reason=%s)",
			pos.Symbol, time.Unix(0, t0).Format("15:04:05"), reason)
		return
	}
	e.recordedKeys[recKey] = time.Now().UnixNano()
	if len(e.recordedKeys) > 512 { // 防增长: 清理超24h旧指纹
		for k, t0 := range e.recordedKeys {
			if time.Since(time.Unix(0, t0)) > 24*time.Hour {
				delete(e.recordedKeys, k)
			}
		}
	}
	e.recordedKeysMu.Unlock()
	ctVal := pos.CtVal
	if ctVal <= 0 {
		ctVal = e.ctValOf(pos.Symbol) // 重启恢复的老仓位没带 CtVal，补查一次
	}
	// [2026-09-04 account标记] 按下单客户端当前账户(demo/live)实时标记, 防两盘漂移混记账本
	account := "live"
	if e.client != nil && e.client.IsDemo() {
		account = "demo"
	}
	usd, ok := realizedUSD(pnl, pos.EntryPrice, pos.Size, ctVal)
	if !ok {
		log.Printf("[记账] %s ctVal未知，美元金额记0（百分比%.2f%%仍准确）", pos.Symbol, pnl*100)
	}
	e.db.InsertTrade(pos.Symbol, pos.Side, pos.EntryPrice, exitPrice, pos.Size,
		usd, pnl*100, reason, pos.Leverage, e.fee, pos.EntryTime, e.Version, account)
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

// OpenPosition 开仓（限价单+OCO）
func (e *Executor) OpenPosition(sig *signal.Signal, leverage int, size float64, slPct, tpPct float64, currentPrice float64) (OpenOutcome, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	out := OpenOutcome{Size: size, Leverage: leverage, SLPct: slPct}

	// 检查限制
	// [2026-08-19 修复P2-1] 旧公式 len(positions)+pendingCount 双重计数：挂单记录在
	// PlaceOrder 成功后即写入 positions（同一把锁内），pendingCount 又+1，同一张单
	// 占2槽直到 placeOCO goroutine 结束（未成交最长120s）→"持仓或挂单已满"误报。
	// positions 记录与挂单同锁写入，len(positions) 即为准确占用，无需再加 pendingCount。
	activeCount := len(e.positions)
	if activeCount >= e.maxPos {
		return out, fmt.Errorf("持仓或挂单已满(%d/%d)", activeCount, e.maxPos)
	}
	if _, ok := e.positions[sig.Symbol]; ok {
		return out, fmt.Errorf("已有持仓: %s", sig.Symbol)
	}
	if t, ok := e.cooldowns[sig.Symbol]; ok && time.Now().Before(t) {
		return out, fmt.Errorf("冷却中: %s", sig.Symbol)
	}
	if t, ok := e.blacklist[sig.Symbol]; ok && time.Now().Before(t) {
		return out, fmt.Errorf("黑名单: %s", sig.Symbol)
	}

	// 设置杠杆。失败时逐级降档重试：股票类合约在模拟盘的上限比实盘更低
	// （MSFT 实盘20x/模拟盘5x），instruments 缓存拿的是实盘规格，只靠静态
	// 上限截断不够。59102 之后不降档就必然下单失败。
	if err := e.client.SetLeverage(sig.Symbol, fmt.Sprintf("%d", leverage), "isolated"); err != nil {
		if strings.Contains(err.Error(), "59102") {
			ok := false
			for _, lv := range []int{10, 5, 3} {
				if lv >= leverage {
					continue
				}
				if e.client.SetLeverage(sig.Symbol, fmt.Sprintf("%d", lv), "isolated") == nil {
					log.Printf("[开仓] %s 杠杆超限，降档 %dx→%dx", sig.Symbol, leverage, lv)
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
				retryErr := e.client.SetLeverage(sig.Symbol, fmt.Sprintf("%d", leverage), "isolated")
				if retryErr == nil {
					levErr = nil
					break
				}
				if strings.Contains(retryErr.Error(), "59102") {
					levErr = nil
					break
				}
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
	slPct = e.clampSLToLiquidation(sig.Symbol, leverage, slPct)

	// 计算止损止盈（用当前价而非信号价）
	sl, tp := calcStops(currentPrice, sig.Direction, slPct, tpPct)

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
	// 实盘走实时盘口；模拟盘 MUST 用 WS 推送的模拟盘现价偏移挂单，
	// 不能调 GetBestBidAsk：其 REST 公开接口不带 x-simulated-trading 头，
	// 返回的是实盘盘口 → 做空挂出价比模拟盘现价高 50%+ → 永不成交 → 300秒超时撤单 → 幽灵持仓。
	if !e.client.IsDemo() {
		if bid, ask, bErr := e.client.GetBestBidAsk(sig.Symbol); bErr == nil {
			// 盘口过宽时跳过：差价本身就吃掉全部边际（单笔毛收益量级 0.1%）
			if b, a := parsePx(bid), parsePx(ask); b > 0 && a > b {
				if spread := (a - b) / b * 100; spread > e.maxSpreadPct {
					return out, fmt.Errorf("盘口过宽 %.3f%% > %.1f%%: %s",
						spread, e.maxSpreadPct, sig.Symbol)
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
				if sig.Direction == "buy" {
					// maker 外侧：买挂 bid 下方 1 个 tick，站在买盘队列里等别人来卖
					pxStr = formatPrice(parsePx(bid) - tickSz)
				} else {
					// maker 外侧：卖挂 ask 上方 1 个 tick，站在卖盘队列里等别人来买
					pxStr = formatPrice(parsePx(ask) + tickSz)
				}
			}
		}
	}

	if pxStr == "" {
		// 盘口拿不到或模拟盘时，用现价往成交方向偏移 0.1%，以成交为先（taker 行为）
		// 模拟盘不能用 GetBestBidAsk（拿实盘盘口），故走此分支用 WS 现价。
		px := currentPrice
		if sig.Direction == "buy" {
			px *= 1.001
		} else {
			px *= 0.999
		}
		pxStr = formatPrice(px)
		// 注意：这里仍是 limit 单（非 market），成交价未知
	
		log.Printf("[开仓] %s 盘口获取失败/模拟盘，回退偏移价 %s", sig.Symbol, pxStr)
	}
	lotSz := e.lotSzOf(sig.Symbol)
	// 杠杆降档后 size 可能不再是 lotSz 的整数倍，重新对齐
	if lotSz > 0 {
		size = math.Floor(size/lotSz+1e-9) * lotSz
	}
	if size <= 0 {
		return out, fmt.Errorf("张数对齐后为0: %s", sig.Symbol)
	}
	szStr := formatSize(size, lotSz)

	ordSide := "buy"
	if sig.Direction == "sell" {
		ordSide = "sell"
	}

	result, err := e.client.PlaceOrder(sig.Symbol, ordSide, "", "limit", szStr, pxStr)
	if err != nil {
		// [2026-08-20 P0修复] OKX 错误码 51004 = 当前杠杆下超仓位上限。
		// 例: BRETT 15x 上限 200,000 张, 引擎算出 202,835 张被拒。
		// 解析报错里的上限值, 按 95% 封顶重试一次。
		if strings.Contains(err.Error(), "51004") {
			// 从报错里提取上限数字 (格式: "more than 200,000(contracts)")
			re := regexp.MustCompile(`more than ([\d,]+)\(contracts\)`)
			if m := re.FindStringSubmatch(err.Error()); len(m) > 1 {
				limitStr := strings.ReplaceAll(m[1], ",", "")
				if limit, perr := strconv.ParseFloat(limitStr, 64); perr == nil && limit > 0 {
					lotSz := e.lotSzOf(sig.Symbol)
					maxSize := math.Floor(limit*0.95/lotSz) * lotSz
					log.Printf("[开仓] %s 超杠杆仓位上限(%s张), 降级到%.0f张重试", sig.Symbol, m[1], maxSize)
					newSzStr := formatSize(maxSize, lotSz)
					result2, err2 := e.client.PlaceOrder(sig.Symbol, ordSide, "", "limit", newSzStr, pxStr)
					if err2 == nil && result2 != nil && result2.OrderID != "" {
						result = result2
						err = nil
						szStr = newSzStr
						size = maxSize
						log.Printf("[开仓] %s 51004降级重试成功, 新张数=%s ordId=%s", sig.Symbol, newSzStr, result2.OrderID)
					} else {
						return out, fmt.Errorf("51004降级重试仍失败: %v", err2)
					}
				}
			}
		}
		if err != nil {
			return out, fmt.Errorf("下单失败: %v", err)
		}
	}
	// [2026-08-19 P0修复] OKX偶发成功但OrderID为空，必须拦截：
	// placeOCO依赖ordID匹配fills，空ID→永远查不到成交→仓位永久裸奔无OCO保护。
	if result == nil || result.OrderID == "" {
		return out, fmt.Errorf("下单返回空OrderID(疑似OKX异常): %s", sig.Symbol)
	}
	log.Printf("[开仓] %s %s 价格=%s 张数=%s 杠杆=%dx SL=%.1f%% TP=%.1f%% ordId=%s",
		sig.Symbol, sig.Direction, pxStr, szStr, leverage, sig.SLPct, sig.TPPct, result.OrderID)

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
		Leverage:    leverage,              // 实际动态杠杆，不是写死的10
		CtVal:       e.ctValOf(sig.Symbol), // 合约面值: 记账/VaR/保证金需用张数×价格×CtVal; 查不到=0(下方GetTotalMarginUsed会再兜底)
		OCOManaging: true,                  // placeOCO goroutine 即将管理此仓位
	}
	if sig.Direction == "sell" {
		pos.HoldMaxMin = e.maxHoldMinShort // 做空硬超时上限(config mr_max_hold_min_short=120分钟); 持仓达此值即触发超时平仓(无×2); 平时由评分器timeTerm动态决定提前平
	}
	e.positions[sig.Symbol] = pos
	log.Printf("[持仓记录] %s %s 信号价=%s 张数=%s SL=%s TP=%s",
		sig.Symbol, sig.Direction, formatPrice(sig.Price), szStr, formatPrice(sl), formatPrice(tp))

	// maker 外侧挂单超时撤单（不回退 taker 市价单）：
	// 挂出的是 bid-tick / ask+tick 的 maker 单，可能长期不成交。
	// 90 秒内未成交(filled)就撤单，放弃该信号——绝不下市价单补单。
	// 撤单后清理本地持仓记录与 pendingCount，避免幽灵持仓。
	ordID := result.OrderID
	sym := sig.Symbol
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[maker超时] %s panic: %v", sym, r)
			}
		}()
		const timeoutSec = 200
		const pollInterval = 5
		for elapsed := 0; elapsed < timeoutSec; elapsed += pollInterval {
			time.Sleep(pollInterval * time.Second)
			state, err := e.client.GetOrderState(sym, ordID)
			if err != nil {
				// 查询失败不撤单，继续等下一轮（网络抖动）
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
				if p, ok := e.positions[sym]; ok && p.EntryPrice == currentPrice {
					if p.AlgoID != "" {
						// 部分成交后 placeOCO 已挂保护单(algoId已填), 此时订单可能因剩余量被撤而报 canceled,
						// 但仓位真实存在且有OCO保护, 删记录会导致仓位裸奔(止盈/止损/超时全部失效)。
						// 保留本地记录, 由 placeOCO / SyncFromOKX 继续管理。
						log.Printf("[maker超时] %s 订单canceled但已有OCO保护(algoId=%s), 保留本地仓位不删", sym, p.AlgoID)
						e.mu.Unlock()
						return
					}
					delete(e.positions, sym)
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
		if stState, stErr := e.client.GetOrderState(sym, ordID); stErr == nil &&
			(stState == "filled" || stState == "partially_filled") {
			log.Printf("[maker超时] %s 轮询超时但订单已成交(state=%s)，OCO由placeOCO负责，本goroutine不清理", sym, stState)
			return
		}
		// 确认订单确实未成交，才清理任何已存在的OCO单（防重复挂单残留）
		if algos, err := e.client.GetPendingProtectAlgos(sym); err == nil && len(algos) > 0 {
			for _, a := range algos {
				if algoID, ok := a["algoId"].(string); ok && algoID != "" {
					if err := e.client.CancelAlgos(algoID, sym); err != nil {
						log.Printf("[maker超时] %s 撤OCO失败(algoId=%s): %v", sym, algoID, err)
					} else {
						log.Printf("[maker超时] %s 撤OCO成功(algoId=%s)", sym, algoID)
					}
				}
			}
		}
		if _, cerr := e.client.CancelOrder(sym, ordID); cerr != nil {
			// 撤单失败：可能是"已成交"（51400 has been filled）。
			// 必须查订单状态确认，不能无脑删本地记录——
			// 否则已成交的仓位被删→系统以为没仓→重复开仓→堆积→强平。
			log.Printf("[maker超时] %s 撤单失败: %v，查询订单状态...", sym, cerr)
			state, sErr := e.client.GetOrderState(sym, ordID)
			if sErr != nil {
				// 查询也失败（网络问题），保守保留仓位让placeOCO兜底
				log.Printf("[maker超时] %s 查询订单状态也失败: %v，保留仓位由placeOCO处理", sym, sErr)
			} else if state == "filled" || state == "partially_filled" {
				// 确认已成交：标记Filled，不删记录，让placeOCO接管挂OCO止损
				log.Printf("[maker超时] %s 撤单失败但订单已成交(state=%s)，保留仓位由placeOCO挂止损", sym, state)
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
				log.Printf("[maker超时] %s 撤单失败但订单未成交(state=%s)，放弃信号不再回退市价", sym, state)
				e.mu.Lock()
				if p, ok := e.positions[sym]; ok && p == pos {
					delete(e.positions, sym)
				}
				e.mu.Unlock()
			}
		} else {
			log.Printf("[maker超时] %s 超时未成交，撤单成功，放弃信号(不再市价追单)", sym)
			// 撤单成功=订单被取消，确认未成交，清理本地记录
			e.mu.Lock()
			if p, ok := e.positions[sym]; ok && p == pos {
				delete(e.positions, sym)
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
				log.Printf("[OCO异常] %s panic: %v", sig.Symbol, r)
			}
			// [2026-08-18 Fix] defer 里用 atomic 递减 pendingCount，避免竞态和 slot 泄漏
			atomic.AddInt32(&e.pendingCount, -1)
			// [2026-08-18 Fix] 确保goroutine退出时OCOManaging一定被清除，防止panic导致幽灵持仓永远清不掉
			myPos.OCOManaging = false
		}()
		algoID, fillPrice := e.placeOCO(sig.Symbol, sig.Direction, size, slPct, tpPct, result.OrderID, myPos)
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
			log.Printf("[OCO] %s 仓位已易主或已平仓，放弃本次OCO处理（过期goroutine）", sig.Symbol)
			return
		}
		p := myPos // 已校验：p 就是本次开仓那一笔
		// 限价单超时撤单（fillPrice=0且algoID=""）
		// 修复: 不直接删记录，先查OKX确认仓位是否真的不存在
		if fillPrice == 0 && algoID == "" {
			// 若 pos.AlgoID 已被其他路径(如限价单实际成交后的兜底)写入,
			// 说明 OCO 已存在, 此处原限价单ID查不到成交是正常的, 不重复挂避免双挂race
			if p.AlgoID != "" {
				log.Printf("[OCO] %s 市价追单已挂OCO(algoId=%s), 跳过原限价单兜底分支", sig.Symbol, p.AlgoID)
				p.OCOManaging = false
				e.mu.Unlock()
				return
			}
		// 查OKX确认仓位状态
		// [2026-08-19 修复P1-3] 旧代码 `okxPositions, _ :=` 吞掉 GetPositions 错误：
		// 查询失败(限流/网络)与"真无仓位"不可区分 → 已成交仓位被当幽灵删除+冷却15分钟
		// → SyncFromOKX重导入 → 看门狗判裸奔强平健康仓（KAITO 8/19 12:38-12:39实证）。
		// 查询失败时保留本地记录等下一轮，绝不凭查询失败删仓。
		time.Sleep(2 * time.Second)
		okxPositions, gpErr := e.client.GetPositions("SWAP")
		if gpErr != nil {
			log.Printf("[幽灵核对] %s GetPositions失败(%v)，保留本地记录等下一轮", sig.Symbol, gpErr)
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
				log.Printf("[幽灵持仓修复] %s 限价单已成交但撤单返回空，查询fills", sig.Symbol)
				if fills, err := e.client.GetFills(sig.Symbol); err == nil && len(fills) > 0 {
					for _, f := range fills {
						if f.OrderID == result.OrderID && f.Price > 0 {
							fillPrice = f.Price
							log.Printf("[幽灵持仓修复] %s 找到成交价=%.6f", sig.Symbol, fillPrice)
							break
						}
					}
				}
				if fillPrice == 0 {
					// 还是没找到成交价，用当前市价兜底
					log.Printf("[幽灵持仓修复] %s fills未找到，用信号价兜底", sig.Symbol)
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
				log.Printf("[幽灵持仓] %s 限价单未成交已撤单，删除持仓记录", sig.Symbol)
				myPos.OCOManaging = false
				delete(e.positions, sig.Symbol)
				e.cooldowns[sig.Symbol] = time.Now().Add(15 * time.Minute)
				e.mu.Unlock()
				return
			}
		}
		// 用实际成交价更新入价和止损止盈
		if fillPrice > 0 {
			p.EntryPrice = fillPrice
			if sig.Direction == "buy" {
				p.StopLoss = fillPrice * (1 - slPct/100)
				// TP=999 表示不挂止盈
				if tpPct > 100 {
					p.TakeProfit = 0
				} else {
					p.TakeProfit = fillPrice * (1 + tpPct/100)
				}
			} else {
				p.StopLoss = fillPrice * (1 + slPct/100)
				if tpPct > 100 {
					p.TakeProfit = 0
				} else {
					p.TakeProfit = fillPrice * (1 - tpPct/100)
				}
			}
			log.Printf("[入价更新] %s 信号价=%s→成交价=%s SL=%s TP=%s",
				sig.Symbol, formatPrice(sig.Price), formatPrice(fillPrice), formatPrice(p.StopLoss), formatPrice(p.TakeProfit))
		}
		if algoID != "" {
			p.AlgoID = algoID
			log.Printf("[OCO确认] %s algoId=%s", sig.Symbol, algoID)
		} else {
			// OCO挂单失败，重试3次（每次用下单账户的真实最新价校验SL方向）
			retryOK := false
			for retry := 1; retry <= 3; retry++ {
				log.Printf("[OCO重试] %s 第%d次", sig.Symbol, retry)
				time.Sleep(2 * time.Second)
				// 用成交价算SL/TP
				retrySL, retryTP := calcStops(fillPrice, sig.Direction, slPct, tpPct)
				// 校验SL是否已被价格穿过：OKX会拒(51280/51279)，重试也没用。
				// GetTickerPrice 走 doRequest，自带 x-simulated-trading 头，
				// 拿到的必然是下单账户对应市场的最新价。
				if last, tErr := e.client.GetTickerPrice(sig.Symbol); tErr == nil && last > 0 {
					crossed := (sig.Direction == "buy" && retrySL >= last) ||
						(sig.Direction == "sell" && retrySL <= last)
					if crossed {
						log.Printf("[OCO重试] %s 止损%s已被最新价%s穿过，按止损平仓（不再重试）",
							sig.Symbol, formatPrice(retrySL), formatPrice(last))
						break
					}
				}
				retryAlgoID, _ := e.PlaceOCOWithPrice(sig.Symbol, sig.Direction, size, retrySL, retryTP)
				if retryAlgoID != "" {
					p.AlgoID = retryAlgoID
					p.StopLoss = retrySL
					p.TakeProfit = retryTP
					log.Printf("[OCO重试成功] %s algoId=%s SL=%s TP=%s", sig.Symbol, retryAlgoID, formatPrice(retrySL), formatPrice(retryTP))
					retryOK = true
					break
				}
			}
			if !retryOK {
				log.Printf("[OCO失败] %s 重试3次都失败，标记NeedsStopGuard不立即平(防误杀在最低点)", sig.Symbol)
				// [2026-08-12修复] 旧逻辑: 3次失败立即ClosePosition市价平 → 平在最低点=确定性大亏。
				// 实测 OCO挂单失败无保护共亏$9.34, 其中多笔是限流/网络抖动导致的"假失败"——
				// OKX端其实已挂上OCO, 只是回写algoId失败。
				// 新逻辑: 标记NeedsStopGuard, 由CheckNakedPositions下一轮去OKX查真实OCO状态:
				//   - 若已挂上(查询成功)→回填algoId保留; - 若真裸奔→看门狗(已改:查询失败不误杀)安全处理。
				// 并触发一次延迟重试(placeOCOWithPrice含查重, 若已挂上直接返回algoId)。
				e.mu.Lock()
				if p, ok := e.positions[sig.Symbol]; ok && p == myPos {
					p.NeedsStopGuard = true
				}
				e.mu.Unlock()
				// 延迟重试: 即便前面3次失败, 限流过后这次可能成功
				time.Sleep(5 * time.Second)
				if retryAlgoID, _ := e.PlaceOCOWithPrice(sig.Symbol, sig.Direction, size, sl, tp); retryAlgoID != "" {
					e.mu.Lock()
					if p, ok := e.positions[sig.Symbol]; ok && p == myPos {
						p.AlgoID = retryAlgoID
						p.NeedsStopGuard = false
					}
					e.mu.Unlock()
					log.Printf("[OCO延迟重试成功] %s algoId=%s", sig.Symbol, retryAlgoID)
				} else {
					log.Printf("[OCO延迟重试仍失败] %s 交看门狗下一轮处理(不立即平)", sig.Symbol)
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


// placeOCO 挂OCO止损止盈（返回algoId和实际成交价）
//
// myPos 是调用方那一笔的 Position 指针，用来做身份校验：这个函数最长跑 300 秒，
// 期间同一个币的仓位可能已经换人，不能按 symbol 盲写。
func (e *Executor) placeOCO(symbol, direction string, size float64, slPct, tpPct float64, ordID string, myPos *Position) (string, float64) {
	// [2026-08-20 Fix] 删除 taker 快速路径：所有路径统一走 maker 等成交
	// 原 taker 路径假设"立即成交"，但限价单可能排队，导致 OCO 孤儿单。
	// 修复：统一等 fills 确认成交后再挂 OCO。

	// [2026-08-19 P1-2修复] ordID为空防御：fills按OrderID匹配成交，空ID→永远查不到→仓位永久裸奔。
	if ordID == "" {
		log.Printf("[OCO防御] %s ordID为空，无法查成交，直接返回由看门狗兜底", symbol)
		return "", 0
	}
	// [2026-08-19 Fix] 不再预挂OCO，等限价单成交后再挂保护单。
	// 原因：预挂OCO用信号价算SL/TP，成交价偏差大时OCO会被OKX拒(51280/51279)。
	// 且预挂OCO在限价单未成交时可能被撤单影响，产生孤儿单。
	// 改为：限价单成交 → 用真实成交价算SL/TP → 挂OCO。
	// nakedTimeout 60s / suspectWindow 90s 给挂单链充足时间。

	// [2026-08-20 Fix] 检测成交
	// OKX /trade/fills 接口部分成交时不返回记录，只有全部成交才返回。
	// 用户要求：全部成交后再挂保护单（部分成交期间裸奔）。
	filled := false
	for i := 0; i < 120; i++ {
		time.Sleep(1 * time.Second)

		// 方式1：检查fills（优先，拿到准确成交价）
		fills, err := e.client.GetFills(symbol)
		if err == nil && len(fills) > 0 {
			now := time.Now().UnixMilli()
			for _, f := range fills {
				if f.Symbol == symbol && now-f.Timestamp < 60000 && f.OrderID == ordID {
					filled = true
					break
				}
			}
		}

		// 方式2：fills未返回时，用订单状态兜底（仅检测全部成交）
		if !filled {
			if state, stateErr := e.client.GetOrderState(symbol, ordID); stateErr == nil {
				// [2026-08-20 Fix] 只检测全部成交，部分成交继续等
				if state == "filled" {
					log.Printf("[OCO] %s 成交检测兜底: 订单状态=%s", symbol, state)
					filled = true
				}
				if state == "canceled" {
					log.Printf("[OCO] %s 订单已撤（maker超时），跳过OCO挂单", symbol)
					return "", 0
				}
			}
		}

		if filled {
			e.mu.Lock()
			if p, ok := e.positions[symbol]; ok && p == myPos && !p.Filled {
				p.Filled = true
				p.FilledAt = time.Now()
			}
			e.mu.Unlock()
			break
		}
	}

	// [2026-08-19 修复P1-3] 51400 = 订单"已成交/已撤/不存在"。撤单报51400时很可能
	// 订单其实已成交（KAITO 8/19 12:38实证：撤单返回51400 has been filled，
	// 却被当未成交走了幽灵删除→看门狗误杀健康仓）。此时继续查fills确认，
	// 不再无脑按未成交放弃。
	maybeFilled := false
	if !filled {
		log.Printf("[OCO] %s 限价单120秒未成交，撤单 ordId=%s", symbol, ordID)
		if _, err := e.client.CancelOrder(symbol, ordID); err != nil {
			if strings.Contains(err.Error(), "51400") {
				// 51400 = "The order has been filled, canceled or does not exist."
				// 不代表作成交，必须查订单状态确认
				log.Printf("[撤单] %s 报51400，查订单状态确认", symbol)
				if state, sErr := e.client.GetOrderState(symbol, ordID); sErr == nil {
					if state == "canceled" {
						// 可能是部分成交后撤，需查 OKX 确认是否有仓位
						if okxPos, posErr := e.client.GetPositions("SWAP"); posErr == nil {
							for _, op := range okxPos {
								if op.Symbol == symbol && op.Size != 0 {
									log.Printf("[撤单] %s 订单已撤但有仓位(部分成交)，继续挂OCO", symbol)
									maybeFilled = true
									goto doneChecking
								}
							}
						}
						log.Printf("[撤单] %s 确认已撤（无仓位），跳过OCO挂单", symbol)
						return "", 0
					doneChecking:
					}
					if state == "filled" || state == "partially_filled" {
						log.Printf("[撤单] %s 确认已成交(state=%s)，继续挂OCO", symbol, state)
						maybeFilled = true
					} else {
						log.Printf("[撤单] %s 状态=%s（非成交），跳过OCO挂单", symbol, state)
						return "", 0
					}
				} else {
					// 查询失败，保守跳过（防孤儿单）
					log.Printf("[撤单] %s 查状态失败，保守跳过OCO挂单", symbol)
					return "", 0
				}
			} else {
				log.Printf("[撤单] %s ordId=%s 失败: %v", symbol, ordID, err)
				return "", 0
			}
		} else {
			log.Printf("[撤单] %s ordId=%s", symbol, ordID)
			return "", 0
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
		fills, _ := e.client.GetFills(symbol)
		now := time.Now().UnixMilli()
		var sumSz, sumNotional float64
		found := false
		for _, f := range fills {
			// OrderID 精确匹配 + 60秒时间窗：能过这两道的必然是本单的真实成交，
			// 成交价就是交易所的 ground truth。同一订单的多段部分成交按量累加。
			if f.Symbol == symbol && now-f.Timestamp < 60000 && f.OrderID == ordID {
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
	// [2026-08-20 Fix] 部分成交兜底：fills API 只返回全部成交记录时，
	// 用当前市价作为部分成交的近似成交价（比信号价更接近真实成交）
	if !matchedAny && fillPrice <= 0 {
		if lastPrice, tickerErr := e.client.GetTickerPrice(symbol); tickerErr == nil && lastPrice > 0 {
			log.Printf("[OCO] %s fills未返回记录，用当前市价%.6f兜底(部分成交场景)", symbol, lastPrice)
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
			return "", 0
		}
		log.Printf("[OCO] %s fills API获取失败，用信号价%.6f兜底挂OCO", symbol, expectedPrice)
		fillPrice = expectedPrice
	}

	// 用实际成交价重算SL/TP
	var sl, tp float64
	if direction == "buy" {
		sl = fillPrice * (1 - slPct/100)
		if tpPct > 100 {
			tp = 0
		} else {
			tp = fillPrice * (1 + tpPct/100)
		}
	} else {
		sl = fillPrice * (1 + slPct/100)
		if tpPct > 100 {
			tp = 0
		} else {
			tp = fillPrice * (1 - tpPct/100)
		}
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
		log.Printf("[滑点警告] %s 偏差%.2f%% > 1%%，平仓", symbol, slippage)
		// 延迟平仓（等OCO挂好再平）
		defer func() {
			time.Sleep(2 * time.Second)
			e.ClosePosition(symbol, fmt.Sprintf("滑点过大%.2f%%", slippage))
		}()
	} else if slippage > 0.3 {
		log.Printf("[滑点警告] %s 偏差%.2f%% > 0.3%%", symbol, slippage)
	}

	// 部分成交检测：用实际成交张数更新持仓记录
	if fillSize < size {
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

	log.Printf("[OCO] %s 成交价=%s 成交张数=%.4g SL=%s TP=%s 滑点=%.2f%%", symbol, formatPrice(fillPrice), fillSize, formatPrice(sl), formatPrice(tp), slippage)

	// [2026-08-19 Fix] 不再预挂OCO，等限价单成交后再挂保护单
	// [2026-08-19 修复P3] 查重失败≠无单：贸然挂可能双挂，两单都触发时第二单会在
	// net模式下反向开仓。查询失败时本轮不挂，交重试链/看门狗处理。
	existing, exErr := e.client.GetPendingProtectAlgos(symbol)
	if exErr != nil {
		log.Printf("[OCO] %s 查已有保护单失败(%v)，本轮不挂防双挂，交重试链", symbol, exErr)
		return "", fillPrice
	}
	if len(existing) > 0 {
		log.Printf("[OCO] %s 已有OCO单，跳过", symbol)
		return "", fillPrice
	}

	side := "sell"
	if direction == "sell" {
		side = "buy"
	}
	szStr := formatSize(fillSize, e.lotSzOf(symbol)) // 用实际成交张数，非原始size
	slStr := formatPrice(sl)
	tpStr := formatPrice(tp)

	// 区分 TP=0 场景：tp<=0 表示不挂止盈，必须走 trigger order（PlaceAlgoOrder 要求 tpTriggerPx>0）
	var result *okx.AlgoOrderResult
	var err error
	if tp > 0 {
		result, err = e.client.PlaceAlgoOrder(symbol, side, "", szStr, tpStr, tpLimitPx(tp), slStr, slOrdPxMarket)
	} else {
		result, err = e.client.PlaceTriggerOrder(symbol, side, "", szStr, slStr, slOrdPxMarket)
	}
	if err != nil {
		log.Printf("[OCO] 挂单失败 %s: %v", symbol, err)
		return "", fillPrice
	}

	log.Printf("[OCO] %s 已挂 SL=%s(市价) TP=%s(限价) algoId=%s",
		symbol, formatPrice(sl), formatPrice(tp), result.AlgoID)
	return result.AlgoID, fillPrice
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
func tpLimitPx(tp float64) string {
	if tp <= 0 {
		return ""
	}
	return formatPrice(tp)
}

// slOrdPxMarket 止损委托价固定市价。OKX 用 "-1" 表示市价委托。
const slOrdPxMarket = "-1"

// placeOCOWithPrice 用预计算的SL/TP直接挂OCO（重试用，不重新获取成交价）
// PlaceOCOWithPrice 用预计算的SL/TP直接挂OCO（导出方法，供 engine 启动对账调用）
func (e *Executor) PlaceOCOWithPrice(symbol, direction string, size float64, sl, tp float64) (string, float64) {
	// [2026-08-24 修复] 校验TP相对当前市价合法性:
	// OKX拒绝 TP触发价在市价另一侧(做空TP≥现价 / 做多TP≤现价), 报51277.
	// 若越界则降到市价内侧0.1%(至少能挂上), 仍不合法则置0(只挂SL).
	if curPx, tErr := e.client.GetTickerPrice(symbol); tErr == nil && curPx > 0 {
		if direction == "sell" && tp >= curPx && tp > 0 {
			tpAdj := curPx * 0.999
			if tpAdj < curPx {
				tp = tpAdj
			} else {
				tp = 0
			}
		} else if direction == "buy" && tp <= curPx && tp > 0 {
			tpAdj := curPx * 1.001
			if tpAdj > curPx {
				tp = tpAdj
			} else {
				tp = 0
			}
		}
	}
	// 确认没有已存在的OCO单（防重复挂单）。
	// [2026-08-19 修复P3] 查询失败≠无单，失败时不挂（防双挂反向开仓），交看门狗。
	existing, exErr := e.client.GetPendingProtectAlgos(symbol)
	if exErr != nil {
		log.Printf("[OCO重试] %s 查已有保护单失败(%v)，本轮不挂", symbol, exErr)
		return "", 0
	}
	if len(existing) > 0 {
		if id, ok := existing[0]["algoId"].(string); ok && id != "" {
			log.Printf("[OCO] %s 已有OCO单(algoId=%s)，复用不重复挂", symbol, id)
			return id, 0
		}
		log.Printf("[OCO] %s 已有OCO单但取不到algoId，跳过", symbol)
		return "", 0
	}

	side := "sell"
	if direction == "sell" {
		side = "buy"
	}
	szStr := formatSize(size, e.lotSzOf(symbol))
	slStr := formatPrice(sl)

	// TP=0 表示不挂止盈，用 trigger order 只挂止损
	var result *okx.AlgoOrderResult
	var err error
	if tp > 0 {
		tpStr := formatPrice(tp)
		result, err = e.client.PlaceAlgoOrder(symbol, side, "", szStr, tpStr, tpLimitPx(tp), slStr, slOrdPxMarket)
	} else {
		result, err = e.client.PlaceTriggerOrder(symbol, side, "", szStr, slStr, slOrdPxMarket)
	}
	if err != nil {
		log.Printf("[OCO重试] 挂单失败 %s: %v", symbol, err)
		return "", 0
	}

	log.Printf("[OCO重试] %s 已挂 SL=%s(市价) TP=%s(限价) algoId=%s",
		symbol, formatPrice(sl), formatPrice(tp), result.AlgoID)
	return result.AlgoID, 0
}

// reconcileByFills 查 OKX 成交记录拿真实平仓价，统一处理「仓位已不存在(51023)」场景。
// 【2026-08-13 v1.34.49 P0-1】抽出自 ClosePosition 的 51023 分支与 SyncFromOKX 的强平补记，
// 两处共用同一套逻辑：按方向过滤最近24h平仓成交 → ±50%偏离检查 → 重算pnl记账。
// 消除旧代码「强平 vs 自己OCO止损」归因混乱，且 OKX 限流查不到 fills 时不编造盈亏、不入黑名单死等。
// 返回值: (exitPx, ok) —— ok=false 表示查不到真实成交价(限流/尚未成交)，调用方应标待对账不入账面。
func (e *Executor) reconcileByFills(pos *Position) (float64, bool) {
	time.Sleep(1 * time.Second) // 等 OKX 把 OCO/强平成交落库(常延迟)
	fills, err := e.client.GetFills(pos.Symbol)
	if err != nil || len(fills) == 0 {
		return 0, false
	}
	now := time.Now().UnixMilli()
	for _, f := range fills {
		// 按方向过滤：平仓成交 side 与持仓 side 相反(做空 pos=sell 平仓是 buy)
		if f.Symbol == pos.Symbol && f.Side != pos.Side && now-f.Timestamp < 86400000 && f.Price > 0 {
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
			return f.Price, true
		}
	}
	return 0, false
}

// ClosePosition 平仓（防重入：同一symbol同时只能一个goroutine在平）
func (e *Executor) ClosePosition(symbol, reason string) error {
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

	// 函数结束时重置Closing标记（无论成功失败）
	defer func() {
		e.mu.Lock()
		if p, ok := e.positions[symbol]; ok {
			p.Closing = false
		}
		e.mu.Unlock()
	}()

	// 取消OCO单：优先用本地记录的algoId直接撤（不依赖OKX查询，避免查询失败漏撤导致残留单）
	// 【修复2026-08-12】原逻辑先查GetPendingAlgos，查到空就跳过撤单，OKX偶发超时/429时
	// OCO单漏撤→现货平了但OCO保护单还挂在OKX→用户APP里看到残留单(AXTI实测)。
	// 现改为：pos.AlgoID非空→强制重试撤3次；再兜底查一次OKX把残留清掉。
	if pos.AlgoID != "" {
		for attempt := 0; attempt < 3; attempt++ {
			if err := e.client.CancelAlgos(pos.AlgoID, symbol); err != nil {
				if strings.Contains(err.Error(), "51400") {
					log.Printf("[平仓] %s 取消OCO返回51400(已成交/已撤/不存在), 不再重试", symbol)
					break
				}
				log.Printf("[平仓] 取消OCO重试 %s algoId=%s (第%d次): %v", symbol, pos.AlgoID, attempt+1, err)
				time.Sleep(1 * time.Second)
			} else {
				log.Printf("[平仓] 取消OCO成功 %s algoId=%s", symbol, pos.AlgoID)
				break
			}
		}
	}
	// 兜底：再查一次OKX确认没有残留OCO单（查询成功才处理；查不到不误删）
	if algos, aerr := e.client.GetPendingProtectAlgos(symbol); aerr == nil {
		for _, algo := range algos {
			if algoId, ok := algo["algoId"]; ok {
				if id, ok := algoId.(string); ok && id != "" {
					if err := e.client.CancelAlgos(id, symbol); err != nil {
						log.Printf("[平仓] 兜底取消OCO失败 %s algoId=%s: %v", symbol, id, err)
					} else {
						log.Printf("[平仓] 兜底取消OCO成功 %s algoId=%s", symbol, id)
					}
				}
			}
		}
	}

	// 取消该合约所有挂单（不能只查limit：reduceOnly的market单也会挡住close-position→51115）
	if pendingOrders, err := e.client.GetPendingOrders(symbol); err == nil {
		for _, ord := range pendingOrders {
			if ordId, ok := ord["ordId"]; ok {
				if id, ok := ordId.(string); ok && id != "" {
					if _, err := e.client.CancelOrder(symbol, id); err != nil {
						log.Printf("[平仓] 取消挂单失败 %s ordId=%s: %v", symbol, id, err)
					} else {
						log.Printf("[平仓] 取消挂单成功 %s ordId=%s", symbol, id)
					}
				}
			}
		}
	}

	// 平仓（单向持仓模式，不传posSide）
	if err := e.client.ClosePosition(symbol, "isolated", ""); err != nil {
		// 51108: 仓位超出市价平仓限额 → 拆单平仓（避免 ClosePosition ↔ ClosePositionLimit 死循环）
		if strings.Contains(err.Error(), "51108") {
			log.Printf("[平仓] %s 仓位超出市价限额(51108)，拆单平仓", symbol)
			return e.closePositionSplit(symbol, reason+"(51108拆单)")
		}
		// 51023: 仓位已不存在（被OCO/强平/手动平掉），查fills获取真实盈亏
		if strings.Contains(err.Error(), "51023") {
			log.Printf("[平仓] %s OKX仓位已不存在，查询成交记录...", symbol)
			exitPrice, ok := e.reconcileByFills(pos)
			if !ok {
				// 查不到真实成交价: 不编造盈亏、不落库; 标待对账+冷却, 下一轮SyncFromOKX再补记
				log.Printf("[平仓] %s 仓位已不存在但查不到成交记录，删除本地记录（盈亏以OKX账单为准，不记账）", symbol)
				if e.onCloseLog != nil {
					e.onCloseLog(fmt.Sprintf("[平仓] %s %s 成交价待核对 原因=OCO/强平", symbol, pos.Side))
				}
				e.mu.Lock()
				delete(e.positions, symbol)
				e.cooldowns[symbol] = time.Now().Add(15 * time.Minute)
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
			log.Printf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=OCO/强平(51023)",
				symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100)
			// 推送平仓日志到前端
			closeMsg := fmt.Sprintf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=OCO/强平",
				symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100)
			if e.onCloseLog != nil {
				e.onCloseLog(closeMsg)
			}
			// 写入交易记录
			e.recordTrade(pos, exitPrice, pnl, "OCO/强平(51023)")
			e.setCooldownByPnl(symbol, pnl)
			e.mu.Lock()
			delete(e.positions, symbol)
			e.blacklist[symbol] = time.Now().Add(30 * time.Minute)
			e.mu.Unlock()
			if e.onCloseSync != nil {
				go e.onCloseSync()
			}
			return nil
		}
		// 51115: 有挂起的平仓单，先取消再重试
		if strings.Contains(err.Error(), "51115") {
			log.Printf("[平仓] %s 有挂起平仓单，取消后重试", symbol)
			// 取消所有挂单（含 reduceOnly 的 market 单——只查 limit 会漏掉，这是之前卡死的根因）
			if orders, oErr := e.client.GetPendingOrders(symbol); oErr == nil {
				for _, ord := range orders {
					if ordId, ok := ord["ordId"]; ok {
						if id, ok := ordId.(string); ok && id != "" {
							e.client.CancelOrder(symbol, id)
							log.Printf("[平仓] %s 取消挂单 %s (%v)", symbol, id, ord["ordType"])
						}
					}
				}
			}
			// 取消所有pending OCO单（algo order，不是普通限价单）
			if algos, aErr := e.client.GetPendingProtectAlgos(symbol); aErr == nil {
				for _, algo := range algos {
					if algoId, ok := algo["algoId"]; ok {
						if id, ok := algoId.(string); ok && id != "" {
							e.client.CancelAlgos(id, symbol)
							log.Printf("[平仓] %s 取消OCO单 %s", symbol, id)
						}
					}
				}
			}
			time.Sleep(2 * time.Second)
			// 重试平仓
			if err2 := e.client.ClosePosition(symbol, "isolated", ""); err2 != nil {
				log.Printf("[平仓] 重试失败 %s: %v", symbol, err2)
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
						log.Printf("[平仓] %s OKX已无此仓位，删除本地记录（盈亏以OKX账单为准）", symbol)
						e.mu.Lock()
						delete(e.positions, symbol)
						e.cooldowns[symbol] = time.Now().Add(5 * time.Minute)
						e.mu.Unlock()
						if e.onCloseSync != nil {
							go e.onCloseSync()
						}
						return nil
					}
				}
				e.mu.Lock()
				e.cooldowns[symbol] = time.Now().Add(5 * time.Minute)
				e.mu.Unlock()
				return err2
			}
		} else {
			// 网络超时(context deadline exceeded)/unexpected EOF/其他错误：
			// 请求超时 ≠ OKX 没执行。close-position 幂等性差，OKX 可能已平只是响应没回来。
			// 必须对账：查 OKX 真实仓位，已平就删本地记录，否则本地会一直留着幽灵仓位，
			// 导致余额不对、反复重试平一个不存在的仓。51023/51115 分支都有对账，唯独这条漏了。
			// 2026-08-02 15:00 后 OKX 大面积超时，APLD/LQTY/EWZ/NG 平仓请求超时但 OKX 可能已成交。
			log.Printf("[平仓] %s 平仓请求失败(%v)，对账OKX真实仓位", symbol, err)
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
					log.Printf("[平仓] %s 对账确认OKX已平仓（请求超时但已成交），删除本地记录", symbol)
					// 查fills获取真实成交价记账（对齐51023分支）
					time.Sleep(1 * time.Second)
					fills, _ := e.client.GetFills(symbol)
					exitPrice := 0.0
					nowMs := time.Now().UnixMilli()
					if len(fills) > 0 {
						for _, f := range fills {
							if f.Symbol == symbol && nowMs-f.Timestamp < 60000 && f.Price > 0 {
								exitPrice = f.Price
								break
							}
						}
					}
					if exitPrice > 0 {
						var pnl float64
						if pos.Side == "buy" {
							pnl = (exitPrice/pos.EntryPrice - 1) - e.fee*2
						} else {
							pnl = (1 - exitPrice/pos.EntryPrice) - e.fee*2
						}
						log.Printf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s(请求超时已成交)",
							symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason)
						if e.onCloseLog != nil {
							e.onCloseLog(fmt.Sprintf("[平仓] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s",
								symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason))
						}
						e.recordTrade(pos, exitPrice, pnl, reason+"(超时已成交)")
						e.setCooldownByPnl(symbol, pnl)
					} else {
						// 没有真实成交价就不编造盈亏、不记账（对齐正常平仓路径exitPrice<=0的处理）
						log.Printf("[平仓] %s %s 已平仓但成交价未知(fills无60秒内记录) 原因=%s 盈亏以OKX账单为准",
							symbol, pos.Side, reason)
						if e.onCloseLog != nil {
							e.onCloseLog(fmt.Sprintf("[平仓] %s %s 成交价待核对 原因=%s", symbol, pos.Side, reason))
						}
						e.mu.Lock()
						e.cooldowns[symbol] = time.Now().Add(5 * time.Minute)
						e.mu.Unlock()
					}
					e.mu.Lock()
					delete(e.positions, symbol)
					e.mu.Unlock()
					if e.onCloseSync != nil {
						go e.onCloseSync()
					}
					return nil
				}
			}
			// 对账失败(也超时)或OKX仍有仓位 → 保持本地记录，设冷却等重试。
			// 对账失败时靠 SyncFromOKX 兜底清理幽灵持仓（它已有删除OKX已无但本地有的逻辑）。
			log.Printf("[平仓] %s 对账未确认已平，保持本地记录等重试: %v", symbol, err)
			e.mu.Lock()
			e.cooldowns[symbol] = time.Now().Add(5 * time.Minute)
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
	if pos.AlgoID != "" {
		if err := e.client.CancelAlgos(pos.AlgoID, symbol); err != nil {
			log.Printf("[平仓] 最终撤OCO重试 %s algoId=%s: %v", symbol, pos.AlgoID, err)
		} else {
			log.Printf("[平仓] 最终撤OCO成功(持仓层) %s algoId=%s", symbol, pos.AlgoID)
		}
	}
	// 兜底: 查OKX该币所有pending OCO并撤(覆盖race中AlgoID为空但OCO已上链的情况)
	if algos, aerr := e.client.GetPendingProtectAlgos(symbol); aerr == nil {
		for _, algo := range algos {
			if aid, ok := algo["algoId"].(string); ok && aid != "" {
				if cerr := e.client.CancelAlgos(aid, symbol); cerr != nil {
					log.Printf("[平仓] 最终兜底撤OCO失败 %s algoId=%s: %v", symbol, aid, cerr)
				} else {
					log.Printf("[平仓] 最终兜底撤OCO成功 %s algoId=%s", symbol, aid)
				}
			}
		}
	}
	// 延迟重试: 覆盖OCO在平仓完成后才上链的极端race(异步挂单goroutine被API拥塞延迟,
	// 同步兜底查不到→漏撤→孤儿单残留)。3s后重试, 最多10次(约30s窗口), 只盯本symbol零风暴。
	// [2026-08-18 Fix] 延长到30s窗口, 给OKX端OCO上链留更充裕的时间, 降低孤儿单残留概率。
	// 若进程在重试期间被杀, 重启时engine.Start()的清理段(无活持仓币的OCO全撤)兜底。
	go func() {
		// [2026-08-29 F-03 Fix] 重试窗口从30秒延长到60秒(12次×5秒)，覆盖OCO上链延迟
		for attempt := 0; attempt < 12; attempt++ {
			time.Sleep(5 * time.Second)
			algos, aerr := e.client.GetPendingProtectAlgos(symbol)
			if aerr != nil {
				continue
			}
			cleaned := false
			for _, algo := range algos {
				if aid, ok := algo["algoId"].(string); ok && aid != "" {
					if cerr := e.client.CancelAlgos(aid, symbol); cerr == nil {
						log.Printf("[平仓] 延迟撤OCO成功 %s algoId=%s (第%d次重试)", symbol, aid, attempt+1)
						cleaned = true
					}
				}
			}
			if cleaned {
				return
			}
		}
	}()

	// 平仓成功，删除本地记录
	e.mu.Lock()
	delete(e.positions, symbol)
	// 加黑名单30分钟：防止刚平完立刻被新信号反手重开同一币
	// 【修复2026-08-12】实测KAITO平完(OCO/强平-4u)后立刻反手再开→二次亏损。
	// 平完应冷却，不让同一币马上回来(尤其亏损单)。30分钟足够OKX完成清算。
	e.blacklist[symbol] = time.Now().Add(30 * time.Minute)
	e.mu.Unlock()

	// 通知engine同步余额
	if e.onCloseSync != nil {
		go e.onCloseSync()
	}

	// 查fills获取成交价（只取最近60秒内的成交）
	time.Sleep(1 * time.Second)
	fills, _ := e.client.GetFills(symbol)
	exitPrice := 0.0
	now := time.Now().UnixMilli()
	if len(fills) > 0 {
		for _, f := range fills {
			// 【修复】必须按方向过滤：平仓成交的 side 与持仓 side 相反
			// （做空 pos.Side=sell 的平仓成交是 buy，做多 pos.Side=buy 的平仓是 sell）。
			// 不按方向过滤会取到开仓那笔成交价，导致盈亏算反/算错。
			if f.Symbol == symbol && f.Side != pos.Side && now-f.Timestamp < 60000 && f.Price > 0 {
				exitPrice = f.Price
				break
			}
		}
	}

	// 拿不到真实成交价时绝不能拿 EntryPrice 顶替：
	// 那会产出 入==出、盈亏≈-手续费 的假记录并写进 trades.db，
	// 实测污染了 240/627 条平仓记录，让所有盈亏统计失真。
	// [2026-08-19 修复P2-2] 60s 窗口拿不到时先用 reconcileByFills 兜底（24h窗口+
	// 方向过滤），仍拿不到才放弃记账。旧逻辑直接放弃 → 大量平仓盈亏永久不入库
	// （当天CRO看门狗平仓、KAITO平仓均"成交价待核对不记账"）。
	if exitPrice <= 0 {
		exitPrice, _ = e.reconcileByFills(pos)
	}
	if exitPrice <= 0 {
		log.Printf("[平仓] %s %s 已平仓但成交价未知(fills+reconcile均无记录) 原因=%s 写入待对账记录",
			symbol, pos.Side, reason)
		if e.onCloseLog != nil {
			e.onCloseLog(fmt.Sprintf("[平仓] %s %s 成交价待核对 原因=%s", symbol, pos.Side, reason))
		}
		// [2026-08-29 F-05 Fix] 拿不到真实成交价时不放弃记账，写 PENDING_RECONCILE 临时记录
		// 避免 trades.db 大面积缺失平仓记录导致盈亏统计失真；SyncFromOKX/看门狗后续用真实成交价补全
		if e.db != nil {
			acct := "live"
			if e.client != nil && e.client.IsDemo() {
				acct = "demo"
			}
			_ = e.db.InsertTrade(pos.Symbol, pos.Side, pos.EntryPrice, 0, pos.Size, 0, 0,
				"PENDING_RECONCILE", pos.Leverage, e.fee, pos.EntryTime, e.Version, acct)
		}
		e.mu.Lock()
		e.cooldowns[symbol] = time.Now().Add(5 * time.Minute)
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
		e.onCloseLog(closeMsg)
	}

	// 写入交易记录
	e.recordTrade(pos, exitPrice, pnl, reason)
	e.setCooldownByPnl(symbol, pnl)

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
		return e.ClosePosition(symbol, reason)
	}

	batches := int(sz / perBatch)
	if sz > float64(batches)*perBatch {
		batches++
	}
	side := "sell"
	if pos.Side == "sell" {
		side = "buy"
	}
	log.Printf("[平仓-拆单] %s 仓位%d张分%d批限价平仓(side=%s)", symbol, int(sz), batches, side)

	// 获取当前价用于限价
	px, _ := e.client.GetTickerPrice(symbol)
	if px <= 0 {
		px = pos.EntryPrice
	}
	// 限价设±0.5%确保成交（做空平→低于入场价，做多平→高于入场价）
	if side == "sell" {
		px = px * 0.995
	} else {
		px = px * 1.005
	}
	pxStr := fmt.Sprintf("%.10g", px)

	for i := 0; i < batches; i++ {
		batchSz := perBatch
		if i == batches-1 {
			batchSz = sz - float64(i)*perBatch
		}
		szStr := formatSize(batchSz, e.lotSzOf(symbol))
		if _, err := e.client.PlaceOrderReduceOnly(symbol, side, "limit", szStr, pxStr); err != nil {
			log.Printf("[平仓-拆单] %s 第%d批失败: %v", symbol, i+1, err)
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil
}

// ClosePositionLimit 超时平仓专用: 先尝试限价maker平仓(吃0.02%费率, 比市价taker0.05%省),
// 若15秒内未成交则撤单转市价兜底(ClosePosition自带完整销账)。
// 其他平仓路径(盈利回撤/移动止损/SL触发)仍走 ClosePosition(市价, 保证止损速度), 本函数只服务超时分支。
//
// 严谨性: 限价成交后走 settleFilledClose 销账(查fills记账), 不重复下市价单; 未成交才转 ClosePosition。
// 不改动 ClosePosition 任何逻辑, 避免其他路径行为分叉。
func (e *Executor) ClosePositionLimit(symbol, reason string) error {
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
	defer func() {
		e.mu.Lock()
		if p, ok := e.positions[symbol]; ok {
			p.Closing = false
		}
		e.mu.Unlock()
	}()

	// 1. 取消OCO单与挂单(避免限价平仓单与残留挂单冲突, 同 ClosePosition 逻辑)
	algos, _ := e.client.GetPendingProtectAlgos(symbol)
	for _, algo := range algos {
		if algoId, ok := algo["algoId"]; ok {
			if id, ok := algoId.(string); ok && id != "" {
				if err := e.client.CancelAlgos(id, symbol); err != nil {
					log.Printf("[平仓-限价] 取消OCO失败 %s algoId=%s: %v", symbol, id, err)
				}
			}
		}
	}
	if pendingOrders, err := e.client.GetPendingOrders(symbol); err == nil {
		for _, ord := range pendingOrders {
			if ordId, ok := ord["ordId"]; ok {
				if id, ok := ordId.(string); ok && id != "" {
					if _, err := e.client.CancelOrder(symbol, id); err != nil {
						log.Printf("[平仓-限价] 取消挂单失败 %s ordId=%s: %v", symbol, id, err)
					}
				}
			}
		}
	}

	// 2. 取当前价, 挂限价maker平仓单(平仓方向与持仓相反)
	// [2026-08-19 修复P0-2] 用 PlaceOrderReduceOnly：net模式下普通限价平仓单占新保证金，
	// 满仓时51008永远挂不出(CRO 8/19实证)。reduceOnly平仓单不占新保证金。
	px, perr := e.client.GetTickerPrice(symbol)
	if perr != nil || px <= 0 {
		log.Printf("[平仓-限价] %s 取价失败(%v), 转市价兜底", symbol, perr)
		return e.marketCloseFallback(symbol, reason)
	}
	closeSide := "sell"
	if pos.Side == "sell" {
		closeSide = "buy"
	}
	szStr := formatSize(pos.Size, e.lotSzOf(symbol))
	pxStr := formatPrice(px)
	if _, oerr := e.client.PlaceOrderReduceOnly(symbol, closeSide, "limit", szStr, pxStr); oerr != nil {
		log.Printf("[平仓-限价] %s 限价挂单失败(%v), 转市价兜底", symbol, oerr)
		return e.marketCloseFallback(symbol, reason)
	}
	log.Printf("[平仓-限价] %s %s 限价挂单 px=%s 尝试maker平仓(省手续费)", symbol, pos.Side, pxStr)

	// 3. 等15秒查成交(限价单需时间撮合, 开仓限价单实测最多80秒, 平仓流动性更好通常数秒)
	time.Sleep(15 * time.Second)
	fills, _ := e.client.GetFills(symbol)
	now := time.Now().UnixMilli()
	filled := false
	for _, f := range fills {
		if f.Symbol == symbol && f.Side != pos.Side && now-f.Timestamp < 15000 && f.Price > 0 {
			filled = true
			break
		}
	}
	if filled {
		log.Printf("[平仓-限价] %s %s 限价成交, 销账", symbol, pos.Side)
		return e.settleFilledClose(symbol, reason)
	}

	// 4. 未成交: 撤限价单转市价兜底(市价单保证平仓成功, 自带完整销账)
	if orders, err := e.client.GetPendingOrders(symbol); err == nil {
		for _, ord := range orders {
			if ordId, ok := ord["ordId"]; ok {
				if id, ok := ordId.(string); ok && id != "" {
					e.client.CancelOrder(symbol, id)
				}
			}
		}
	}
	log.Printf("[平仓-限价] %s %s 15秒未成交, 转市价兜底", symbol, pos.Side)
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
	fills, _ := e.client.GetFills(symbol)
	exitPrice := 0.0
	now := time.Now().UnixMilli()
	if len(fills) > 0 {
		for _, f := range fills {
			if f.Symbol == symbol && f.Side != pos.Side && now-f.Timestamp < 60000 && f.Price > 0 {
				exitPrice = f.Price
				break
			}
		}
	}
	if exitPrice <= 0 {
		log.Printf("[平仓-限价] %s %s 已成交但成交价未知(fills无60秒内记录), 删记录不记账", symbol, pos.Side)
		e.mu.Lock()
		delete(e.positions, symbol)
		e.mu.Unlock()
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
		e.onCloseLog(fmt.Sprintf("[平仓-限价] %s %s 入=%s 出=%s 盈亏=%.2f%% 原因=%s",
			symbol, pos.Side, formatPrice(pos.EntryPrice), formatPrice(exitPrice), pnl*100, reason))
	}
	e.recordTrade(pos, exitPrice, pnl, reason)
	e.setCooldownByPnl(symbol, pnl)
	e.mu.Lock()
	delete(e.positions, symbol)
	e.mu.Unlock()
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
func (e *Executor) setCooldownByPnl(symbol string, pnl float64) {
	cooldown := 15 * time.Minute
	if pnl >= 0 {
		cooldown = 3 * time.Minute // 盈利 3 分钟（=1根5m）
	}
	e.mu.Lock()
	e.cooldowns[symbol] = time.Now().Add(cooldown)
	e.mu.Unlock()

	// 记录平仓时间（防幽灵仓重新导入）
	e.recentClosesMu.Lock()
	e.recentCloses[symbol] = time.Now().Unix()
	e.recentClosesMu.Unlock()
}

// nakedSuspect 一个疑似裸奔（无 OCO 保护）的持仓
type nakedSuspect struct {
	Symbol string
	Age    time.Duration
}

// nakedSuspects 挑出「已成交、无 AlgoID、不在平仓中、且成交后超过 timeout」的仓位。
// 单独拆出来是为了能脱离交易所做单元验证。
//
// 必须同时看 Filled 和 FilledAt：
//   - 只看 AlgoID=="" 会把还在盘口排队的限价单也算进来（positions 记录在挂单
//     那一刻就写了），15 秒一到就撤单，实测 07-31 有 20/119 张单是这么没的。
//   - age 必须从 FilledAt 起算。用 EntryTime 的话，一张排了 80 秒才成交的单
//     刚成交就 age=80s > 15s，OCO 还没挂完就被平掉。
func (e *Executor) nakedSuspects(now time.Time, timeout time.Duration) []nakedSuspect {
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
			since = p.EntryTime // 引擎重启由 SyncFromOKX 恢复的老仓位没有 FilledAt
		}
		if age := now.Sub(since); age > timeout {
			out = append(out, nakedSuspect{sym, age})
		}
	}
	return out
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
func (e *Executor) CheckNakedPositions() {
	// [2026-08-19 Fix] nakedTimeout 15s→60s：placeOCO 最长跑120s（3s轮询×40次），
	// 原15s阈值在正常挂单期间就会触发误判。60s给挂单链充足时间。
	const nakedTimeout = 60 * time.Second
	// [2026-08-19 Fix] suspectWindow 30s→90s：需要连续2轮都查到空列表才判裸奔。
	// 原30s在OKX限流恢复期间会误杀（限流可能持续1-2分钟）。
	const suspectWindow = 90 * time.Second

	for _, s := range e.nakedSuspects(time.Now(), nakedTimeout) {
		// 本地 AlgoID 为空不等于交易所没单（重试成功但回写失败、引擎重启丢内存）。
		// 先查交易所，确认真的裸着才平。
		algos, err := e.client.GetPendingProtectAlgos(s.Symbol)
		if err != nil {
			// [2026-08-12修复] 查询失败(限流/抖动): 查不到≠没单，保守跳过本轮，不误杀。
			log.Printf("[OCO看门狗] %s 查询OCO失败(err=%v)，保守跳过本轮", s.Symbol, err)
			continue
		}
		if len(algos) > 0 {
			if id, ok := algos[0]["algoId"].(string); ok && id != "" {
				e.UpdatePositionField(s.Symbol, func(p *Position) { p.AlgoID = id })
				log.Printf("[OCO看门狗] %s 交易所已有OCO，回填 algoId=%s", s.Symbol, id)
			}
			// 有单: 重置嫌疑时间戳, 下一轮重新计时
			e.UpdatePositionField(s.Symbol, func(p *Position) { p.NakedSuspectSince = time.Time{} })
			continue
		}
		// 空列表: 可能真裸奔, 也可能OKX限流返回空(非err)。不立即判裸奔。
		// 记录首次嫌疑时间, 连续2轮(≥suspectWindow)都查到空才强平。
		now := time.Now()
		firstSuspect := false
		e.UpdatePositionField(s.Symbol, func(p *Position) {
			if p.NakedSuspectSince.IsZero() {
				p.NakedSuspectSince = now
				firstSuspect = true
			}
		})
		if firstSuspect {
			log.Printf("[OCO看门狗] %s 空列表(疑似裸奔)，首次标记，等下一轮确认(防限流误杀)", s.Symbol)
			continue
		}
		var since time.Time
		e.UpdatePositionField(s.Symbol, func(p *Position) { since = p.NakedSuspectSince })
		if now.Sub(since) < suspectWindow {
			// 不足2轮: 再等等, 给OKX限流恢复留窗口
			continue
		}
		// 连续2轮空列表 → 确认裸奔, 强平
		log.Printf("[OCO看门狗] %s 连续%.0f秒空列表无OCO保护，强制平仓", s.Symbol, now.Sub(since).Seconds())
		// 先加黑名单30分钟：防止ClosePosition完成后SyncFromOKX又从OKX重新导入该仓位，
		// 导致看门狗再次触发→2分钟一轮死循环（实测CFX 2026-08-06循环25次）。
		e.mu.Lock()
		e.blacklist[s.Symbol] = time.Now().Add(30 * time.Minute)
		e.mu.Unlock()
		go e.ClosePosition(s.Symbol, "OCO看门狗:裸奔无保护")
	}
}

// CheckPositions 检查持仓超时
func (e *Executor) CheckPositions() {
	// [2026-08-19 修复P1-4] 原代码在 e.mu.Lock() 内循环调 GetTickerPrice（网络请求），
	// 持仓多+网络慢时一次冻结 executor 数秒~数十秒，开仓/看门狗/前端全堵。
	// 改为：锁内只收集超时候选（纯内存），锁外查价决策。
	e.mu.Lock()
	now := time.Now()
	type timeoutCand struct {
		sym        string
		side       string
		entry      float64
		holdMin    float64
		holdMaxMin int
	}
	var cands []timeoutCand
	for sym, pos := range e.positions {
		// [2026-08-24 修复] 常规超时(做多/做空均120min, 取自config mr_max_hold_min_*)已交给评分器timeTerm动态处理。
		// 此处仅保留极端兜底: 持仓超 HoldMaxMin 仍不平(评分器永久不触发/管线挂了)→强制平, 防裸奔到强平。
		holdMin := now.Sub(pos.EntryTime).Minutes()
		if pos.Closing { continue } // [P0-1 Fix] 跳过已处于Close流程的持仓, 防重复强平
		// 动态持仓：高ATR短持仓（快进快出），低ATR长持仓（让利润奔跑）
		holdMaxMin := pos.HoldMaxMin
		if pos.EntryATR > 0 {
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
		if holdMin >= float64(holdMaxMin) {
			cands = append(cands, timeoutCand{sym: sym, side: pos.Side, entry: pos.EntryPrice, holdMin: holdMin, holdMaxMin: holdMaxMin})
		}
	}
	e.mu.Unlock()

	// 锁外逐个查价决策
	for _, c := range cands {
		px, perr := e.client.GetTickerPrice(c.sym)
		if perr != nil || px <= 0 {
			// 价格拿不到，保守强平，避免真裸奔
			go e.ClosePositionLimit(c.sym, "超时平仓")
			continue
		}
		var pnlPct float64
		if c.side == "buy" {
			pnlPct = (px/c.entry - 1) * 100
		} else {
			pnlPct = (1 - px/c.entry) * 100
		}
		extMult := 0.0 // [2026-09-05] 亏损延长倍数: env LOSS_EXT_X(如2=延长至3x dynHold)。默认0=关闭。
		// 回测单窗口(08-18~08-28)显示延长至4x有 EV+40.6%, 但①模型标签视野仅90min, 延长=持有未校准期
		// ②参数为单窗口扫描, 有过拟合嫌疑 ③funding未建模。待第二窗口验证后再考虑默认开启。
		if v := os.Getenv("LOSS_EXT_X"); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
				extMult = f
			}
		}
		if extMult > 0 && pnlPct < 3.0 {
			// [2026-09-05 亏损不超时+延长落袋门槛3%] 回测 exit_exp4-7(628580笔OOS 08-18~08-28):
			// 超时点浮亏仓延长至 4x dynHold, 恢复至 +3% 才落袋(门槛扫描 0.6~5.0, EV 峰值在 3.0):
			// EV 0.929→1.306(+40.6%), 总盈亏 563660→820809(+45.6% vs 线上), PF→12.146, WR→87.7。
			// 期间 SL/TP/盈利回撤/防裸奔全部照常; 4x 仍 <3% → 强制平(防裸奔兜底)。
			// 注: 门槛3.0与空单盈利回撤gate(3.0)对称; 多单gate为1.0但落袋门槛统一3.0(回测最优)。
			if c.holdMin < float64(c.holdMaxMin)*(1+extMult) {
				log.Printf("[超时延长] %s %s 持仓%.0f分钟 现浮盈亏%.2f%% (<+3%%落袋线) → 延长持有(上限%d分钟)",
					c.sym, c.side, c.holdMin, pnlPct, c.holdMaxMin*4)
				continue
			}
			log.Printf("[超时平仓] %s %s 持仓%.0f分钟(4x延长上限) 现浮盈亏%.2f%% → 强制平(防裸奔)",
				c.sym, c.side, c.holdMin, pnlPct)
			go e.ClosePositionLimit(c.sym, "超时平仓")
			continue
		}
		// 盈利>=3%: 按超时落袋
		go e.ClosePositionLimit(c.sym, "超时平仓")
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

// GetTotalMarginUsed 返回所有持仓锁定的保证金总和(用于总杠杆刹车)
// Position无Margin字段, 动态算: 保证金 = 持仓名义值/杠杆 = size×entryPrice×ctVal/leverage
func (e *Executor) GetTotalMarginUsed() float64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var total float64
	for _, v := range e.positions {
		if v.Leverage > 0 && v.Filled {
			ctVal := e.ctValOf(v.Symbol)
			total += v.Size * v.EntryPrice * ctVal / float64(v.Leverage)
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

// UpdatePositionField 更新持仓字段（线程安全）
func (e *Executor) UpdatePositionField(symbol string, fn func(*Position)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if pos, ok := e.positions[symbol]; ok {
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

// IsInCooldown 检查持仓是否在冷却中（平仓失败后的5分钟冷却）
func (e *Executor) IsInCooldown(symbol string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if t, ok := e.cooldowns[symbol]; ok && time.Now().Before(t) {
		return true
	}
	return false
}

// MarkProfitProtectTriggered 标记盈利保护已触发（写回原始position）
func (e *Executor) MarkProfitProtectTriggered(symbol string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if pos, ok := e.positions[symbol]; ok {
		pos.ProfitProtectTriggered = true
	}
}

// IsProfitProtectTriggered 读原始position的盈利保护标记（非副本）
func (e *Executor) IsProfitProtectTriggered(symbol string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if pos, ok := e.positions[symbol]; ok {
		return pos.ProfitProtectTriggered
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

// ddThreshold 盈利回撤保护的启用门槛（最高盈利超过百分之几才开始保护）。
// 做多降低至1.0%（扫描实证：gate1.0%做多胜率66.9%总+100%，优于线上gate2.0的55.5%胜率+124%——
// 小资金账户浮盈常仅+1~2%就回落，gate2.0导致大部分做多单够不到保护线；gate1.0让更多单享受保护）。
// 做空保持2.0%（扫描实证：做空gate2.0+回吐50%总+204%为各档最高，低gate反而降收益）。
// [2026-09-05 z1重扫] gate 2.0/4.0: z1特征集+无泄漏口径开发段EV +0.51(现状+0.34),
// holdout确认 PF1.30/EV+0.248%/盈利天73%(现状1.06/+0.040/64%)。
const ddThresholdLong = 2.0  // 做多启用门槛: 峰值>2%才激活盈利回撤保护
const ddThresholdShort = 4.0 // 做空启用门槛: 峰值>4%才激活

// ddRatioFor 盈利回撤保护的回吐比例；返回 0 表示该方向关闭此机制。
//
// 动态回吐（2026-08-06）：峰值越高，回吐比例越小（保护越紧）。
// 公式: max(0.10, 0.30 - peak*0.05)
//   峰值 2% → 0.20（收紧锁利）
//   峰值 4% → 0.10（紧，锁利润）
//   峰值 6%+ → 0.10（下限）
func (e *Executor) ddRatioFor(side string, peak float64) float64 {
	if side == "buy" {
		return dynamicDDRatioFor(peak, ddThresholdLong)
	}
	return dynamicDDRatioFor(peak, ddThresholdShort)
}

func dynamicDDRatioFor(peak, gate float64) float64 {
	if peak <= gate {
		return 0 // 未达启用门槛，关闭该机制（交给SL接管）
	}
	// [2026-09-04 C档放宽] 回吐比公式×2: 让赢单多跑。回测628580笔(08-18~08-28 OOS):
	// PF 7.712→7.814, EV 0.897→0.929, 总盈亏 563660→583922(+3.6%), 胜率85.9→85.2
	// —— 对线上参数的帕累托改进。上限0.50与回测 exit_exp.py C场景口径一致。
	r := 0.60 - peak*0.10
	if r < 0.20 {
		r = 0.20
	}
	if r > 0.50 {
		r = 0.50
	}
	return r
}

// CheckProfitProtection [2026-08-13 B落地] 实时平仓评分器
// 替代原 盈利回撤保护+移动止损+硬超时 三机制(更前瞻, 看多因子非碰线触发)。
// SL/TP硬线仍由 engine.checkPositionPrice 的 L1止损/止盈兜底(不在此函数)。
// 评分因子(实时, 来自monitorPipeline写入的pos.Realtime*缓存):
//   pnlTerm  当前浮盈(正贡献, 封顶3%)
//   ddTerm   从峰值回撤占峰值比(动态)
//   wickTerm 当前未闭合5m根反向大影线(做多上影线>阈值=衰竭)
//   momTerm  近3根5m反向斜率加速(做多连续收阴加剧=接下去跌)
//   obiTerm  盘口净卖压(做多OBI<阈值加分)
//   timeTerm 持仓时长/上限(非线性, 前30min近0)
// 总分>X_LIQ_GATE(默认40)则平。
// 降级: RealtimeUpdated超10s(管线挂了)→退回原DD+移动止损静态逻辑, 不裸奔。
func (e *Executor) CheckProfitProtection(pos *Position, currentPrice float64) (bool, string) {
	pnlPct := 0.0
	if pos.Side == "buy" {
		pnlPct = (currentPrice/pos.EntryPrice - 1) * 100
	} else {
		pnlPct = (1 - currentPrice/pos.EntryPrice) * 100
	}
	e.UpdatePositionField(pos.Symbol, func(p *Position) {
		if pnlPct > p.HighestPnl {
			p.HighestPnl = pnlPct
		}
	})
	latestHighest := 0.0
	e.mu.Lock()
	if origPos, ok := e.positions[pos.Symbol]; ok {
		latestHighest = origPos.HighestPnl
	}
	e.mu.Unlock()

	gate := envFloat("X_LIQ_GATE", 40.0) // 2026-09-03 30→40: 补偿W_OBI/W_WICK削减的白送分。实盘加权白送分25.5(obi81.5%+wick66.7%), 旧有效阈值30-25.5=4.5→浮盈刚过1%必触发平仓(赚小亏大根因)。新有效阈值≈36, 对齐概率回测峰值区32-38, 3seed EV +12~21%
	if gate <= 0 {
		return e.legacyProfitProtect(pos, currentPrice, pnlPct, latestHighest)
	}
	if time.Since(pos.RealtimeUpdated) > 10*time.Second {
		return e.legacyProfitProtect(pos, currentPrice, pnlPct, latestHighest)
	}

	// [对齐独立回测器] 最小持仓5分钟才允许评分器出场
	heldMin := time.Since(pos.EntryTime).Minutes()
	if heldMin < 5.0 {
		return false, ""
	}

	ddTh := ddThresholdLong
	if pos.Side == "sell" {
		ddTh = ddThresholdShort
	}
	if latestHighest >= ddTh {
		if ratio := e.ddRatioFor(pos.Side, latestHighest); ratio > 0 && latestHighest > 0 {
			retractRatio := (latestHighest - pnlPct) / latestHighest
			if retractRatio > ratio {
				return true, fmt.Sprintf("盈利回撤: 最高%.2f%%→当前%.2f%% 回吐%.0f%%(门槛%.0f%%)",
					latestHighest, pnlPct, retractRatio*100, ratio*100)
			}
		}
	}

	// [2026-08-17] 软评分器：浮盈<1%时不触发软约束（但硬回撤已在上方检查）
	if pnlPct < 1.0 {
		return false, ""
	}

	// [2026-08-15 统一实盘/回测评分器] 权重改为 envFloat 读取, 与 cmd/backtest/main.go 对齐(之前实盘硬编码const, 回测扫的参数进不去)
	wPnl := envFloat("W_PNL", 25.0)
	wDd := envFloat("W_DD", 40.0) // 2026-09-02 25→40: 回测PF 2.78→2.91, 胜率64%→70%
	// [2026-09-03] W_WICK 20→0 / W_OBI 15→5: 两项是全有全无阶跃(0.59→0分,0.61→满分), 无渐变信息, 实为给gate打折。
	// 实盘27笔评分器平仓实测: wick触发66.7%/obi触发81.5%, 加权白送25.5分→止盈过早(均盈0.88% vs 均亏1.71%, 盈亏比0.52)。
	// 概率回测(3seed): wick0+obi5+gate40 → 有效阈值35.9, EV+18.2%, 盈亏比0.91→1.38~1.51
	wWick := envFloat("W_WICK", 0.0)
	wMom := envFloat("W_MOM", 0.0)
	wObi := envFloat("W_OBI", 5.0)
	wTime := envFloat("W_TIME", 15.0)
	// [2026-08-16 删除] 水下因子(W_UNDER)死代码移除: 用户要求去掉, 默认0从未生效, 逻辑全删
	pnlTerm := math.Min(pnlPct, 3.0) / 3.0 * wPnl
	if pnlTerm < 0 {
		pnlTerm = 0
	}
	var ddTerm float64
	if latestHighest > 0.5 {
		dd := (latestHighest - pnlPct) / latestHighest
		if dd < 0 {
			dd = 0
		}
		ddTerm = math.Min(dd, 1.0) * wDd
	}
	wickTh := envFloat("X_WICK_RATIO", 0.6)
	var wickTerm float64
	if pos.Side == "buy" && pos.RealtimeWickHi > wickTh {
		wickTerm = wWick
	} else if pos.Side == "sell" && pos.RealtimeWickLo > wickTh {
		wickTerm = wWick
	}
	var momTerm float64
	if (pos.Side == "buy" && pos.RealtimeMom < 0) || (pos.Side == "sell" && pos.RealtimeMom > 0) {
		momTerm = wMom
	}
	obiTh := envFloat("X_OBI_MIN", -0.1)
	var obiTerm float64
	if (pos.Side == "buy" && pos.RealtimeOBI < obiTh) || (pos.Side == "sell" && pos.RealtimeOBI > -obiTh) {
		obiTerm = wObi
	}
	// 动态持仓：高ATR短持仓，低ATR长持仓
	hold := pos.HoldMaxMin
	if pos.EntryATR > 0 {
		if pos.EntryATR > 3.0 {
			hold = 30
		} else if pos.EntryATR > 2.0 {
			hold = 50
		} else if pos.EntryATR > 1.0 {
			hold = 90
		} else {
			hold = 150
		}
	}
	heldMin = time.Since(pos.EntryTime).Minutes()
	maxHoldMin := float64(hold)
	if pos.Side == "sell" {
		maxHoldMin = float64(e.maxHoldMinShort)
	}
	if v := envFloat("MAX_HOLD_MIN", 0); v > 0 {
		maxHoldMin = v // env显式覆盖(回测参数扫描用)
	}
	if heldMin >= maxHoldMin {
		return true, fmt.Sprintf("超时平仓:持仓%.0fmin>上限%.0fmin", heldMin, maxHoldMin)
	}
	timeTerm := 0.0
	if heldMin >= 0.5 { // 前30min(0.5h)近0, 之后线性
		timeTerm = math.Min(heldMin/float64(hold), 1.0) * wTime
	}
	score := pnlTerm + ddTerm + wickTerm + momTerm + obiTerm + timeTerm
	if score > gate {
		return true, fmt.Sprintf("评分器平仓:%.1f(pnl%.1f/dd%.1f/wick%.1f/mom%.1f/obi%.1f/time%.1f)",
			score, pnlTerm, ddTerm, wickTerm, momTerm, obiTerm, timeTerm)
	}
	return false, ""
}

// legacyProfitProtect 评分器关闭/降级时的静态兜底(仅盈利回撤，移动止损已删除v1.35.2)
func (e *Executor) legacyProfitProtect(pos *Position, currentPrice float64, pnlPct, latestHighest float64) (bool, string) {
	if ddRatio := e.ddRatioFor(pos.Side, latestHighest); ddRatio > 0 && pnlPct > 0 {
		retractPct := latestHighest - pnlPct
		if retractPct > latestHighest*ddRatio {
			return true, fmt.Sprintf("盈利回撤: 最高%.2f%%→当前%.2f%% 回撤%.2f%%", latestHighest, pnlPct, retractPct)
		}
	}
	return false, ""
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

// SetClient 设置OKX客户端（模式切换用）
func (e *Executor) SetClient(c *okx.Client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.client = c
}


// SetDB 设置交易记录数据库
func (e *Executor) SetDB(db *TradeDB) {
	e.db = db
}

// SetVersion 设置当前引擎版本标识(写入trades.db区分版本数据)
func (e *Executor) SetVersion(v string) {
	e.Version = v
}

// GetTradeStats 获取交易统计
func (e *Executor) GetTradeStats() (int, int, int, float64) {
	if e.db == nil {
		return 0, 0, 0, 0
	}
	total, wins, losses, pnl, _ := e.db.GetTradeStats()
	return total, wins, losses, pnl
}

// GetAdvancedStats 获取高级交易分析
func (e *Executor) GetAdvancedStats() map[string]interface{} {
	if e.db == nil {
		return nil
	}
	stats, _ := e.db.GetAdvancedStats()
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

// GetRecentTrades 获取最近交易
func (e *Executor) GetRecentTrades(limit int) []map[string]interface{} {
	if e.db == nil {
		return nil
	}
	trades, _ := e.db.GetRecentTrades(limit)
	return trades
}

// AddBlacklist 加入黑名单
func (e *Executor) AddBlacklist(symbol string, duration time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.blacklist[symbol] = time.Now().Add(duration)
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
	count := len(e.positions)
	e.positions = make(map[string]*Position)
	if count > 0 {
		log.Printf("[同步] 清空%d个本地持仓记录", count)
	}
}

// SyncFromOKX 从OKX同步持仓状态
func (e *Executor) SyncFromOKX() error {
	positions, err := e.client.GetPositions("SWAP")
	if err != nil {
		log.Printf("[同步] 获取OKX持仓失败: %v", err)
		return err
	}
	log.Printf("[同步] OKX返回%d个持仓", len(positions))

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
	for sym := range e.positions {
		if !okxSyms[sym] {
			ghostSyms[sym] = true
		}
	}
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
		exitPx     float64
	}
	var toReconcile []ghostReconcile
	e.mu.RLock()
	for sym := range ghostSyms {
		lp := e.positions[sym]
		if lp != nil && lp.Filled && lp.EntryPrice > 0 {
			toReconcile = append(toReconcile, ghostReconcile{sym: sym, side: lp.Side, entryPrice: lp.EntryPrice})
		}
	}
	e.mu.RUnlock()
	// 在锁外执行网络查询(含reconcileByFills内部的Sleep+GetFills)
	for i := range toReconcile {
		r := &toReconcile[i]
		// 构造临时Position供reconcileByFills使用(它只读Side/EntryPrice/Symbol)
		tmp := &Position{Symbol: r.sym, Side: r.side, EntryPrice: r.entryPrice}
		exitPx, ok := e.reconcileByFills(tmp)
		if !ok {
			// [2026-08-19 修复P2-3] reconcile 查不到(限流/未落库)时：
			// 优先用当前 ticker 价(Sync每30s跑一次, 现价≈平仓价, 比拿入价记0盈亏更接近真实)，
			// ticker 也拿不到才退化为入价(记0盈亏)。旧注释写"记为0盈亏"但实现已用ticker，
			// 注释与代码不符，现已对齐。
			exitPx = r.entryPrice
			if px, perr := e.client.GetTickerPrice(r.sym); perr == nil && px > 0 {
				exitPx = px
			}
		}
		r.exitPx = exitPx
	}

	// 2) 新持仓导入需要的ctVal(锁外查, 冷缓存走网络)
	ctValCache := make(map[string]float64)
	for _, p := range positions {
		if p.Symbol != "" && p.Size != 0 {
			ctValCache[p.Symbol] = e.ctValOf(p.Symbol)
		}
	}

	// === 持锁应用（纯内存读写，不调网络）===
	e.mu.Lock()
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
	for sym := range ghostSyms {
		localPos := e.positions[sym]
		if localPos != nil && localPos.OCOManaging {
			// 检查是否超时：从EntryTime起算超过3分钟
			if time.Since(localPos.EntryTime) > ocoManagingTimeout {
				log.Printf("[同步] %s OCOManaging超过%v未清除，强制清理（疑似placeOCO goroutine异常退出）", sym, ocoManagingTimeout)
				localPos.OCOManaging = false
				// fallthrough to delete below
			} else {
				log.Printf("[同步] %s placeOCO运行中，跳过不删", sym)
				continue
			}
		}
		if pendingSyms[sym] {
			log.Printf("[同步] %s 有pending限价单但OKX无仓位，删除本地记录(由placeOCO处理)", sym)
			delete(e.positions, sym)
			continue
		}
		// 本地已成交(Filled)的持仓，OKX端却没了 → 被强平/止损/OCO触发平掉了。
		// 引擎自己没调 ClosePosition（OCO 是OKX端触发，不走引擎平仓链），
		// 不补记会导致真实亏损永远不入账，trades.db 与实盘权益脱节，
		// 并让组合回撤熔断被「真实回撤」误触发（实测 VIRTUAL/INTW 强平漏记，
		// $19.94→$14.40 的差额全是这类隐形单）。
		if localPos != nil && localPos.Filled && localPos.EntryPrice > 0 {
			// 真实平仓价已在锁外reconcileByFills预取(存入toReconcile), 这里只做补记(写DB不持锁安全)
			for _, r := range toReconcile {
				if r.sym != sym {
					continue
				}
				exitPx := r.exitPx
				var pnlPct float64
				if localPos.Side == "buy" {
					pnlPct = (exitPx/localPos.EntryPrice - 1)
				} else {
					pnlPct = (1 - exitPx/localPos.EntryPrice)
				}
				pnlPct = pnlPct - e.fee*2 // 含往返手续费，与 ClosePosition 口径一致
				log.Printf("[同步] %s OKX端已被平(强平/OCO触发)，补记平仓: 入%.6g 出%.6g 盈亏%.2f%%",
					sym, localPos.EntryPrice, exitPx, pnlPct*100)
				e.recordTrade(localPos, exitPx, pnlPct, "OKX端强平/OCO触发(同步补记)")
				break
			}
		} else {
			log.Printf("[同步] 清除幽灵持仓: %s", sym)
		}
		// [2026-08-19 修复P2-4] 幽灵清理（含补记平仓）后必须加黑名单30分钟。
		// 旧代码只 delete 不设冷却/黑名单 → SL 刚止损完，同一币下一轮 scanCycle
		// 立即反手重开（BEAT 实测8秒反手两亏）。ClosePosition 路径修过，
		// SyncFromOKX 这条路径漏了。
		e.blacklist[sym] = time.Now().Add(30 * time.Minute)
		delete(e.positions, sym)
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
			if _, ok := e.positions[p.Symbol]; ok {
				if e.noPosRounds[p.Symbol] < 1 {
					e.noPosRounds[p.Symbol]++
					log.Printf("[同步] %s OKX返回size=0(首轮, 暂保留本地记录防抖动)", p.Symbol)
				} else {
					log.Printf("[同步] %s 连续2轮OKX返回size=0，确认平仓, 删除本地记录", p.Symbol)
					delete(e.positions, p.Symbol)
				}
			}
			continue
		}

		// 已有本地持仓：只更新 Size，保留本地 SL/TP/EntryTime/HighestPnl/Trailing
		// （SyncFromOKX 会用 config 默认 SL/TP 覆盖信号的 SL/TP，是已知 bug）
		if existing, ok := e.positions[p.Symbol]; ok {
			existing.Size = effSize
			e.noPosRounds[p.Symbol] = 0 // 有真实持仓→重置防抖计数
			// OKX 上真有仓位 → 一定已成交。补打 Filled，让看门狗能管到它
			// （否则「限价单成交了但 placeOCO 那条链挂了」的仓位会永久裸奔）。
			if !existing.Filled {
				existing.Filled = true
				existing.FilledAt = time.Now()
			}
			// 仅当 EntryPrice 未设置或偏差>1% 时更新
			if existing.EntryPrice == 0 || math.Abs(existing.EntryPrice-p.AvgPrice)/p.AvgPrice > 0.01 {
				existing.EntryPrice = p.AvgPrice
			}
			continue
			}

			// 【P1修复】幽灵仓过滤：如果该币种5分钟内有过平仓记录，跳过导入
			e.recentClosesMu.Lock()
			lastClose, hasClose := e.recentCloses[p.Symbol]
			e.recentClosesMu.Unlock()
			if hasClose && time.Since(time.Unix(lastClose, 0)) < 5*time.Minute {
			log.Printf("[同步] %s OKX返回持仓但5分钟内有平仓记录，跳过（防幽灵仓）", p.Symbol)
			continue
			}

			// 新持仓（引擎重启恢复）：用 config 默认 SL/TP
			slPct := e.defaultSLPct
			tpPct := e.defaultTPPct
			sl, tp := calcStops(p.AvgPrice, side, slPct, tpPct)
			// [2026-08-24 修复] 同步回来的仓位价格可能已大幅移动:
			// 做空仓若现价已跌破TP触发价(TP≥现价), OKX拒绝挂OCO(51277) → 仓位裸奔.
			// 用当前ticker价校验, TP越过现价则降到现价下方0.1%(至少能挂上), 仍不合法则只挂SL.
			if curPx, tErr := e.client.GetTickerPrice(p.Symbol); tErr == nil && curPx > 0 {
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
		holdMin := e.maxHoldMinLong
		if side == "sell" {
			holdMin = e.maxHoldMinShort
		}
		ctVal := ctValCache[p.Symbol]

		// [2026-08-20 P0修复] SyncFromOKX 同步回来的仓位此前只填本地 SL/TP，
		// 不向 OKX 挂 OCO 保护单 → AlgoID 空 → 看门狗 60s 嫌疑+90s 确认→强平。
		// 修：创建 Position 时置 OCOManaging=true，启动 goroutine 挂 OCO，
		// goroutine 结束后清标记 + 回填 AlgoID。若挂单失败则标 NeedsStopGuard。
		// [P2-1 Fix] OKX Position 无时间戳字段, 只能用 time.Now()。
		// 已知限制: 重启恢复的仓位 EntryTime=重启时间, HoldMaxMin 超时不准。
		// 兜底: SyncFromOKX 每30s跑一次, 且 placeOCO goroutine 会立刻挂保护单。
		entryTime := time.Now()
		newPos := &Position{
			Symbol:       p.Symbol,
			Side:         side,
			EntryPrice:   p.AvgPrice,
			StopLoss:     sl,
			TakeProfit:   tp,
			Size:         effSize,
			EntryTime:    entryTime,
			HoldMaxMin:   holdMin,
			Filled:       true,
			FilledAt:     entryTime,
			CtVal:        ctVal,
			Leverage:     int(p.Leverage),
			OCOManaging:  true,
		}
		e.positions[p.Symbol] = newPos
		log.Printf("[同步] %s 新持仓导入(size=%.4g %s), 启动OCO挂单goroutine", p.Symbol, effSize, side)

		go func(pos *Position) {
			sym := pos.Symbol
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[同步OCO异常] %s panic: %v", sym, r)
				}
				e.mu.Lock()
				if cur, ok := e.positions[sym]; ok && cur == pos {
					pos.OCOManaging = false
				}
				e.mu.Unlock()
			}()

			// 先查交易所是否已有保护单（防重启前已挂但本地丢状态）
			if algos, exErr := e.client.GetPendingProtectAlgos(sym); exErr == nil && len(algos) > 0 {
				if id, ok := algos[0]["algoId"].(string); ok && id != "" {
					e.mu.Lock()
					if cur, ok := e.positions[sym]; ok && cur == pos {
						pos.AlgoID = id
						pos.OCOManaging = false
					}
					e.mu.Unlock()
					log.Printf("[同步OCO] %s 交易所已有保护单, 回填algoId=%s", sym, id)
					return
				}
			}

			// 用本地价挂 OCO（同步仓位已成交，AvgPrice 即成交价）
			if algoID, _ := e.PlaceOCOWithPrice(sym, side, effSize, sl, tp); algoID != "" {
				e.mu.Lock()
				if cur, ok := e.positions[sym]; ok && cur == pos {
					pos.AlgoID = algoID
					pos.OCOManaging = false
				}
				e.mu.Unlock()
				log.Printf("[同步OCO] %s 挂OCO成功 algoId=%s SL=%s TP=%s",
					sym, algoID, formatPrice(sl), formatPrice(tp))
			} else {
				log.Printf("[同步OCO] %s 挂OCO失败, 标记NeedsStopGuard交看门狗", sym)
				e.mu.Lock()
				if cur, ok := e.positions[sym]; ok && cur == pos {
					pos.NeedsStopGuard = true
					pos.OCOManaging = false
				}
				e.mu.Unlock()
			}
		}(newPos)
	}
	log.Printf("[同步] 从OKX同步%d个持仓", len(e.positions))
	return nil
}

func calcStops(price float64, direction string, slPct, tpPct float64) (sl, tp float64) {
	slDist := price * slPct / 100
	// TP=999 表示不挂止盈，返回 0
	if tpPct > 100 {
		if direction == "buy" {
			return price - slDist, 0
		}
		return price + slDist, 0
	}
	tpDist := price * tpPct / 100
	if direction == "buy" {
		return price - slDist, price + tpDist
	}
	return price + slDist, price - tpDist
}

// formatSize 按合约最小下单单位(lotSz)格式化张数。
//
// 之前统一用 %.0f：对 lotSz<1 的合约（股票类如 MSFT lotSz=0.01）
// 会把 0.076 张截成 "0" → OKX 返回 51000 Parameter sz error。
func formatSize(size, lotSz float64) string {
	// [P2-4 Fix] lotSz 精度超 8 位时截断 decimals，避免 FormatFloat 输出无效精度
	decimals := 0
	for step := lotSz; step > 0 && step < 0.999999 && decimals < 8; step *= 10 {
		decimals++
	}
	if decimals > 8 {
		decimals = 8
	}
	return strconv.FormatFloat(size, 'f', decimals, 64)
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

// 注: 开仓限价单超时逻辑已改为"撤单放弃信号, 不再市价追单"(用户2026-08-11要求)。
// 原 marketChaseOpen 函数(限价超时转市价补单)已删除: 它是市价追单滑点 + 接飞刀 + OCO race 的根源。
// 超时未成交的限价单由 maker超时 goroutine 直接撤单清理本地记录, 不补市价单。
