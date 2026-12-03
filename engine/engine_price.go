package engine

import (
	"fmt"
	"math"
	"quant-engine/trade"
	"strings"
	"sync/atomic"
	"time"
)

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
	_ = logEvery

	// 【v1.34.26严谨修复】持仓币盈亏/平仓用OKX标记价格(markPx), 不信任WS缓存
	// 为什么用markPx而非ticker成交价:
	//   OKX盈亏/强平计算用标记价格, ticker公开盘成交价与模拟盘/实盘标记价可能不同,
	//   用ticker会导致显示盈亏与OKX实际结算不一致(NOW案例: 公开盘119.86 vs 模拟盘标记价120.38)。
	// 用GetPositions返回的markPx: 模拟盘读模拟盘标记价, 实盘读实盘标记价, 同源最准。
	// 性能: 循环外只调1次GetPositions(返回全部持仓), 建markPxMap, 循环内仅查map(O(1)),
	//   避免持仓N个→N次REST调用(原错写: 循环内每币调一次)。持仓≤6币×每2秒1次REST << 限额。
	// REST失败(极端: OKX异常)时, md仍nil, 下方fallback到WS缓存(allPrices[sym])。
	markPxMap := make(map[string]float64)
	// [2026-09-30 监控无缝化] 3秒短闸: 节点慢/看门狗切换瞬间 GetPositions 挂满10秒客户端超时
	// = 监控整轮停摆(用户现场: "持仓监控啥的半天没出来")。超时立刻WS缓存价兜底, 监控行照打,
	// 引擎对节点状况/切换零感知 —— 切换要"无缝"是引擎侧不许停, 不是看门狗不许切。
	mapCh := make(chan map[string]float64, 1)
	go func() {
		m := make(map[string]float64)
		if d, err := e.client.GetPositions("SWAP"); err == nil {
			for _, p := range d {
				if p.MarkPrice > 0 {
					m[p.Symbol] = p.MarkPrice
				}
			}
		}
		mapCh <- m
	}()
	select {
	case markPxMap = <-mapCh:
	case <-time.After(3 * time.Second):
		logWarnThrottled("err-l1-markpx", 60*time.Second, "engine-price",
			"[L1] GetPositions(markPx) 3s短闸超时(节点慢/切换中), 本轮WS缓存价兜底")
	}

	// [2026-09-08 修复] 心跳节流改为每轮一次: 原实现循环内每打印一条就刷新全局_lastMonitorLog,
	// 多持仓时每30秒周期只输出1条(轮流出现), N仓要N个周期才能看全状态
	monitorDue := time.Since(e._lastMonitorLog) >= 10*time.Second
	if monitorDue {
		e._lastMonitorLog = time.Now()
	}
	// [2026-11-24 影子分表] 影子仓已从 e.positions 移出, 必须单独驱动 ——
	//   否则并行影子只有 CheckShadowPositions(2s REST 轮询) 管 SL/TP, TRAIL 完全没人管
	//   (原来靠下面这个实盘循环的 pos.Shadow 分支)。这里走 checkPositionPriceEx 同一入口,
	//   内部 pos.Shadow 分支会串起 ShadowTryExit(SL/TP) + trailStep(TRAIL), 与实盘共用一套实现。
	for sym, sp := range e.executor.GetShadowPositions() {
		if sp == nil || !sp.Filled {
			continue
		}
		var smd *MarketData
		if px, ok := markPxMap[sym]; ok && px > 0 {
			smd = &MarketData{Symbol: sym, Price: px, Timestamp: time.Now()}
		} else {
			smd = allPrices[sym]
		}
		if smd == nil || smd.Price <= 0 {
			continue
		}
		strailPx := smd.Price
		if ws := e.freshPrice(sym); ws != nil && ws.Price > 0 {
			strailPx = ws.Price
		}
		spCopy := *sp
		e.checkPositionPriceEx(&spCopy, smd.Price, strailPx, strailPx)
		// [2026-11-25 修] 影子超时兜底: CheckShadowPositions(REST 路径)依赖实盘看门狗
		//   的 CAS 锁, 锁卡住就永不执行(实测 HYUNDAI 778min/限600 挂着)。这里与 SL/TP
		//   同源、每轮都有价, 且 SL/TP 先判(价格触发优先), 超时只兜"价格一直不动"。
		if e.executor.ShadowForceCloseTimeout(&spCopy, smd.Price) {
			continue
		}
	}
	for sym, pos := range e.executor.GetPositions() {
		if pos == nil {
			continue
		}
		// pos已经是深拷贝，直接用，不再调GetPosition()
		posCopy := *pos
		// [2026-09-29 UNH幽灵止盈修复] 未成交限价挂单不当持仓监控/打印（同 checkPositionPrice 拦截）
		if !posCopy.Filled {
			continue
		}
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
		// [2026-11-19 价源分离] 止损判定继续用 md.Price(=markPx, 对齐 OCO slTriggerPxType=mark),
		// TRAIL/止盈改用 WS 最新成交价 last(对齐市价平仓成交价与 OCO tpTriggerPxType=last,
		// 并与影子仓同口径)。WS 价取不到时回退 md.Price, 不阻塞监控。
		// 提前到监控行之前取: 监控行的「现」与「最高」也必须用 last, 否则用户看到的是
		// 标记价口径, 与 TRAIL 实际判定价对不上(11-19 UVXY: 最高0.86% 却 1.25% 启动)。
		trailPx := md.Price
		if ws := e.freshPrice(sym); ws != nil && ws.Price > 0 {
			trailPx = ws.Price
		}
		// [2026-09-08] 每30秒输出持仓状态心跳(时间驱动, 原价格驱动周期不定5-18分钟, 用户看不清状态)
		if monitorDue {
			pnl := 0.0
			if posCopy.Side == "buy" {
				pnl = (trailPx/posCopy.EntryPrice - 1)
			} else {
				pnl = (1 - trailPx/posCopy.EntryPrice)
			}
			holdMin := time.Since(posCopy.EntryTime).Minutes()
			// [2026-12-04 保证金口径] 同时输出保证金口径 —— 否则日志(价格%)与面板/OKX(保证金%)
			// 差一个杠杆倍数, 排障时要手算。保线 = 峰值保证金 - gap, 就是当前的 TRAIL 平仓线。
			lev := effectiveLeverage(&posCopy)
			marginCol := fmt.Sprintf(" 保盈亏%.2f%% 保最高%.2f%%", pnl*100*lev, posCopy.HighestPnl*lev)
			if on, mArm, mGap := trailMarginCfg(); on {
				marginCol = fmt.Sprintf(" 保盈亏%.2f%% 保最高%.2f%% 保线%.2f%%(arm%.0f/gap%.1f)",
					pnl*100*lev, posCopy.HighestPnl*lev, posCopy.HighestPnl*lev-mGap, mArm, mGap)
			}
			e.addLog(fmt.Sprintf("[监控] %s %s 入%s 现%s 盈亏%.2f%% 最高%.2f%%%s 持仓%.0f分 SL=%s TP=%s",
				sym, posCopy.Side, priceStr(posCopy.EntryPrice), priceStr(trailPx), pnl*100, posCopy.HighestPnl, marginCol, holdMin, priceStr(posCopy.StopLoss), priceStr(posCopy.TakeProfit)))
		}
		e.checkPositionPriceEx(&posCopy, md.Price, trailPx, trailPx)
	}
}

// broadcastPrices 广播价格到前端WS
func (e *Engine) broadcastPrices() {
	// [2026-09-25 3-6] 这里跑在独立 goroutine 里。panic 会直接杀死整个进程
	//   （Go 的 goroutine panic 没有调用栈兜底），而前端推送是纯 UI 路径，
	//   任何异常都不该拖累交易主链路。宁可这一轮不推，不能整引擎挂掉。
	defer func() {
		if r := recover(); r != nil {
			logError("engine-price", "[广播] broadcastPrices panic(已吞掉, 下轮重试): %v", r)
		}
	}()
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

// isSymbolFrozen 判断该币 WS 价格是否冻结(假活跃: Timestamp在走但Price长时间未变动)。
// [2026-09-29 P0] 冻结币不开仓: 信号特征基于旧数据, 评估方向失准。
// 用 wsPriceLastChange(价格最后变动时间)判断, 不看 Timestamp(假活跃时Timestamp仍在更新)。
func (e *Engine) isSymbolFrozen(symbol string) bool {
	e.wsFreezeMu.Lock()
	defer e.wsFreezeMu.Unlock()
	lastChange, ok := e.wsPriceLastChange[symbol]
	if !ok {
		return false // 无记录不视为冻结
	}
	return time.Now().Unix()-lastChange > int64(priceStaleMax.Seconds())
}

// fallbackCooldown 全局兜底冷却：无论多少个调用点(broadcast/scan/L1)触发，
// 20秒内只兜底一轮，避免 WS 大面积静默时每轮各补打爆限流；缩到20s让100+过期币
// 更快补完(原来60s×20个≈300s才能补完, 现在20s×60个≈几轮补完)。
const fallbackCooldown = 20 * time.Second

// freshPriceThrottle [2026-09-25 3-9] 单币 REST 兜底最小间隔。
//
// freshAllPrices 有全局冷却(20s一轮+每轮上限60个)，但 freshPrice 单币路径没有
// 任何节流：WS 价格一过期，每个调用点都立刻打一发 GetTickerPrice。
// 扫描路径对每个候选都调 freshPrice —— WS 重连后缓存集体过期的那一轮，
// 几十个候选 × 每轮 = 50011 风暴，反过来又拖慢缓存刷新（恶性循环）。
// 10 秒内重复兜底直接返回 WS 现有值：L1 止损最多用 10 秒前的价，
// 交易所侧 OCO 本来就是硬兜底；扫描路径则会按"价格过期"正常跳过本轮。
const freshPriceThrottle = 10 * time.Second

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
	// 过期/缺失/冻结 → REST 兜底（单币节流：10秒内已兜过就不再打，见 freshPriceThrottle）
	// [P2] 节流键统一裸名归一: 同一币的裸名/全名共用一个节流位, 否则换个名字写法就绕过节流。
	e.wsFreezeMu.Lock()
	if now, ok := e.wsPriceLastREST[strings.TrimSuffix(symbol, "-SWAP")]; ok && time.Now().Unix()-now < int64(freshPriceThrottle.Seconds()) {
		e.wsFreezeMu.Unlock()
		return md
	}
	e.wsPriceLastREST[strings.TrimSuffix(symbol, "-SWAP")] = time.Now().Unix()
	e.wsFreezeMu.Unlock()
	px, err := e.client.GetTickerPrice(symbol)
	if err != nil || px <= 0 { // [非关键] degrade
		// 兜底失败：保留原值（即使旧），不阻塞调用方
		// [P2-13] 原静默吞错(`_ = err`): 补上下文, 每币60s节流防刷屏
		oldPx := 0.0
		if md != nil {
			oldPx = md.Price
		}
		logWarnThrottled("err-freshprice-"+symbol, 60*time.Second, "engine-price",
			"[价格兜底] %s REST失败(err=%v px=%v), 保留旧价%v", symbol, err, px, oldPx)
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
	// [2026-09-13 P0-6 审计修复] e.symbols 快照读
	// [2026-09-25 3-5] 快照在锁内取一次，后面 indexOfSymbol 全用快照 ——
	//   原来锁内建 symSet、锁外又裸读 e.symbols（2246/2316 两处），
	//   与 SetSymbols 的写构成 data race（-race 必报，只是没有 gcc 跑不了）。
	e.mu.RLock()
	symsSnap := make([]string, len(e.symbols))
	copy(symsSnap, e.symbols)
	symSet := make(map[string]bool, len(e.symbols))
	for _, s := range e.symbols {
		symSet[s] = true
		symSet[strings.TrimSuffix(s, "-SWAP")] = true
	}
	e.mu.RUnlock()
	// 持仓币集合（用于持仓币过期时即时REST补+优先WS重连）
	heldSyms := make(map[string]bool)
	heldBatches := make(map[int]bool)
	bsz0 := e.ws.BatchSize()
	if poss := e.executor.GetPositions(); len(poss) > 0 {
		for sym := range poss {
			heldSyms[sym] = true
			if idx := indexOfSymbol(symsSnap, sym); idx >= 0 {
				heldBatches[idx/bsz0] = true
			}
		}
	}
	expired := make([]string, 0, len(all))
	// staleNorm 裸名归一的「过期判定」集合(只在此处判定一次)：
	// batch 过期计数、持仓币即时补价都必须用同一口径，否则各算各的(见下方 P2 修复)。
	staleNorm := make(map[string]bool, len(all))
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
			staleNorm[strings.TrimSuffix(sym, "-SWAP")] = true // [P2] 记录过期判定(裸名归一), 下方 batch 计数/持仓补价共用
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
	// [2026-09-13 P0-6 审计修复] e.symbols 快照读（i 同时用作 batchID, 必须保持顺序）
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()
	for i, s := range syms {
		bid := i / bsz
		// [P2 修复] 过期判定与上方逐币判定对齐: 原来漏了 !priceMoved(价格冻结/假活跃),
		// 冻结币 Timestamp 新鲜 → 不计入 batch 过期数 → ≥阈值重连失灵, 冻结币只能慢慢 REST 补。
		// 现在直接用同一口径的 staleNorm(裸名归一, 含 priceMoved 冻结判定)。
		if _, ok := all[s]; ok && staleNorm[strings.TrimSuffix(s, "-SWAP")] {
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
			idx := indexOfSymbol(symsSnap, sym)
			if idx >= 0 && reconnecting[idx/bsz] {
				continue
			}
			kept = append(kept, sym)
		}
		expired = kept
	}
	// 持仓币即时REST补：只补「已过期」的持仓币, 确保持仓监控用实时价(几百ms级), 不等WS重连。
	// [P2 修复] 原来对持仓币无条件连发 GetTickerPrice: 未过期也补(WS价本来就新鲜白打一发),
	// 且无单币节流 —— broadcast/scan/L1 多调用点 × N持仓 每轮连发, 打爆公共限速桶(20/2s)。
	// 现在: ①过期(含priceMoved冻结判定, 同 expired 口径)才补; ②过 freshPriceThrottle(10s) 单币节流。
	for sym := range heldSyms {
		if !staleNorm[strings.TrimSuffix(sym, "-SWAP")] {
			continue // 未过期: WS价新鲜/价格在动, 不补
		}
		md := all[sym]
		// 方案D: 过期判定已含priceMoved冻结判断, 不再用Timestamp二次过滤,
		// 否则Price冻结但Timestamp新鲜的sym会被排除在REST兜底外。只检查价有效即可REST刷新。
		if md != nil && md.Price > 0 {
			// [P2] freshPriceThrottle 单币节流(与 freshPrice 同一张表/同一口径, 裸名归一):
			// 10s 内该币已 REST 兜过就不再打。
			e.wsFreezeMu.Lock()
			if last, ok := e.wsPriceLastREST[strings.TrimSuffix(sym, "-SWAP")]; ok && time.Now().Unix()-last < int64(freshPriceThrottle.Seconds()) {
				e.wsFreezeMu.Unlock()
				continue
			}
			e.wsPriceLastREST[strings.TrimSuffix(sym, "-SWAP")] = time.Now().Unix()
			e.wsFreezeMu.Unlock()
			if px, err := e.client.GetTickerPrice(sym); err == nil && px > 0 {
				e.ws.UpdatePrice(sym, px)
				all[sym] = &MarketData{Symbol: sym, Price: px, Timestamp: time.Now()}
				staleNorm[strings.TrimSuffix(sym, "-SWAP")] = false // 已补, 不再进下方批量兜底/过期计数
			} else {
				// [P2-13] 原静默吞错: 持仓币REST补价失败时监控继续用旧价, 必须留痕
				logWarnThrottled("err-heldrest-"+sym, 60*time.Second, "engine-price",
					"[价格兜底] 持仓币 %s REST补价失败(err=%v px=%v), 保留旧价", sym, err, px)
			}
		}
	}
	if len(expired) == 0 {
		return all
	}
	// 全局兜底冷却：20秒内只兜底一轮，避免 WS 大面积静默时各调用点(broadcast/scan/L1)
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
	// [P2-13] 原逐币 `continue` 静默吞错: 补汇总日志(一条/轮, 不刷屏), 带首个错误上下文
	fallbackFail := 0
	var fallbackFirstErr error
	// [2026-09-29 P0] 一次批量请求拿全量价格(替代 limit 次单币连发 — 连发打爆公共限速桶
	//   20/2s, 实测 36/60 失败)。单币 GetTickerPrice 仅作批量缺失兜底(已修 -SWAP 归一化)。
	batch, berr := e.client.GetTickersBatch()
	if berr != nil {
		logWarnThrottled("err-batch-tickers", 60*time.Second, "engine-price",
			"[价格兜底] 批量 tickers 请求失败(%v), 回退逐币查询", berr)
	}
	for i := 0; i < limit; i++ {
		sym := expired[i]
		// [P1-8 修复] GetTickersBatch 的 map key=裸名(GetTickersBatch 内 TrimSuffix),
		// 而 expired 里的 key 来自价格地图(裸名/全名混存) —— 直接 batch[sym] 会让全名 key
		// 一半查不到 → 回退逐币 GetTickerPrice, 批量接口形同虚设, 又打爆限速桶。
		// lookup 统一 TrimSuffix 归一后再查。
		px := batch[strings.TrimSuffix(sym, "-SWAP")]
		var err error
		if px <= 0 {
			px, err = e.client.GetTickerPrice(sym)
		}
		if err != nil || px <= 0 { // [非关键] degrade
			fallbackFail++
			if fallbackFirstErr == nil {
				fallbackFirstErr = fmt.Errorf("%s err=%v px=%v", sym, err, px)
			}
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
	if fallbackFail > 0 {
		logWarnThrottled("err-batch-fallback", 60*time.Second, "engine-price",
			"[价格兜底] 批量REST兜底 %d/%d 个失败(首例: %v)", fallbackFail, limit, fallbackFirstErr)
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
