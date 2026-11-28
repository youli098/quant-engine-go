package engine

import (
	"fmt"
	"log"
	"math"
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

// [2026-11-23 观测埋点] 最近一次已回报的 5m bar 起始 ts(ms)。
// 用途: refreshCacheGeneric 每轮都能看到同一根 bar, 只在"出现新 bar"时打一行延迟探针,
// 把「K线收盘 → 真正进缓存」的滞后量化出来(约 1 行/5 分钟, 不刷屏)。
var _last5mBarTs int64
var _last5mBarSeenAt int64   // 上次"看到新 bar"的墙钟 ms（0=尚未见过）
var _last5mStaleWarnAt int64 // 上次打"刷新假活"告警的墙钟 ms（12 分钟节流）

func (e *Engine) addLog(msg string) {
	log.Printf("[引擎] %s", msg) // 直接调 log.Printf, 不走 logf 的 _logMu (避免死锁)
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
	// keepAll=false(分类/默认): 前端传什么就扫什么 ——
	//   默认路径 main.go 传 pf14前200; 分类路径传分类币列表.
	//   [2026-09-06 v1.63 移除白名单裁剪] 原逻辑用 pf14 白名单过滤分类币, 导致
	//   新增分类(z1_stable等)中不在 pf14 的币被静默丢弃, "点击分类只扫分类里的"失效.
	//   扫描池语义由前端选择决定, 引擎不再二次裁剪(仍保留下方 OKX 可交易合约过滤).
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
		// [P2-① 修复] 必须复用 Start 的 wsOnPrice 回调(持仓止盈/止损 WS 级监控)。
		//   原来传空回调(func(sym,md){}), 换币一次就丢掉整条 WS 级持仓监控链路。
		e.ws.Start(wsSymbols, e.wsOnPrice)
	}
}

// minBars5mForLong 做多(LGB)特征要求的最短 5m K线根数。
// 来源: internal/strategies/lgb_long/feat.go 顶部 `if n < 1200 { return feats, false }`
//
//	—— 特征列 ret1152 需要回看 1152 根, 再加预热余量 = 1200。
//
// 5m 缓存深度低于此值时, 做多侧整侧静默失效(不推理、无日志、无信号),
// 曾导致 2026-09-25 全天「做多不开仓」被误判为阈值/口径问题。
const minBars5mForLong = 1200

// refreshCacheGeneric 通用K线缓存刷新（5m/1H/4H共用，避免3份重复代码）
func (e *Engine) refreshCacheGeneric(bar string, target map[string][]okx.Candle, mu *sync.RWMutex, ts *int64) {
	t0 := time.Now() // [2026-11-23 观测] 本轮耗时, 供 5m 收盘延迟探针使用
	defer func() {
		if r := recover(); r != nil {
			logError("engine-api", "[%s缓存刷新PANIC] %v", bar, r)
		}
	}()
	// [2026-09-26 P0] 4H 初始预热期间 5m/1H 让路 —— 4H 独占公开限速桶, 拉得快的往前排。
	//   主循环每分钟触发的 5m/1H 刷新也走这里, 同一闸门拦住, 不会与 4H 抢令牌。
	if bar == "5m" || bar == "1H" {
		if atomic.LoadInt32(&e._warmup4HPending) == 1 {
			logDebug("engine-api", "[%s缓存刷新] 4H初始预热进行中, 本轮让路", bar)
			return
		}
	}
	count := 0
	var wg sync.WaitGroup
	var muCount sync.Mutex
	temp := make(map[string][]okx.Candle)
	// [2026-11-23] 逐币到位时刻: 记录"这个币的新 K 线是在哪一刻进缓存的"。
	//   没有它, 探针只能在轮末统一取 now, 得出"所有币滞后相同"的退化分布,
	//   看不出"队首 28 秒 / 队尾 125 秒"的真实差异。
	var arrMu sync.Mutex
	arrival := make(map[string]int64, 64)
	// [P2-13] 原逐币 `if err == nil` 静默吞错: 汇总失败数+首例上下文, 刷新结束打一条
	failCnt := 0
	firstFail := ""

	// [P1-3 Fix] 根据 bar 类型选独立信号量，避免 5m/1H/15m 叠加时抢光共享桶
	var sem chan struct{}
	switch bar {
	case "5m":
		sem = e.apiSem5m
	case "1H":
		sem = e.apiSem1H
	case "15m":
		sem = e.apiSem15m
	case "4H":
		sem = e.apiSem4H
	default:
		sem = e.apiSem
	}

	// [2026-08-19 Fix] 一次性快照 e.symbols，避免 range 和 len 读到不同版本
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()

	// [2026-11-24 A+] 排队优先级: 持仓 > 近24h出过信号 > 其余(只改顺序, 不增不减)。
	//   12 并发时排前 36 名可在数秒内到位; 队尾仍是原来的 40-50 秒, 猜错无成本。
	syms = e.prioritizeCacheSyms(syms)
	for _, sym := range syms {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			sem <- struct{}{} // [P1-3 Fix] 独立信号量，单类型限流 6 并发
			defer func() { <-sem }()
			// 先取已有深度, 再决定本轮拉多少根
			var prev []okx.Candle
			if bar == "5m" {
				e._cache5mMu.RLock()
				prev = e.cache5m[s]
				e._cache5mMu.RUnlock()
			}
			nBars := 300
			if bar == "5m" {
				// [2026-09-25 P0 根因修复] 做多(LGB)特征要 1200 根5m K线(要算 ret1152),
				//   而刷新每轮只拉 300 根 = 25 小时 —— 与已有缓存几乎完全重叠,
				//   合并后长度恒定在 ~335 根, **永远长不到 1200**。
				//   上面那句老注释「历史靠多次合并累到1200+」是错的: 每轮新数据的时间窗
				//   都落在已有窗口内部, 并集不增长, 300 根永远只能是 300 根。
				//   实测 cache_5m.gob(2026-09-25 11:41): 419 币 中位335/最大336,
				//   ≥1200 的币 = **0 个** ⇒ lgb_long.Strategy.Evaluate 在
				//   internal/strategies/lgb_long/strategy.go 的 len(C5m)<1200 处直接
				//   return nil ⇒ RecordScanProb 从不被调用 ⇒ 日志「0 次ML推理」
				//   ⇒ 做多侧自上线起一次推理都没发生过。与阈值/行情/截面口径全部无关。
				//   改法: 缓存浅于 1200 时一次性拉满 1500(GetCandles 支持 5 页并行),
				//         补齐后自动回到 300 根增量(合并上限1600, 深度得以维持)。
				if len(prev) < minBars5mForLong {
					nBars = 1500
				}
			}
			candles, err := e.client.GetCandles(s, bar, nBars)
			if err == nil && len(candles) > 0 {
				if bar == "5m" {
					if len(prev) > 0 && len(candles) < 1200 {
						merged := append([]okx.Candle{}, prev...)
						cut := 0
						for i := range merged {
							if merged[i].Ts >= candles[0].Ts {
								cut = i
								break
							}
							cut = i + 1
						}
						merged = append(merged[:cut], candles...)
						if len(merged) > 1600 {
							merged = merged[len(merged)-1600:]
						}
						candles = merged
					}
				}
				muCount.Lock()
				temp[s] = candles
				count++
				nDone := count
				muCount.Unlock()
				arrMu.Lock()
				arrival[s] = time.Now().UnixMilli() // [2026-11-23] 逐币到位时刻(纯观测)
				arrMu.Unlock()
				// [2026-09-26] 增量发布+落盘: 冷启动 5m 要 ~2095 请求(~4 分钟),
				//   旧逻辑只在 wg.Wait 后一次性写 target+落盘, 中途杀进程全丢。
				//   每 50 币把 temp 快照发布到 target 并持久化, 中断后已拉部分不丢。
				if bar == "5m" || bar == "1H" || bar == "4H" {
					if nDone%50 == 0 {
						muCount.Lock()
						snapshot := make(map[string][]okx.Candle, len(temp))
						for k, v := range temp {
							snapshot[k] = v
						}
						muCount.Unlock()
						mu.Lock()
						for k, v := range snapshot {
							target[k] = v
						}
						mu.Unlock()
						e.saveCacheToDisk(bar)
					}
				}
			} else {
				// [P2-13] 原静默吞错(拉取失败/为空直接丢): 计数+首例上下文, 刷新结束统一打
				muCount.Lock()
				failCnt++
				if firstFail == "" {
					firstFail = fmt.Sprintf("%s err=%v n=%d", s, err, len(candles))
				}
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
	// [2026-11-23 观测埋点] 「5m K线收盘 → 真正进缓存」的滞后探针(纯日志, 不参与决策)。
	//   v2: 从"单点最大 ts"升级为**分布**: 中位/P90/最坏 + 陈旧币数 + 失败币数。
	//   原因: 只报 max ts 等于只报"最快的那个币", 是下限不是典型值; 逐币分布才看得出
	//         "大多数币几秒到位 vs 少数币掉队", 也才能在整轮拉空时区分"还没收盘"与"刷新死了"。
	//   只在出现新 bar 时报一行(约 1 行/5 分钟); 另外若连续 >12 分钟没见到新 bar, 单独告警一次。
	if bar == "5m" && len(temp) > 0 {
		nowMs := time.Now().UnixMilli()
		var maxTs int64
		for _, cs := range temp {
			if n := len(cs); n > 0 {
				if ts := cs[n-1].Ts; ts > maxTs {
					maxTs = ts
				}
			}
		}
		if maxTs > 0 {
			barClose := maxTs + 5*60*1000
			stale := 0
			lags := make([]float64, 0, len(temp))
			// [2026-11-23 v3] 用"逐币到位时刻"算滞后, 而不是轮末统一取 now:
			//   队首币在轮次开头就拿到新 bar, 队尾币要等整轮跑完(本轮 84-98s)。
			//   用 now 会把所有人都算成队尾, 分布退化成单点(上一版就是这样)。
			arrMu.Lock()
			for sym, cs := range temp {
				n := len(cs)
				if n == 0 {
					continue
				}
				if ts := cs[n-1].Ts; ts < maxTs { // 手上不是最新那根 => 陈旧币, 单独计数不进分布
					stale++
					continue
				}
				at := arrival[sym]
				if at == 0 { // 兜底: 理论上不会发生(成功分支必写)
					at = nowMs
				}
				lags = append(lags, float64(at-barClose)/1000)
			}
			arrMu.Unlock()
			if len(lags) > 0 && atomic.SwapInt64(&_last5mBarTs, maxTs) != maxTs {
				atomic.StoreInt64(&_last5mBarSeenAt, nowMs)
				sort.Float64s(lags)
				med := lags[len(lags)/2]
				p90i := int(float64(len(lags)) * 0.9)
				if p90i >= len(lags) {
					p90i = len(lags) - 1
				}
				logInfo("engine-api", "[5m缓存到位] 最新bar=%s 到位滞后 最早=%.0fs 中位=%.0fs P90=%.0fs 最坏=%.0fs 陈旧=%d/%d 失败=%d 本轮=%.0fs",
					time.UnixMilli(maxTs).Format("15:04"), lags[0], med, lags[p90i], lags[len(lags)-1],
					stale, len(temp), failCnt, time.Since(t0).Seconds())
			}
		}
	}
	// [2026-11-23] 刷新"假活"告警: 5m bar 每 5 分钟必出新, 连续 12 分钟没见到新 bar
	//   = 刷新链路已死(全量拉空/限速打满/goroutine 卡死), 而 drop-in 探针本身不会吭声。
	//   12 分钟节流报一次, 避免刷屏。
	if bar == "5m" {
		nowMs := time.Now().UnixMilli()
		if seen := atomic.LoadInt64(&_last5mBarSeenAt); seen > 0 && nowMs-seen > 12*60*1000 {
			if nowMs-atomic.LoadInt64(&_last5mStaleWarnAt) > 12*60*1000 {
				atomic.StoreInt64(&_last5mStaleWarnAt, nowMs)
				logWarn("engine-api", "[5m刷新告警] 已 %.0f 分钟没有新 5m bar 进缓存(最后一根=%s), 检查限速/网络",
					float64(nowMs-seen)/60000, time.UnixMilli(atomic.LoadInt64(&_last5mBarTs)).Format("15:04"))
			}
		}
	}
	if failCnt > 0 {
		// [P2-13] 一条/轮汇总, 不刷屏
		logWarn("engine-api", "[%s缓存刷新] %d/%d 个币拉取失败或为空(首例: %s)", bar, failCnt, len(syms), firstFail)
	}
	logDebug("engine-api", "[%s缓存刷新] 完成: %d/%d个币种", bar, count, len(syms))
	// [2026-09-25 P0] 做多侧的深度体检: 低于 minBars5mForLong 的币在做多侧会被
	//   整侧静默跳过(不推理/无日志)。没有这行, "做多0信号"在日志上与
	//   "主循环卡死"/"模型不认可"完全无法区分 —— 2026-09-25 就是这么排查了好几天。
	if bar == "5m" && len(temp) > 0 {
		deep, shallow := 0, 0
		minLen, maxLen := 1<<30, 0
		for _, cs := range temp {
			if len(cs) >= minBars5mForLong {
				deep++
			} else {
				shallow++
			}
			if len(cs) < minLen {
				minLen = len(cs)
			}
			if len(cs) > maxLen {
				maxLen = len(cs)
			}
		}
		if shallow > 0 {
			logInfo("engine-api", "[5m缓存刷新][深度告警] %d/%d 个币 < %d 根(min=%d max=%d) —— 这些币做多侧不会推理",
				shallow, len(temp), minBars5mForLong, minLen, maxLen)
		} else {
			logInfo("engine-api", "[5m缓存刷新][深度] %d/%d 个币 ≥ %d 根(min=%d max=%d), 做多侧可推理",
				deep, len(temp), minBars5mForLong, minLen, maxLen)
		}
	}
	// [加速] 刷新后落盘，下次重启免冷启动
	if bar == "5m" || bar == "1H" || bar == "4H" {
		e.saveCacheToDisk(bar)
	}
	// [2026-09-05] z1 截面/市场背景特征(34维模型): 1H 刷新后喂入截面注册表
	if bar == "1H" && len(temp) > 0 {
		signal.UpdateUniverse1H(temp)
		// [2026-09-16] 独立喂等权市场指数(空单门控), 不依赖 evaluateML 是否执行.
		// 扫描池 1H 刷新是 CS universe 之外的第二条 Feed 路径, 满仓时仍会跑.
		if e.strategyRouter != nil {
			for sym, cs := range temp {
				e.strategyRouter.FeedMarketIndex(sym, cs)
			}
		}
	}
}

// refreshWarmupCache 刷新K线缓存（先收集数据，最后一次性写入，不阻塞scanCycle）
func (e *Engine) refreshWarmupCache() {
	defer func() {
		if r := recover(); r != nil {
			logError("engine-api", "[缓存刷新PANIC] %v", r)
		}
	}()
	e.addLog("[4H缓存刷新] 开始更新K线缓存...")
	count := 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	var failMu sync.Mutex
	failCnt := 0

	// 先收集到临时map，不碰warmupCache
	tempCache := make(map[string][]okx.Candle)

	// [2026-09-13 P0-6 审计修复] e.symbols 快照读
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()
	for _, sym := range syms {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			e.apiSem <- struct{}{} // 共享全局信号量
			defer func() { <-e.apiSem }()
			// [2026-09-09 修复] 偶发失败(网络抖动/限速)不重试 -> 该币4H维永久缺失,
			// 实测导致刷新完成度跌到360/473, 34维特征H4族退化, 过线信号从12轮/天掉到1轮
			var candles []okx.Candle
			var err error
			for attempt := 0; attempt < 3; attempt++ {
				candles, err = e.client.GetCandles(s, "4H", 300)
				if err == nil && len(candles) > 0 {
					break
				}
				time.Sleep(time.Duration(150*(attempt+1)) * time.Millisecond)
			}
			if err == nil && len(candles) > 0 {
				mu.Lock()
				tempCache[s] = candles
				count++
				mu.Unlock()
			} else {
				failMu.Lock()
				failCnt++
				failMu.Unlock()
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
	e.addLog(fmt.Sprintf("[4H缓存刷新] 完成: %d/%d个币种 (失败重试后仍缺%d)", count, len(e.symbols), failCnt))
	// [2026-09-13] 打印真实扫描覆盖率。scanCycle 里 `if !hasCache { return }` 会静默跳过
	// 没有4H缓存的币 —— 覆盖率不足时"信号少"但没有任何报错, 极难排查(09/13 踩过)。
	{
		e._warmupCacheMu.RLock()
		_cov := len(e.warmupCache)
		e._warmupCacheMu.RUnlock()
		e.mu.RLock()
		_pool := len(e.symbols)
		e.mu.RUnlock()
		if _pool > 0 && _cov*10 < _pool*9 {
			e.addLog(fmt.Sprintf("[扫描覆盖] ⚠ 4H缓存 %d/%d 币(%.0f%%), 本周期有 %d 个币会被静默跳过",
				_cov, _pool, 100*float64(_cov)/float64(_pool), _pool-_cov))
		}
	}

	// 刷新后更新所有币种的市场状态分类
	e.ClassifyAll()
}

// SyncBalance 同步余额
func (e *Engine) SyncBalance() {
	bal, err := e.client.GetBalance()
	if err != nil { // [非关键] degrade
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
	lastSaved := atomic.LoadInt64(&e.peakResetBits)
	peakOld := math.Float64frombits(atomic.LoadUint64(&e.peakEquity))
	// [2026-11-25] 7 天硬清空 → 连续衰减(见 peak_state.go 说明)。
	//   旧实现每 7 天把峰值重设成当前权益, 慢跌完全不受保护(实盘口径 MDD -46.0%);
	//   新实现每天按 DD_BRAKE_DECAY_PER_DAY 衰减, 回撤越久门槛越低(实测 -39.4%, 最长锁 17 天)。
	peakNew := updatePeak(peakOld, lastSaved, currentEq, now, BrakeDecayPerDay())
	atomic.StoreUint64(&e.peakEquity, math.Float64bits(peakNew))
	atomic.StoreInt64(&e.peakResetBits, now)
	maybePersistPeak(peakNew, now)
	// [2026-09-28] 余额日志节流 10 秒(与持仓监控同频)
	now32 := time.Now()
	if now32.Sub(e._lastBalLog) >= 10*time.Second {
		e._lastBalLog = now32
		e.addLog(fmt.Sprintf("余额已同步: $%.2f (总权益 $%.2f)", e.getPaperBal(), e.getTotalEq()))
		// [2026-10-26 影子可见性] 观察模式: 同一 10 秒节流打一条影子账户行(虚拟权益/浮动/保证金/持仓/累计),
		//   与"余额已同步"同频, 便于直接看影子赚亏 —— 用户要求"影子也得十秒打一次虚拟资产"。
		// [2026-11-24 并行影子] 原条件是 IsObserveOnly(), 实盘模式下这行[影子账户]根本不打;
		//   而且它遍历 GetPositions() 过滤 p.Shadow —— 分表后永远空 → 浮动恒 0。
		//   用户报"影子持仓价格在浮动, 但影子总账没有变"就是这两条叠加造成的。
		if trade.IsObserveOnly() || shadowParallel() {
			px := make(map[string]float64, 8)
			for sym, p := range e.executor.GetShadowPositions() {
				if p == nil {
					continue
				}
				if md := e.freshPrice(sym); md != nil && md.Price > 0 {
					px[sym] = md.Price
				}
			}
			r := e.executor.ShadowSnapshot(px)
			// [2026-10-27 用户要求] 权益 = **实时权益**(本金+浮动+已实现), 本金单独列出。
			//   旧行为只打印起始本金, 用户看日志以为"权益一直不变"。
			liveEq := r.Equity + r.Unrealized
			// [2026-11-07] 与前端 eqPct 同口径: 账户收益率 = 结算权益/启动资金-1 (见 shadowAcctPctLocked)。
			//   旧日志只打"合计"(逐笔收益率之和), 忽略单仓只占权益约 0.7 倍, 比真实高估约 1.23 倍,
			//   导致日志 61.6% 与看板 49.9% 两块屏幕互相打架。两个都打, 账户在前。
			e.addLog(fmt.Sprintf("[影子账户] 权益$%.2f (浮动%+.2f, 保证金$%.2f, 已结算$%.2f) | 持仓%d/%d [%s] | 累计%d笔 账户%+.1f%% 合计%+.1f%% PF%.2f 胜率%.1f%%",
				liveEq, r.Unrealized, r.Used, r.Equity, r.N, r.MaxPos, r.Brief(), r.Closed, r.AcctPct, r.SumPct, r.PF, r.WR*100))
		}
	}
}

// SetLeverage 设置杠杆倍数 (intent 口径: 只改意图/设置值, 写进 e.leverage 供 GetStatus 展示;
// 实际生效杠杆由 trade/executor.go OpenPosition 与交易所限额决定, 可能被降档 —— 实值见持仓 lever / trades 行 leverage)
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
	// [2026-09-14] 把 thresholds_go.json 的实际决策阈值注入扫描摘要统计, 使"[过阈值 N 次]"
	//   的统计口径与真实开仓判定同源。此前统计写死 0.50, 与决策口径脱节(改 0.51 后看不出来)。
	if lt, st := ml.GetThresholds(); lt > 0 || st > 0 {
		signal.SetScanThresholds(lt, st)
	}
	e.strategyRouter = signal.NewStrategyRouterML(e.sigEngine, ml)
	// 注入实时数据回调
	e.strategyRouter.SetRealtimeDataProvider(e.GetRealtimeData)
	// [2026-09-10] 注入BTC regime回调(BTC_BEAR暂停多用)
	e.strategyRouter.SetBtcRegimeProvider(func() string { return e.GetRegime("BTC-USDT-SWAP").State })
	e.addLog(fmt.Sprintf("[ML] 模型已注入策略路由 (%d特征/%d分类)", ml.FeatureCount(), ml.NumClass()))
}

// SetCfgHash 设置配置指纹(模型+阈值+risk段的 sha256 前12位), 转发给 executor 写入 trades.db。
// [2026-09-14] 由 main.go 在加载完 model/thresholds/config 后调用并打印。
// 为什么需要它: Version 只等于 git describe(纯代码), 而本项目"模型/阈值运行时读, 换模型只需重启",
// 所以换模型、改 thresholds_go.json、改 config.json 的 risk 段都不会改变 Version。
// 分析交易表现时必须按 (Version, CfgHash) 双键分组, 否则会把不同配置的交易混成一组。
func (e *Engine) SetCfgHash(h string) {
	e.cfgHash = h
	if e.executor != nil {
		e.executor.SetCfgHash(h)
	}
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

// MarkOpenedSinceStart 记录"启动后开过仓"的币种: 启动清理 goroutine 不得把它的
// 保护单当残留 OCO 撤掉。scanCycle 开仓路径与手动交易接口(handleTradeContract)共用。
func (e *Engine) MarkOpenedSinceStart(symbol string) {
	e.openedSinceStartMu.Lock()
	e.openedSinceStart[symbol] = true
	e.openedSinceStartMu.Unlock()
}

// fundingRefreshLoop 每30分钟批量刷新全量币种的funding rate。
// funding每8h结算一次，30min TTL绰绰有余。
// 替代原逐币REST（每扫描800+次 → 每30min 470次，27/s → 0.26/s）。
func (e *Engine) fundingRefreshLoop() {
	// [P2-③ 修复] 防堆叠: Start() 每次进入都会 `go e.fundingRefreshLoop()`,
	//   停机重启/前端反复启动会叠出多个 30 分钟 ticker 同时刷全市场 funding
	//   (每轮 ~470 请求 × N 个循环 = 白耗私有/公共限流)。CAS 保证全局只跑一个。
	if !atomic.CompareAndSwapInt32(&e._fundingLoopRunning, 0, 1) {
		logInfo("engine-api", "[funding] 刷新循环已在运行, 跳过重复启动")
		return
	}
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	e.refreshAllFunding() // 启动即刷一轮
	for range ticker.C {
		e.refreshAllFunding()
	}
}

// refreshAllFunding 批量刷新全部币种的funding rate + OBI。
func (e *Engine) refreshAllFunding() {
	// [2026-09-25 3-5] 快照读：range e.symbols 期间 SetSymbols 若被调用即 data race
	e.mu.RLock()
	syms := make([]string, len(e.symbols))
	copy(syms, e.symbols)
	e.mu.RUnlock()
	for _, sym := range syms {
		e.FetchRealtimeData(sym)
		time.Sleep(50 * time.Millisecond) // 20/s，在OKX限流内
	}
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
	// [2026-11-20 P0-1 死锁修复] posCount 必须在取 engine.e.mu 之前算好:
	// 持 engine.e.mu 期间调 executor.GetPositions(executor.e.mu.RLock) 会与
	// syncFromOKXOnce(executor.e.mu → addLog→engine.e.mu) 构成锁序环 → 死锁。
	posCount := len(e.executor.GetPositions())
	e.mu.RLock()
	defer e.mu.RUnlock()
	// mode 必须反映真实下单账户：旧代码写死 "live"，模拟盘余额被当成实盘看，
	// 前端显示 $69 而实盘只有 $9.68。
	mode := "live"
	if atomic.LoadInt32(&e.demoMode) == 1 {
		mode = "demo"
	}
	// [口径标注 2026-10-01] leverage = intent(意图/设置值), 不是实际生效杠杆:
	//   开仓可被交易所限额降档(trade/executor.go OpenPosition 降档后才是真正生效值),
	//   实值口径见持仓 lever / leverage_actual 与 /api/trades 明细行 leverage (docs/parameters.md §5.2)。
	return map[string]interface{}{
		"running":         e.running,
		"mode":            mode,
		"tradeType":       "contract",
		"leverage":        fmt.Sprintf("%d", e.leverage), // 旧字段(保留兼容): intent 口径
		"leverage_intent": e.leverage,                    // [口径标注] intent = 设置值, 非实值
		"marginMode":      "isolated",
		"balance":         e.getPaperBal(),
		"totalEq":         e.getTotalEq(),
		"positions":       posCount,
		"symbols":         len(e.symbols),
		"goroutines":      runtime.NumGoroutine(),
		"logs":            e.logs,
	}
}

// posView 单个持仓的前端视图(影子仓与实盘仓共用同一套字段)。
//
// 价格 cur 缺失(WS 断流/币太冷)时 pnl 记 0 而不是猜 —— 与 ShadowSnapshot 的口径一致。
func (e *Engine) posView(sym string, p *trade.Position, cur float64) map[string]interface{} {
	notional := p.Size * p.EntryPrice * p.CtVal
	var pnlPct, pnlUSD float64
	if cur > 0 && p.EntryPrice > 0 {
		if p.Side == "buy" {
			pnlPct = (cur/p.EntryPrice - 1) * 100
		} else {
			pnlPct = (1 - cur/p.EntryPrice) * 100
		}
		pnlUSD = pnlPct / 100 * notional
	}
	slPct, tpPct := 0.0, 0.0
	if p.EntryPrice > 0 {
		if p.Side == "buy" {
			if p.StopLoss > 0 {
				slPct = (1 - p.StopLoss/p.EntryPrice) * 100
			}
			if p.TakeProfit > 0 {
				tpPct = (p.TakeProfit/p.EntryPrice - 1) * 100
			}
		} else {
			if p.StopLoss > 0 {
				slPct = (p.StopLoss/p.EntryPrice - 1) * 100
			}
			if p.TakeProfit > 0 {
				tpPct = (1 - p.TakeProfit/p.EntryPrice) * 100
			}
		}
	}
	heldMin := 0
	if !p.FilledAt.IsZero() {
		heldMin = int(time.Since(p.FilledAt).Minutes())
	}
	margin := p.ShadowMargin
	if margin <= 0 && p.Leverage > 0 {
		margin = notional / float64(p.Leverage) // 实盘仓没有常驻保证金字断, 按 名义/杠杆 还原
	}
	return map[string]interface{}{
		"symbol": sym, "side": p.Side, "shadow": p.Shadow,
		"entry": p.EntryPrice, "price": cur,
		"pnlPct": pnlPct, "pnlUSD": pnlUSD, "highestPnl": p.HighestPnl,
		"size": p.Size, "ctVal": p.CtVal, "notional": notional,
		"margin": margin, "lever": p.Leverage,
		"sl": p.StopLoss, "tp": p.TakeProfit, "slPct": slPct, "tpPct": tpPct,
		"holdMin": heldMin, "holdMaxMin": p.HoldMaxMin,
		"trailBest": p.TrailBest, "trailArmed": trailArmedShown(p), "trailArmedRaw": p.TrailArmed,
		"trailMode":   trailModeTag(),   // [2026-11-24] 面板显示当前出场模式(rel30/abs0.1)
		"trailArmPct": trailArmPctOf(p), // [2026-11-24] 本仓生效的启用线(强单2.5/普通1.25)
		"entryTime":   p.FilledAt.Format("01-02 15:04"),
	}
}

// PositionsReportJSON 账户/持仓总快照(前端主数据源, GET /api/positions)。
//
//	观察模式: positions 全是影子仓, shadow 块是主口径;
//	实盘模式: positions 是真实仓位(本地 SL/TP/TRAIL 只有引擎知道, 交易所侧没有), shadow 块仅作观察期归档。
//
// 顶层 equity/balance 恒为真账户(OKX)口径, 由 SyncBalance 维护。
func (e *Engine) PositionsReportJSON() map[string]interface{} {
	observe := trade.IsObserveOnly()
	mode := "live"
	if atomic.LoadInt32(&e.demoMode) == 1 {
		mode = "demo"
	}
	out := map[string]interface{}{
		"observeOnly": observe,
		"mode":        mode,
		"equity":      e.getTotalEq(),
		"balance":     e.getPaperBal(),
	}
	if e.executor == nil {
		out["positions"] = []map[string]interface{}{}
		return out
	}

	all := e.executor.GetPositions()
	px := make(map[string]float64, len(all))
	for sym, p := range all {
		if p == nil || p.EntryPrice <= 0 {
			continue
		}
		if md := e.freshPrice(sym); md != nil && md.Price > 0 {
			px[sym] = md.Price
		}
	}

	views := make([]map[string]interface{}, 0, len(all))
	var realFloat float64
	for sym, p := range all {
		if p == nil {
			continue
		}
		v := e.posView(sym, p, px[sym])
		views = append(views, v)
		realFloat += v["pnlUSD"].(float64)
	}
	// [2026-11-24 分表] 影子仓已从 e.positions 移到 executor.shadowPos, 单独取;
	//   shadow 视图的价也要补上(上面 px 只按实盘 symbol 建)。
	shadowAll := e.executor.GetShadowPositions()
	shadowViews := make([]map[string]interface{}, 0, len(shadowAll))
	for sym, p := range shadowAll {
		if p == nil {
			continue
		}
		sp := px[sym]
		if sp <= 0 {
			if md := e.freshPrice(sym); md != nil {
				sp = md.Price
			}
		}
		// [2026-11-24 必修] 影子币的价格必须回填进 px —— 下面 ShadowSnapshot(px) 靠它算
		//   Unrealized(浮动盈亏汇总)。不回填的后果: 每笔仓的 pnlPct 正常(posView 单独有兜底),
		//   但影子总账的 unrealized 恒 0 → liveEquity 不随浮盈浮动, 用户看到"价格在动、总账不动"。
		if sp > 0 {
			px[sym] = sp
		}
		shadowViews = append(shadowViews, e.posView(sym, p, sp))
	}
	bySym := func(list []map[string]interface{}) {
		sort.Slice(list, func(i, j int) bool { return list[i]["symbol"].(string) < list[j]["symbol"].(string) })
	}
	bySym(views)
	bySym(shadowViews)

	out["positions"] = views
	out["realUnrealized"] = realFloat
	// [2026-11-25] 回撤刹车状态(面板展示: 何时衰减 / 何时恢复满仓)
	out["brake"] = e.BrakeStatus(e.getTotalEq())
	// [2026-11-24] 并行影子开关: 面板据此显示「实盘 + 影子并行」徽标。
	//   语义 = 实盘每开一仓同时建一个独立影子仓(不占床位/不碰钱)做 WS-vs-OCO 对照。
	out["shadowParallel"] = shadowParallel()

	// 影子账户汇总(与 [影子账户] 日志行、/api/shadow 同源)
	sr := e.executor.ShadowSnapshot(px)
	out["shadow"] = map[string]interface{}{
		"startEquity": e.executor.ShadowStartEquity(),
		"equity":      sr.Equity,
		"unrealized":  sr.Unrealized,
		"liveEquity":  sr.Equity + sr.Unrealized,
		"marginUsed":  sr.Used,
		"peak":        e.executor.ShadowPeak(),
		"n":           sr.N,
		"maxPos":      sr.MaxPos,
		"closed":      sr.Closed,
		"sumPct":      sr.SumPct,
		"pf":          sr.PF,
		"wr":          sr.WR * 100,
		"positions":   shadowViews,
		// [2026-11-25 修] 影子账本自己的刹车状态。在此之前前端影子视图读的是顶层
		//   brake(实盘: 峰值$476/恢复线$438)，而影子权益是 $2500 —— 数字对不上，
		//   且并行影子开仓走 shadowSizeFor() 本来就不乘刹车(applies=false)。
		"brake": e.ShadowBrakeStatus(sr.Equity + sr.Unrealized),
	}
	return out
}

// ShadowReportJSON 影子账户快照(/api/shadow, 兼容旧前端)。
func (e *Engine) ShadowReportJSON() map[string]interface{} {
	r := e.PositionsReportJSON()
	out, ok := r["shadow"].(map[string]interface{})
	if !ok {
		return map[string]interface{}{"observeOnly": r["observeOnly"]}
	}
	out["observeOnly"] = r["observeOnly"]
	return out
}

// priceStr 通用价格格式化（根据价格大小自动选择精度）
