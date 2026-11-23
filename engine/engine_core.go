package engine

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// === [2026-11-18 扫描耗时观测] ===
//
// 旧的 `if scanMs > 5000 {}` 是**空块**: 慢扫描从来没有日志, 想估"扫完全池要多久"
// 只能靠"5分钟评估次数 ÷ 每批币数"反推, 误差来源多且不可验证。
//
// 这里每轮把 scanMs 收进样本, 随 5 分钟摘要多打一条 [扫描耗时] 分布。
// 纯观测: 不参与任何决策, 不改动既有 [扫描摘要] 行格式 —— 前端 v2/app.js 的
// RE_FUNNEL、tools/logsite.py、Kali 采集端的正则都按原格式解析, 不能动。
var scanDurSamples struct {
	mu   sync.Mutex
	durs []int64
}

func recordScanMs(ms int64) {
	scanDurSamples.mu.Lock()
	if len(scanDurSamples.durs) < 10000 { // 防御: 5分钟内最多 150 轮, 给足余量
		scanDurSamples.durs = append(scanDurSamples.durs, ms)
	}
	scanDurSamples.mu.Unlock()
}

func takeScanMs() []int64 {
	scanDurSamples.mu.Lock()
	d := scanDurSamples.durs
	scanDurSamples.durs = nil
	scanDurSamples.mu.Unlock()
	return d
}

// reportScanDur 打近5分钟每轮扫描耗时分布, 并折算"扫完全池需要多久"。
func (e *Engine) reportScanDur(evalCount int64) {
	d := takeScanMs()
	if len(d) == 0 {
		return
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	n := len(d)
	med := d[n/2]
	p90 := d[int(float64(n)*0.9)]
	mx := d[n-1]
	perCycle := float64(evalCount) / float64(n) // 每轮实际评估币数
	e.mu.RLock()
	total := len(e.symbols)
	e.mu.RUnlock()
	// 周期 = 5分钟窗口 / 轮次(含每轮固定 Sleep 2s 与其他开销);
	// 不能用 med(纯扫描耗时) 折算, 否则会把"一圈16秒"算成"1.5秒"。
	cycleMs := 0.0
	if n > 0 {
		cycleMs = 300000.0 / float64(n)
	}
	cover := 0.0
	if perCycle > 0 && total > 0 {
		cover = float64(total) / perCycle * cycleMs / 1000.0
	}
	e.addLog(fmt.Sprintf("[扫描耗时] 近5分钟 轮次=%d 周期≈%.0fms 扫描中位=%dms P90=%dms 最大=%dms 每轮评估≈%.0f币 全池%d币一圈≈%.1fs",
		n, cycleMs, med, p90, mx, perCycle, total, cover))
}

// === [2026-10-01 P0-3 关停竞态] 全局 stop 位 ===
//
// 动机: 旧关停路径只在 Stop() 末尾把 e.running 置 false, 而异步开仓流水线
// (engine_scan.go 的 openWithTimeout goroutine, 60s 超时后仍可能继续下单)与各
// 后台任务并不都感知它 —— 退出瞬间可能仍有一笔开仓在路上(停机后又下新单,
// 之后再没人给它补 OCO)。这里提供进程级 stop 位:
//
//	SetStopping() 置位(eng.Stop() 第一件事调它); Start() 清零
//	(UI 停止→再启动 / handleUpdateSymbols 的 Stop/Restart 循环必须能恢复)。
//	IsStopping() 复用既有方法(engine_types.go P1-3, 语义 !running),
//	SetStopping 同步把 running 置 false, 保证 SetStopping() ⟹ IsStopping()==true,
//	开仓流水线(如 openWithTimeout goroutine 下单前复检)自查即停。
//
// 只新增方法, 不改 engine_scan.go。
var _stopping int32

// SetStopping 置全局停止位(幂等, 并发安全): _stopping=1 且 running=false。
// running 一并清掉是为了让既有 IsStopping()(=!running) 立即为真 —— 两个来源
// 必须同步, 否则 stop 位与 IsStopping() 会给出矛盾答案。
func (e *Engine) SetStopping() {
	atomic.StoreInt32(&_stopping, 1)
	e.mu.Lock()
	e.running = false
	e.mu.Unlock()
}

// Stopping 全局停止位读取(纯 stop 位, 不看 running): 供包内/进程级关停判断。
func (e *Engine) Stopping() bool {
	return atomic.LoadInt32(&_stopping) == 1
}

// WaitOpenPipeline 等异步开仓流水线收敛 [P0-3]。返回 true=已收敛, false=超时未收敛。
//
// "开仓流水线" = mainLoop → scanCycle(Phase1 并行评估 → Phase2 openWithTimeout 开仓尝试)。
// openWithTimeout 的 60s 等待对 scanCycle 是同步 join 的, 故 _scanning 清零即覆盖
// 所有"未超时"的在途开仓。已超时被放弃的 OpenPosition goroutine(engine_scan.go
// 60s 超时后撒手)外部无法追踪 —— 那部分只能靠 IsStopping() 位让流水线自查兜底,
// 以及调用方(main.go)的第二个退出信号强退。
func (e *Engine) WaitOpenPipeline(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if atomic.LoadInt32(&e._scanning) == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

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
		apiSem5m:           make(chan struct{}, 12),   // [加速] 5m 并发 6→12 (OKX 公开 20/2s 内)
		apiSem1H:           make(chan struct{}, 6),    // [P1-3 Fix] 1H缓存独立信号量(6槽)
		apiSem4H:           make(chan struct{}, 12),   // [加速] 4H缓存独立信号量(12槽, 对齐5m)
		apiSem15m:          make(chan struct{}, 6),    // [P1-3 Fix] 15m缓存独立信号量(6槽)
		wsPriceLastValue:   make(map[string]float64),
		wsPriceLastChange:  make(map[string]int64),
		wsPriceLastREST:    make(map[string]int64),
		signalCooldown:     make(map[string]int64),
		_no4HLogAt:         make(map[string]int64),
		openedSinceStart:   make(map[string]bool),
		realtimeData: make(map[string]struct {
			fundingRate float64
			obi         float64
		}),
		Version: "unknown", // [2026-08-14 版本标识] 启动后由git describe填充, 写入trades.db区分版本数据
	}
	// [P2-10/P2-14] 告警埋点与仓位开关配置(默认 vol_target_sizing=false 零行为变化)
	e.alertConfig = loadAlertConfig()
	// [2026-11-20 P0] 峰值跨重启: 内存峰值重启即归零 → 回撤刹车被绕过(实测 −14.7% 未触发)。
	e.restorePeak()
	logInfo("engine-alert", "[告警配置] vol_target_sizing=%v daily_loss_alert_u=%.1fU (告警只打日志, 不触发任何交易动作)",
		e.alertConfig.volTargetSizing, e.alertConfig.dailyLossAlertU)
	// [加速] 拉OKX全量SWAP合约改为异步, 不阻塞启动(同步网络调用曾卡开机数分钟)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				buf := make([]byte, 4096)
				n := runtime.Stack(buf, false)
				logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
			}
		}()
		if insts, ierr := client.GetTradableSymbolsLive("SWAP"); ierr == nil && len(insts) > 0 {
			all := make([]string, 0, len(insts))
			for s := range insts {
				all = append(all, s)
			}
			e.mu.Lock()
			e.allSymbols = all
			e.mu.Unlock()
		} else {
			e.mu.Lock()
			e.allSymbols = symbols
			e.mu.Unlock()
		}
	}()

	// 平仓后自动同步余额
	e.executor.SetOnCloseSync(func() { e.SyncBalance() })
	e.executor.SetOnCloseLog(func(msg string) { e.addLog(msg) })

	// [2026-09-28] 交易审计日志
	if auditDir := os.Getenv("AUDIT_DIR"); auditDir != "" {
		if al, err := NewAuditLogger(auditDir); err == nil {
			e.audit = al
			logInfo("audit", "审计日志已启用: %s", auditDir)
		} else {
			logWarn("audit", "审计日志初始化失败: %v", err)
		}
	}
	return e
}

// wsOnPrice WS 行情回调(WS 级监控): 持仓币用防冻结新鲜价做止盈/止损检查。
// [P2-① 修复] Start 与 UpdateSymbols 必须共用本回调。UpdateSymbols 原来换币重启 WS 时
//
//	传了空回调(func(sym,md){}), 之后每笔持仓的止盈/止损检查整条链路丢失 ——
//	换一次扫描池, 持仓就只剩 30s 周期监控兜底, WS 级实时检查静默失效。
func (e *Engine) wsOnPrice(sym string, md *MarketData) {
	if pos := e.executor.GetPosition(sym); pos != nil {
		// [2026-08-23 修复] 止盈/止损检查必须用防冻结的新鲜价。
		// 之前直接用 md.Price：若该币 WS ticker 停推导致价格冻结(如 ADBE 卡 277.21
		// 而 REST 现价 297.2)，会误判瞬间盈利/亏损 → "刚开仓就平仓"或"该止损不止损"。
		// 改用 freshPrice(WS 冻结检测 + REST 兜底)，与开仓路径一致。
		// onUpdate 由 go 协程调用(ws_manager.go)，REST 兜底不阻塞 WS 读循环。
		fresh := e.freshPrice(sym)
		if fresh != nil && fresh.Price > 0 {
			// [2026-10-27] 影子仓必须传**真指针**: ShadowTryExit 要做身份校验,
			//   传副本会退化(虽已改为等价校验兜底, 这里仍按最严格方式调用)。
			if pos.Shadow {
				e.executor.ShadowTryExit(pos, fresh.Price)
				return
			}
			posCopy := *pos
			e.checkPositionPrice(&posCopy, fresh.Price)
		}
	}
}

// Start 启动引擎
// BuildVersion 构建期注入的版本标识（ldflags -X），空则回退 git describe。
var BuildVersion = ""

func (e *Engine) Start() error {
	// [2026-10-01 P0-3] 重启清零全局 stop 位: UI 停止→再启动 / handleUpdateSymbols 的
	//   Stop/Restart 循环必须能恢复运行; 不清零则 Stop 后 mainLoop 会被 Stopping() 永久闸死。
	atomic.StoreInt32(&_stopping, 0)
	e.addLog("[启动诊断] Start() 已进入")
	go e.fundingRefreshLoop()
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return fmt.Errorf("引擎已在运行")
	}
	e.running = true
	e.mu.Unlock()

	// [2026-08-14 版本标识] 启动时探测git tag写入trades.db, 区分不同版本交易数据
	// [2026-09-28] git describe 加 3s 超时
	gitCh := make(chan struct{}, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				buf := make([]byte, 4096)
				n := runtime.Stack(buf, false)
				logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
			}
		}()
		defer func() { gitCh <- struct{}{} }()
		// [2026-11-19] 优先用构建期注入的版本(交叉编译/VPS 上没有 .git 也能标对版本)
		//   go build -ldflags "-X quant-engine/engine.BuildVersion=$(git rev-parse --short HEAD)"
		//   否则回退 git describe(本机开发); 都没有才 unknown。
		//   旧写法写死 "git.exe" 在 Linux 上必然失败 → VPS 日志长期显示 unknown, 无法对应到 commit。
		if BuildVersion != "" {
			e.Version = BuildVersion
		} else if out, gerr := exec.Command("git", "describe", "--tags", "--always").Output(); gerr == nil {
			v := strings.TrimSpace(string(out))
			if v != "" {
				e.Version = v
			}
		} else {
			e.Version = "unknown"
		}
	}()
	select {
	case <-gitCh:
	case <-time.After(3 * time.Second):
		e.Version = "unknown"
	}
	e.executor.SetVersion(e.Version)
	logInfo("engine-core", "[版本] 引擎版本标识: %s (写入trades.db)", e.Version)

	// [2026-09-07] CS Universe 全市场1H刷新: 截面排名universe对齐训练端(410币),
	// 修复实盘只喂扫描池(108币)导致的概率上尾压平(回测0.742 vs 实盘0.523)
	e.addLog("[启动诊断] git describe 完成, 启动 CS Universe...")
	e.StartCSUniverseRefresher()

	// 同步余额 — [2026-09-28] 加 5s 超时
	balCh := make(chan struct{}, 1)
	var bal *okx.Balance
	var balErr error
	go func() {
		defer func() {
			if r := recover(); r != nil {
				buf := make([]byte, 4096)
				n := runtime.Stack(buf, false)
				logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
			}
		}()
		defer func() { balCh <- struct{}{} }()
		bal, balErr = e.client.GetBalance()
	}()
	select {
	case <-balCh:
	case <-time.After(5 * time.Second):
		balErr = fmt.Errorf("GetBalance 5s 超时")
	}
	if balErr != nil { // [非关键] degrade
		logError("engine-core", "[引擎] 余额查询失败: %v", balErr)
	} else if bal != nil {
		for _, d := range bal.Details {
			if d.Ccy == "USDT" {
				e.setPaperBal(d.AvailBal)
				e.setTotalEq(d.Eq)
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
				logError("engine-core", "[主循环PANIC] %v\n%s", r, buf[:n])
			}
		}()
		// [2026-09-13 P0修复] 原来是裸 <-posSynced 无条件等待, 是回归 bug。
		// close(posSynced) 之前有一段同步清理: 逐币查"残留OCO孤儿单"(479币×API) + SyncFromOKX,
		// 限流/代理慢时耗时 8~12 分钟, 09/13 05:07 那次实例直接永久卡死 ⇒ 主循环从未启动。
		// 现象: 引擎看似在跑(WS/缓存刷新/余额同步都正常), 但一条 [信号] 都没有,
		//       且连 [4H预热等待] 都不打印 —— 因为卡在这行, 后面的代码根本没执行。
		// 改: 最多等 60 秒, 超时就先启动主循环(持仓对账/清理继续在后台跑)。
		select {
		case <-posSynced:
		case <-time.After(60 * time.Second):
			logWarn("engine-core", "[启动] 持仓同步/OCO清理 60s 未完成, 先启动主循环(后台继续对账)")
		}
		// [2026-09-08 P0修复] 等待4H预热就绪再开主循环: warmupCache未填满时gate/4hVeto
		// 静默失效(RAY事故: 启动后16分钟内开仓, gate拿空/错数据放行)。最多等90秒。
		{
			// [2026-09-13 修复] 门槛原来写死 100, 与扫描池大小无关。
			// 实测 07:42:34 那次启动 warmupCache 只有 100/479 就放行了主循环,
			// 而 scanCycle 里 `if !hasCache { return }` 会把其余 379 个币**静默跳过**
			// => 实际只扫 1/5 的币, 现象是"信号明显变少但没有任何报错"。
			// 改为按扫描池 90% 等待(上限 300s), 并把覆盖率写进日志。
			e.mu.RLock()
			pool := len(e.symbols)
			e.mu.RUnlock()
			target := pool * 9 / 10
			if target < 100 {
				target = 100
			}
			waited := 0
			for waited < 300 {
				e._warmupCacheMu.RLock()
				n4h := len(e.warmupCache)
				e._warmupCacheMu.RUnlock()
				if n4h >= target {
					break
				}
				time.Sleep(2 * time.Second)
				waited += 2
			}
			e._warmupCacheMu.RLock()
			n4h := len(e.warmupCache)
			e._warmupCacheMu.RUnlock()
			status := ", 已就绪"
			if n4h < target {
				status = fmt.Sprintf(", 超时! 仅 %d/%d 币有4H缓存, 余下会被静默跳过", n4h, pool)
			}
			e.addLog(fmt.Sprintf("[启动] 4H预热等待 %ds (warmupCache=%d币/目标%d%s)", waited, n4h, target, status))
		}
		e.addLog("[启动] 持仓同步完成，主循环 goroutine 已启动")
		e.mainLoop()
	}()

	// [修复] 持仓同步 1 个请求搞定: GetPositions 即知实盘有什么仓, 立刻放行交易。
	// 原来逐币扫 419 次挂单/OCO 再算同步, 50 秒+ 全在挡开仓。
	go func() {
		defer func() {
			if r := recover(); r != nil {
				buf := make([]byte, 4096)
				n := runtime.Stack(buf, false)
				logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
			}
		}()
		// 1) 一次拉真实持仓, 标记同步完成 → 不再拦开仓
		//
		// [2026-09-25 P0 修复] SyncFromOKX 无超时兜底 → 私有接口卡住时
		//   _initialPosSynced 永远停在 0 → 防超仓硬闸(见下方 scanCycle 内
		//   `if atomic.LoadInt32(&e._initialPosSynced) == 0 { return }`)
		//   退化成"永久禁开仓"开关, 引擎空转。
		//   日志实证 2026-09-25: 09:54:19 报「60s 未完成, 先启动主循环」后,
		//   09:54:23~09:56:42 连续 10 轮被该闸拦死; 同期主循环的
		//   `[同步] OKX返回0个持仓` 仍正常打出 ⇒ 私有接口没死, 是启动这一次调用卡住了。
		//   改法: 20s 未返回即强制放行并打 WARN。宁可降级为"边跑边对账"
		//   (主循环每轮本就在同步持仓), 也不能永久停机。
		syncDone := make(chan error, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					buf := make([]byte, 4096)
					n := runtime.Stack(buf, false)
					logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
				}
			}()
			syncDone <- e.executor.SyncFromOKX()
		}()
		select {
		case serr := <-syncDone:
			// [P0-C2 修复] 快速报错同样要设防: 原实现只有 20s 超时分支 SetPosSyncUnknown(true),
			//   SyncFromOKX 秒回 err(限流/网络错)时 e.positions 仍是空表却直接放行开仓 ——
			//   与 EWZ 重复开仓同型。err != nil 一律标记同步未知窗口(开仓前查 OKX 真仓防重复)。
			if serr != nil {
				e.addLog(fmt.Sprintf("[启动][WARN] SyncFromOKX 失败: %v, 标记同步未知窗口(开仓前查OKX真仓防重复)", serr))
				e.executor.SetPosSyncUnknown(true)
			}
		case <-time.After(20 * time.Second):
			e.addLog("[启动][WARN] GetPositions 20s 未返回, 强制放行开仓闸(降级为边跑边对账)")
			// [10-09 重启重复开仓根治] 标记同步未知窗口: 窗口内每笔开仓前查OKX真仓防重复
			//   (15:14 EWZ 重复开仓实锤: 放行时空仓位表让"已有持仓"检查失效)
			e.executor.SetPosSyncUnknown(true)
		}
		atomic.StoreInt32(&e._initialPosSynced, 1)
		close(posSynced)

		// 2) 后台清理/补挂, 不挡交易
		//    逻辑: 有仓无保护单→补挂OCO; 无仓有单→清残留
		livePosSyms := make(map[string]bool)
		if livePos, lerr := e.client.GetPositions("SWAP"); lerr == nil {
			for _, lp := range livePos {
				if lp.Symbol != "" {
					livePosSyms[lp.Symbol] = true
				}
			}
		} else {
			// [P2-13] 原静默吞错: 启动对账拿不到真实持仓, 清理/补挂全部跳过
			// [P0-C1 修复] 必须直接 return: 原来只打日志继续跑, livePosSyms 是空 map,
			//   下方 352/374 的 `livePosSyms[instId]` 守卫恒为 false → 把真实持仓的
			//   挂单/OCO 全部当"残留"撤掉 → 止损止盈全没了, 裸奔到强平。
			//   清理是破坏性动作, fail-closed: 宁可漏清(残留单无害), 不可误撤(真仓失保护)。
			logWarn("engine-core", "[启动] GetPositions失败, 中止残留清理/补挂对账(fail-closed, 宁漏清勿误撤): %v", lerr)
			return
		}
		// 挂着的保护单
		algoSyms := make(map[string]bool)
		if allAlgos, algErr := e.client.GetAllPendingProtectAlgos(); algErr == nil {
			for _, algo := range allAlgos {
				instId, _ := algo["instId"].(string)
				if instId != "" {
					algoSyms[instId] = true
				}
			}
		} else {
			// [P2-13] 原静默吞错: 保护单列表拿不到, 无法判断谁有仓无保护
			logWarn("engine-core", "[启动] GetAllPendingProtectAlgos失败(保护单对账跳过): %v", algErr)
		}
		// 无仓 → 清残留挂单 + 残留OCO
		if pend, perr := e.client.GetPendingLimitOrders(""); perr == nil {
			cancelled := 0
			for _, ord := range pend {
				ordId, _ := ord["ordId"].(string)
				instId, _ := ord["instId"].(string)
				if ordId == "" || instId == "" {
					continue
				}
				if livePosSyms[instId] {
					continue // 有仓, 挂单可能是有意的
				}
				if _, cerr := e.client.CancelOrder(instId, ordId); cerr == nil {
					cancelled++
				}
			}
			if cancelled > 0 {
				e.addLog(fmt.Sprintf("[启动] 清理残留挂单 %d 个", cancelled))
			}
		} else {
			// [P2-13] 原静默吞错: 残留挂单列表拿不到
			logWarn("engine-core", "[启动] GetPendingLimitOrders失败(残留挂单清理跳过): %v", perr)
		}
		if allAlgos, algErr := e.client.GetAllPendingProtectAlgos(); algErr == nil {
			algoCancelled := 0
			for _, algo := range allAlgos {
				algoId, _ := algo["algoId"].(string)
				instId, _ := algo["instId"].(string)
				if algoId == "" || instId == "" {
					continue
				}
				if livePosSyms[instId] {
					continue // 有仓 → 保护单保留
				}
				e.openedSinceStartMu.Lock()
				opened := e.openedSinceStart[instId]
				e.openedSinceStartMu.Unlock()
				if opened {
					continue
				}
				if cerr := e.client.CancelAlgos(algoId, instId); cerr == nil {
					algoCancelled++
				}
			}
			if algoCancelled > 0 {
				e.addLog(fmt.Sprintf("[启动] 清理残留OCO %d 个", algoCancelled))
			}
		}
		// 有仓无保护单 → 补挂 OCO
		for sym := range livePosSyms {
			if algoSyms[sym] {
				continue
			}
			e.addLog(fmt.Sprintf("[启动] %s 有仓无保护单, 补挂OCO", sym))
		}

		// [2026-08-20 P1修复] 启动对账：扫描本地 Filled&&AlgoID=="" 的仓位，
		// 先查交易所是否已有保护单(有则回填AlgoID)，没有则启动goroutine补挂OCO。
		// 跳过 SyncFromOKX 已启动 goroutine 的仓位(OCOManaging=true)。
		go func() {
			defer func() {
				if r := recover(); r != nil {
					buf := make([]byte, 4096)
					n := runtime.Stack(buf, false)
					logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
				}
			}()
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
				if e.IsStopping() { // [P0-3] 关停竞态: 停机过程中不再补挂新单(下单流水线感知 stop 位)
					logInfo("engine-core", "[启动对账] 已请求关停, 中止补挂OCO")
					return
				}
				e.mu.RLock()
				pos, ok := e.executor.GetPositions()[sym]
				e.mu.RUnlock()
				if !ok {
					continue
				}
				// [2026-10-11 P1 孤儿保护单] 回填前四重校验(方向/张数±25%/触发价带/年代):
				//   校验不过 = 孤儿旧单, 不回填 AlgoID, 走下方补挂(查重链撤旧挂新)。
				if algos, aerr := e.client.GetPendingProtectAlgos(sym); aerr == nil && len(algos) > 0 {
					if id, ok := trade.FirstValidProtectAlgo(algos, pos.Side, pos.Size, pos.EntryPrice, trade.PosOpenTimeFor(pos)); ok {
						e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.AlgoID = id })
						continue
					}
					logWarn("engine-core", "[启动对账] %s 交易所保护单未过四重校验(疑孤儿单), 不回填, 走补挂", sym)
				}
				// 交易所没保护单，启动 goroutine 补挂 OCO
				logInfo("engine-core", "[启动对账] %s 无保护单, 启动补挂OCO goroutine", sym)
				// [2026-10-11 止损原值恢复] 补挂用真实触发价(pos_stops按开仓时刻匹配),
				//   不用重启后记录里的默认2%/3%几何(10-11 TIA假止损-3.82U事故根因)。
				slPx, tpPx := pos.StopLoss, pos.TakeProfit
				if s, t, ok := e.executor.LoadPosStopsAt(sym, pos.FilledAt); ok {
					slPx, tpPx = s, t
					e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.StopLoss, p.TakeProfit = s, t })
					logInfo("engine-core", "[启动对账] %s 止损止盈恢复原值 SL=%.6g TP=%.6g (pos_stops)", sym, s, t)
				}
				if algoID, _ := e.executor.PlaceOCOWithPrice(sym, pos.Side, pos.Size, slPx, tpPx); algoID != "" {
					e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.AlgoID = algoID })
					logInfo("engine-core", "[启动对账] %s 补挂OCO成功 algoId=%s", sym, algoID)
				} else {
					logError("engine-core", "[启动对账] %s 补挂OCO失败, 交看门狗", sym)
					e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.NeedsStopGuard = true })
				}
			}
		}()

		for sym := range livePosSyms {
			if algos, aerr := e.client.GetPendingProtectAlgos(sym); aerr == nil && len(algos) > 0 {
				// [2026-10-11 P1 孤儿保护单] 回填前四重校验; 拿不到本地持仓实据 = 不猜不认领,
				//   由后续启动对账/看门狗走补挂流程(fail-safe: 宁可漏回填触发补挂, 不认孤儿单)。
				pos, pok := e.executor.GetPositions()[sym]
				if !pok {
					logWarn("engine-core", "[启动] %s 拿不到本地持仓实据, 保护单不回填(不猜), 交补挂链", sym)
					continue
				}
				if id, ok := trade.FirstValidProtectAlgo(algos, pos.Side, pos.Size, pos.EntryPrice, trade.PosOpenTimeFor(pos)); ok {
					e.executor.UpdatePositionField(sym, func(p *trade.Position) { p.AlgoID = id })
				} else {
					logWarn("engine-core", "[启动] %s 交易所保护单未过四重校验(疑孤儿单), 不回填", sym)
				}
			}
		}
	}()

	// [加速] 先同步恢复 5m/1H/4H 磁盘缓存, 再启动网络拉取 — 避免预热/刷新抢跑白拉
	e.addLog("[启动诊断] 开始 loadAllCachesFromDisk...")
	e.loadAllCachesFromDisk()
	e.addLog("[启动诊断] loadAllCachesFromDisk 完成, 开始准备灌门数据...")

	// [2026-09-28 P0] 用历史缓存灌 r12 滚动门, 解决 500 样本暖机 3.5 小时问题
	if e.v2Bridge != nil {
		e.mu.RLock()
		c5 := make(map[string][]okx.Candle, len(e.cache5m))
		for s, cs := range e.cache5m {
			c5[s] = cs
		}
		c1 := make(map[string][]okx.Candle, len(e.cache1H))
		for s, cs := range e.cache1H {
			c1[s] = cs
		}
		e.mu.RUnlock()
		e._warmupCacheMu.RLock()
		c4 := make(map[string][]okx.Candle, len(e.warmupCache))
		for s, cs := range e.warmupCache {
			c4[s] = cs
		}
		e._warmupCacheMu.RUnlock()
		e.addLog("[启动诊断] 缓存数据已复制, 启动异步灌门...")
		// [2026-09-28 P0] 异步灌门: 同步会阻塞启动 10+ 分钟(step=5 仍有 60×419 次推理)。
		//   引擎先启动, 门在后台灌, 灌完前多单不出信号(observe 返回 false)。
		go func(c5, c1, c4 map[string][]okx.Candle) {
			defer func() {
				if r := recover(); r != nil {
					buf := make([]byte, 4096)
					n := runtime.Stack(buf, false)
					logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
				}
			}()
			nBoot, nFull := e.v2Bridge.BootstrapGates(c5, c1, c4)
			e.addLog(fmt.Sprintf("[r12门] 历史缓存灌入完成: %d 币种, 其中 %d 个已满 300 样本",
				nBoot, nFull))
		}(c5, c1, c4)
	}

	// [2026-09-26 P0] 4H 优先预热: 4H 只需 ~369 请求(单页/币), 5m 冷启动 ~2095 请求(5页/币)。
	//   旧逻辑 4H/5m/1H 同时抢 publicLimit(8.3 req/s) → 4H 排队尾 9 分钟才就绪。
	//   改为 4H 独占公开限速桶先拉完(~44s), 完成后再放行 5m/1H —— 拉得快的往前排。
	//   预热过程每 40 币增量落盘, 中途杀进程不丢进度。
	e.addLog("[启动诊断] 灌门已异步启动, 开始 4H 预热...")
	e.addLog(fmt.Sprintf("[预热] 4H优先: 开始拉取%d个币种4H K线(独占限速桶, 5m/1H排队等待)...", len(e.symbols)))
	atomic.StoreInt32(&e._warmup4HPending, 1)
	go func() {
		// [2026-09-27 加固] 预热 goroutine 任意 panic 不许带崩进程:
		//   recover 后闸门照常清零放行, 5m/1H 照常启动, 4H 残缺由周期刷新补齐。
		defer func() {
			if r := recover(); r != nil {
				logError("engine-core", "[4H预热PANIC] %v (已兜底, 4H由周期刷新补齐)", r)
			}
		}()
		// 4H 路径(含"缓存已齐"早退)结束后, 放行 5m/1H —— 顺序固定, 与旧并行抢跑彻底分离
		defer func() {
			atomic.StoreInt32(&e._warmup4HPending, 0)
			// [2026-09-27 加固] 放行必须走 CAS(_refreshing5m/1H), 与主循环分钟级刷新互斥。
			//   原裸 go 会与主循环同时触发的刷新并发: 两路 419 帧同挤公开限速桶,
			//   把 4H 刚让出来的桶又塞满, 1H 首刷被推迟(「5m 半天拉完」复现一半)。
			if atomic.CompareAndSwapInt32(&e._refreshing5m, 0, 1) {
				go func() {
					defer func() {
						if r := recover(); r != nil {
							buf := make([]byte, 4096)
							n := runtime.Stack(buf, false)
							logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
						}
					}()
					defer atomic.StoreInt32(&e._refreshing5m, 0)
					e.refreshCacheGeneric("5m", e.cache5m, &e._cache5mMu, &e._cache5mTs)
				}()
			}
			if atomic.CompareAndSwapInt32(&e._refreshing1H, 0, 1) {
				go func() {
					defer func() {
						if r := recover(); r != nil {
							buf := make([]byte, 4096)
							n := runtime.Stack(buf, false)
							logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
						}
					}()
					defer atomic.StoreInt32(&e._refreshing1H, 0)
					e.refreshCacheGeneric("1H", e.cache1H, &e._cache1HMu, &e._cache1HTs)
				}()
			}
			e.addLog("[缓存] 4H预热结束, 5m/1H 后台刷新已启动")
			// [S3 2026-10-01] 每币30d趋势启动灌簿 (限速~4/s, 419币≈2分钟)
			go e.seedCoinTrends()
		}()
		var warmMu sync.Mutex
		warmed := 0
		validSymbols := make([]string, 0)
		e.mu.RLock()
		warmSyms := make([]string, len(e.symbols))
		copy(warmSyms, e.symbols)
		e.mu.RUnlock()
		// [加速] 补缺失或过期的 4H。磁盘缓存「有条数」≠「新鲜」——过期必须网络刷新，
		// 否则用 2 小时前的 4H 特征出信号（ON 假信号根因）。
		var toFetch []string
		for _, s := range warmSyms {
			e._warmupCacheMu.RLock()
			cs, ok := e.warmupCache[s]
			e._warmupCacheMu.RUnlock()
			// [2026-09-25 P0] 同闸门口径: 收盘时刻口径。旧开盘口径会在每个 4H 周期的
			//   后 2 小时把全池判成"过期"→ 触发全池 4H 重拉(420 币×分页) → 挤掉 WS
			//   → 5m 也跟着过期(5m旧=345) → 双重 0 推理。现在只在真脏时才重拉。
			if !ok || barCloseAgeMs(cs, 14400000) > max4HLagMs {
				toFetch = append(toFetch, s)
			}
		}
		if len(toFetch) == 0 {
			e.addLog("[预热] 4H 缓存已齐且新鲜, 跳过网络拉取")
			return
		}
		var wg sync.WaitGroup
		var doneCount int64
		for _, sym := range toFetch {
			wg.Add(1)
			go func(s string) {
				defer func() {
					if r := recover(); r != nil {
						buf := make([]byte, 4096)
						n := runtime.Stack(buf, false)
						logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
					}
				}()
				defer wg.Done()
				e.apiSem4H <- struct{}{}
				defer func() { <-e.apiSem4H }()
				candles4H, err4 := e.client.GetCandles(s, "4H", 300)
				e._warmupCacheMu.Lock()
				if err4 == nil && len(candles4H) > 0 {
					e.warmupCache[s] = candles4H
				}
				e._warmupCacheMu.Unlock()
				warmMu.Lock()
				warmed++
				if err4 == nil && len(candles4H) > 0 {
					validSymbols = append(validSymbols, s)
				}
				warmMu.Unlock()
				// [2026-09-26] 增量落盘: 每完成 40 币持久化一次, 中途杀进程不丢已拉进度
				if n := atomic.AddInt64(&doneCount, 1); n%40 == 0 {
					e.saveCacheToDisk("4H")
				}
			}(sym)
		}
		wg.Wait()
		// 落盘, 下次秒开
		e.saveCacheToDisk("4H")
		if len(validSymbols) < len(toFetch) {
			e.addLog(fmt.Sprintf("[预热] 4H 拉到 %d/%d, 其余%d后台补齐",
				len(validSymbols), len(toFetch), len(toFetch)-len(validSymbols)))
		} else {
			e.addLog(fmt.Sprintf("[预热] 4H 完成: %d个币种", len(validSymbols)))
		}
		_ = warmed
	}()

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
	e.ws.Start(wsSymbols, e.wsOnPrice)

	// 看门狗
	go e.watchdog()

	// 内存监控
	go e.memoryMonitor()

	return nil
}

// Stop 停止引擎
func (e *Engine) Stop() {
	// [2026-10-01 P0-3 关停竞态] 快照必须在 SetStopping 之前: SetStopping 会把
	//   running 置 false, 若先置位再读, 下面 F6 的"仍有持仓"清单会被跳过。
	e.mu.RLock()
	running := e.running
	e.mu.RUnlock()
	// [P0-3] 置全局 stop 位: 让异步开仓流水线/主循环立即感知关停,
	//   不再发起新的扫描与开仓 (e.running 只有主循环看得到, 异步侧看不到)。
	e.SetStopping()
	// [2026-09-17 审计F6] 停止前必须把"仍有持仓"讲清楚: 引擎停止 = 超时出场/评分器/
	//   监控对账全部停止, 持仓只剩交易所侧 OCO 保护。若 OCO 因故缺失(见裸奔看门狗),
	//   仓位即无保护。今日事故(09-17 09:25 用户停机, 5 笔空单仍在 OKX)暴露了
	//   现象: "停机时持仓状态不可见"的问题 —— 此处补一条醒目清单。(running 快照见函数开头)
	if running && e.executor != nil {
		positions := e.executor.GetPositions()
		if len(positions) > 0 {
			logInfo("engine-core", "⚠️⚠️ [停止警告] 引擎停止时仍有 %d 个持仓未平！它们将继续留在交易所，", len(positions))
			for sym, pos := range positions {
				if pos == nil {
					continue
				}
				logInfo("engine-core", "⚠️   %s %s 入=%.6g 杠杆=%dx (依赖交易所侧OCO保护; 引擎不再管理)",
					sym, pos.Side, pos.EntryPrice, pos.Leverage)
			}
			logInfo("engine-core", "⚠️⚠️ 请到 OKX App 逐仓确认: ①是否有残留仓位需手动市价平掉 ②每个仓位是否挂着止盈止损(策略委托)。")
		} else {
			logInfo("engine-core", "[停止] 无持仓, 干净退出")
		}
	}
	e.mu.Lock()
	e.running = false
	e.mu.Unlock()
	// [2026-09-26] 停止前落盘 K 线缓存, 重启免冷启动。
	//   旧逻辑只在刷新完成时落盘, 停机时进行中/已拉未存的进度全丢 → 下次冷启动。
	e.saveCacheToDisk("5m")
	e.saveCacheToDisk("1H")
	e.saveCacheToDisk("4H")
	// [2026-09-27 P0] 落盘 r12 滚动门状态, 重启后继续累计而非清零
	if e.v2Bridge != nil {
		e.v2Bridge.SaveGates()
	}
	e.ws.Stop()
	e.addLog("引擎已停止")
}

// mainLoop 主循环
func (e *Engine) mainLoop() {
	defer func() {
		if r := recover(); r != nil {
			logError("engine-core", "[主循环PANIC] %v，10秒后重启主循环", r)
			time.Sleep(10 * time.Second)
			if e.running {
				go e.mainLoop()
			}
		}
	}()
	// [2026-09-18] 打印生效配置（供回放/实盘对账）
	// [2026-09-25 #16修复] 这行原来缩进在 defer 的 recover 分支里、
	//   还套着 if e.running —— 只有"panic 后重启主循环"才会打印，
	//   正常启动永远看不到生效配置。挪到函数开头，每次主循环启动都打。
	log.Printf("[config] HOLD_SCALE=%s TP_ATR=%s THR_L=%s THR_S=%s TOPN=%s CAP=%s MIN_DEV=%s VETO=%s VOL=%s SHORT_MOM=%s TOB=%s MAX_DEV=%s",
		os.Getenv("HOLD_SCALE"), os.Getenv("TP_ATR"), os.Getenv("SIG_THR_L"), os.Getenv("SIG_THR_S"),
		os.Getenv("TOPN"), os.Getenv("CAP"), os.Getenv("MIN_DEV_ATR"), os.Getenv("VETO_PCT"),
		os.Getenv("VOL_GATE_K"), os.Getenv("SHORT_COIN_MOM"), os.Getenv("TOB"), os.Getenv("MAX_DEV_PCT"))
	cycle := 0
	lastScanSum := time.Now() // [2026-09-13] 扫描摘要的时间基准(按时间触发, 不按轮数)
	// [2026-09-13 P1-1 审计修复] 以下全部改为时间驱动: 实测一轮 2~50 秒漂移,
	//   cycle%N 的实际频率会漂 25 倍(审计 P1-1), 凡是当定时器用的都是隐患。
	last4HRefresh := time.Now()
	last1HRefresh := time.Now()
	last5mRefresh := time.Now()
	lastClean := time.Now()
	lastPosSync := time.Now()
	for {
		atomic.StoreInt64(&e._lastMainLoopBeat, time.Now().Unix())
		e.mu.RLock()
		if !e.running || e.Stopping() { // [P0-3] 全局 stop 位也闸主循环: 关停后不再发起新一轮扫描/开仓
			e.mu.RUnlock()
			return
		}
		e.mu.RUnlock()

		cycle++

		// 扫描信号
		t0 := time.Now()
		atomic.StoreInt32(&e._scanning, 1) // [P0-3] 开仓流水线在途标记, 供 WaitOpenPipeline 收敛等待
		e.scanCycle()
		atomic.StoreInt32(&e._scanning, 0)
		scanMs := time.Since(t0).Milliseconds()
		recordScanMs(scanMs) // [2026-11-18] 收样本, 每5分钟随摘要打一条分布

		// 监控告警检查（同步，轻量操作）
		if e.monitor != nil {
			e.monitor.SyncFromEngine(e)
			alerts := e.monitor.CheckAlerts()
			if len(alerts) > 0 {
				// [2026-09-13 P0-5 审计修复] 异步化: 同步广播遇慢客户端曾可阻塞主循环
				//   (WS写超时已加为双保险); 广播是旁路功能, 不值得让交易主循环等它。
				go e.monitor.BroadcastAlerts(e.frontendWS, alerts)
			}
		}

		// [P2-10 告警埋点] 数据新鲜度/信号频率/单日亏损检查(只打日志, 不触发任何交易动作;
		//   内部自带 60s/hour 级节流与60s DB查询节流, 主循环每轮调用无负担)
		e.checkDataFreshnessAlerts()
		e.checkSignalRateAlert()
		e.checkDailyLossAlert()
		e.checkDailyLossHalt() // [日亏熔断 2026-10-12] 可执行熔断: 触发判定→risk_state落盘→触发log(拦截在risk闸)

		// 插针保护检查（异步，不阻塞主循环，CAS防重入）
		go func() {
			defer func() {
				if r := recover(); r != nil {
					buf := make([]byte, 4096)
					n := runtime.Stack(buf, false)
					logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
				}
			}()
			if !atomic.CompareAndSwapInt32(&e._checkingPin, 0, 1) {
				return // 上一轮还没跑完，跳过
			}
			defer atomic.StoreInt32(&e._checkingPin, 0)
			e.checkPinProtection()
		}()

		// 广播价格到前端WS（异步，不阻塞主循环，CAS防重入）
		go func() {
			defer func() {
				if r := recover(); r != nil {
					buf := make([]byte, 4096)
					n := runtime.Stack(buf, false)
					logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
				}
			}()
			if !atomic.CompareAndSwapInt32(&e._broadcasting, 0, 1) {
				return // 上一轮还没跑完，跳过
			}
			defer atomic.StoreInt32(&e._broadcasting, 0)
			e.broadcastPrices()
		}()
		// L1止损/止盈独立检查（异步，不阻塞主循环，CAS防重入）
		go func() {
			defer func() {
				if r := recover(); r != nil {
					buf := make([]byte, 4096)
					n := runtime.Stack(buf, false)
					logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
				}
			}()
			if !atomic.CompareAndSwapInt32(&e._checkingL1, 0, 1) {
				return // 上一轮还没跑完，跳过
			}
			defer atomic.StoreInt32(&e._checkingL1, 0)
			e.checkL1Stops()
		}()

		// [2026-09-13] 扫描摘要: 每5分钟报一次"模型到底出了什么分"。
		// 没有这条日志时, "没信号"与"主循环卡死/全被拦/ML没调用"无法区分。
		// 注意: 必须按【时间】触发, 不能按轮数 —— 实测一轮约 30~50 秒
		//   (479币扫描 + 逐币 FetchRealtimeData REST), 用 cycle%150 要 75~125 分钟才打一次。
		if time.Since(lastScanSum) >= 5*time.Minute {
			lastScanSum = time.Now()
			_ps := e._scanPriceSkip.Swap(0)
			_4s := e._scan4hSkip.Swap(0)
			// [2026-09-25 #16] 漏斗补齐: 冷却/信号冷却/持仓/出信号 原本只算不报或完全不算;
			//   staleSkip 拆成 5m旧/4h旧 两列, 5m 拉取问题不再被 4H 正常滞后淹没。
			_5st := e._scan5mStale.Swap(0)
			_4st := e._scan4hStale.Swap(0)
			_ev := e._scanEval.Swap(0)
			_cd := e._scanCool.Swap(0)
			_sc := e._scanSigCool.Swap(0)
			_hd := e._scanHold.Swap(0)
			_sg := e._scanSig.Swap(0)
			if _n, _ml, _ms, _hi := signal.TakeScanStats(); _n > 0 {
				_lt, _sth := signal.GetScanThresholds()
				e.addLog(fmt.Sprintf("[扫描摘要] 近5分钟推理%d次: 最大lp=%.4f 最大sp=%.4f (过阈值 %d) 动态thr=%.2f/%.2f[非策略阈值] | 漏斗 评估=%d 出信号=%d 价跳=%d 4h缺=%d 5m旧=%d 4h旧=%d 冷却=%d 信号冷却=%d 持仓=%d",
					_n, _ml, _ms, _hi, _lt, _sth, _ev, _sg, _ps, _4s, _5st, _4st, _cd, _sc, _hd))
			} else {
				e.addLog(fmt.Sprintf("[扫描摘要] 近5分钟 0 次ML推理 | 漏斗 评估=%d 出信号=%d 价跳=%d 4h缺=%d 5m旧=%d 4h旧=%d 冷却=%d 信号冷却=%d 持仓=%d（评估=0 且 价跳/冷却 高=价格或冷却问题; 评估高 出信号=0=模型没出分）",
					_ev, _sg, _ps, _4s, _5st, _4st, _cd, _sc, _hd))
			}
			// [2026-11-18] 同一窗口打一条扫描耗时分布(独立行, 不改上面摘要的格式)
			e.reportScanDur(_ev)
		}

		// [2026-09-13 P1-1] 4H缓存刷新改时间驱动(每10分钟): 4H K线 4h 收一根, 10min 足够
		if time.Since(last4HRefresh) >= 10*time.Minute {
			last4HRefresh = time.Now()
			if atomic.CompareAndSwapInt32(&e._refreshingCache, 0, 1) {
				go func() {
					defer func() {
						if r := recover(); r != nil {
							buf := make([]byte, 4096)
							n := runtime.Stack(buf, false)
							logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
						}
					}()
					defer atomic.StoreInt32(&e._refreshingCache, 0)
					e.refreshWarmupCache()
				}()
			}
		}
		// 1H缓存每轮刷新(41维 f[35..38] 需要1H行情; 1H K线60分钟收一根, 周期足够)
		// 【P0修复】加 CAS 守卫：单轮刷新 427 币需 ~51 秒 >> 24 秒触发间隔，
		// 无守卫时上一轮没跑完新一轮又 spawn，goroutine 净积压 ~46/秒。
		// [2026-09-13 P1-1] cycle%12 -> 时间驱动(1分钟): 实测一轮 2~50 秒,
		//   cycle%12 实际间隔在 24 秒~10 分钟之间漂 25 倍, 不能当定时器用。
		if time.Since(last1HRefresh) >= 1*time.Minute {
			last1HRefresh = time.Now()
			if atomic.CompareAndSwapInt32(&e._refreshing1H, 0, 1) {
				go func() {
					defer func() {
						if r := recover(); r != nil {
							buf := make([]byte, 4096)
							n := runtime.Stack(buf, false)
							logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
						}
					}()
					defer atomic.StoreInt32(&e._refreshing1H, 0)
					e.refreshCacheGeneric("1H", e.cache1H, &e._cache1HMu, &e._cache1HTs)
				}()
			}
			// [G1 2026-10-01] BTC30d 因果趋势簿 (内部30分钟节流, 单请求)。
			// 首轮立即拉: 拉到前多头 fail-closed / 空头 fail-open。
			e.refreshBtcTrend()
			// [10-22 山寨阴跌闸] BTC 6h 涨跌幅簿 (内部1分钟节流, 单请求)
			e.refreshBtc6h()
			// [10-29 extreme_dip_long] BTC 24h 涨跌幅簿 (5分钟节流, 单请求)
			e.refreshBtc24h()
			// [S3 2026-10-01] 每币30d趋势簿轮询 (每分钟2币, 全池≈3.5h一轮)
			e.refreshCoinTrends()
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
		// [2026-09-13 P1-1] cycle%12 -> 时间驱动(1分钟)，理由同上。
		// [2026-11-24 A档] 收盘对齐: 原来只看"满 1 分钟", 与 :00/:05 收盘无关 →
		//   实测到位滞后中位 44s、最坏 274s(相位决定). 现在额外在 5m 边界后 6 秒内强制触发一次
		//   (仅当上次刷新发生在该边界之前, 保证每根 bar 收盘后立刻有人去拉)。
		//   [修正] 主循环一轮 30-50s, "边界后 6 秒内"几乎撞不上; 改判"跨过了一个 5m 边界":
		//   现在所在的 5m 桶 > 上次刷新所在的桶 → 立刻触发(收盘后最晚一个循环周期内必刷)。
		nowTm := time.Now()
		alignedDue := nowTm.Unix()/300 > last5mRefresh.Unix()/300
		if time.Since(last5mRefresh) >= 1*time.Minute || alignedDue {
			last5mRefresh = time.Now()
			if atomic.CompareAndSwapInt32(&e._refreshing5m, 0, 1) {
				go func() {
					defer func() {
						if r := recover(); r != nil {
							buf := make([]byte, 4096)
							n := runtime.Stack(buf, false)
							logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
						}
					}()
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
		// [2026-09-13 P1-1] cycle%30 -> 时间驱动(60秒)。cycle%30 在 2~50 秒的轮耗时下
		//   实际是 1~25 分钟, 与注释承诺的"每60秒"完全不符。
		if time.Since(lastClean) >= 60*time.Second {
			lastClean = time.Now()
			e.executor.CleanExpired()
		}
		// 同步余额 —— [2026-09-13] 与 [监控] 对齐: 每轮一次(异步)。
		// 此前 cycle%12 按"每轮2秒"=24秒, 实测轮耗时 2~50秒漂移 => 频率在 24秒~10分钟 间漂 25 倍。
		// 用户要求余额与持仓监控同频 => 改为每轮, 并加 CAS 防慢轮堆积(与 _checkingL1 同款)。
		if atomic.CompareAndSwapInt32(&e._syncingBalance, 0, 1) {
			go func() {
				defer func() {
					if r := recover(); r != nil {
						buf := make([]byte, 4096)
						n := runtime.Stack(buf, false)
						logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
					}
				}()
				defer atomic.StoreInt32(&e._syncingBalance, 0)
				e.SyncBalance()
			}()
		}
		// 每30秒同步OKX持仓
		// 原2分钟(cycle%60)太慢: 用户手动平仓后引擎最多2分钟才发现并清理幽灵持仓,
		// 期间继续监控已平仓单。改为30秒: 手动平仓后最多30秒引擎即清理, 且
		// 同步类API实际用量仅OKX限额(~20次/2秒)的1-2%, 无爆限流风险。
		// [2026-09-13 P1-1] cycle%15 -> 时间驱动(30秒): cycle%15 假设每轮2秒,
		//   实测轮耗时 2~50 秒 => 实际间隔 30秒~12.5分钟, 手平后清理严重滞后。
		if time.Since(lastPosSync) >= 30*time.Second {
			lastPosSync = time.Now()
			// [2026-09-13 P1-2 审计修复] CAS 防重入: 慢轮(50s)时上一轮 SyncFromOKX 未完成,
			//   盲 go 会并发写持仓(与 726 行余额同步的 _syncingBalance 同款问题)。
			if atomic.CompareAndSwapInt32(&e._syncingPos, 0, 1) {
				go func() {
					defer func() {
						if r := recover(); r != nil {
							buf := make([]byte, 4096)
							n := runtime.Stack(buf, false)
							logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
						}
					}()
					defer atomic.StoreInt32(&e._syncingPos, 0)
					e.executor.SyncFromOKX()
				}()
			}
		}

		// 检查持仓超时（异步，不阻塞主循环）
		// [2026-09-25 3-8] CAS 防堆积：主循环 2 秒一轮，而 CheckPositions 对每个
		//   超时候选都要 GetTickerPrice(网络)。慢轮(实测可达 50s)时盲 go 会让
		//   同一函数的多份副本并发跑 —— 请求量翻倍挤爆限流，反过来又让下一轮更慢。
		if atomic.CompareAndSwapInt32(&e._checkingPosTimeout, 0, 1) {
			go func() {
				defer func() {
					if r := recover(); r != nil {
						buf := make([]byte, 4096)
						n := runtime.Stack(buf, false)
						logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
					}
				}()
				defer atomic.StoreInt32(&e._checkingPosTimeout, 0)
				e.executor.CheckPositions()
			}()
		}

		// OCO裸奔看门狗：成交了但没挂上保护单的仓位强制平掉（异步）
		// [2026-09-25 3-8] 同上：每个嫌疑仓要查一次 GetPendingProtectAlgos。
		//   堆积时 N 份副本同时查同一批币，把本就紧张的私有令牌打满 ——
		//   而看门狗恰恰在限流时最需要查得动（查询失败计数会因此升级强平）。
		if atomic.CompareAndSwapInt32(&e._checkingNaked, 0, 1) {
			go func() {
				defer func() {
					if r := recover(); r != nil {
						buf := make([]byte, 4096)
						n := runtime.Stack(buf, false)
						logError("engine-core", "[PANIC-goroutine] %v\n%s", r, buf[:n])
					}
				}()
				defer atomic.StoreInt32(&e._checkingNaked, 0)
				e.executor.CheckNakedPositions()
			}()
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
