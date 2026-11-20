package engine

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/net/proxy"
)

const (
	wsURL         = "wss://ws.okx.com/ws/v5/public"                  // 实盘公共频道
	wsDemoURL     = "wss://wspap.okx.com/ws/v5/public?brokerId=9999" // 模拟盘公共频道
	batchSize     = 120                                              // 每批最多订阅币种数(422币÷120≈4连接, 比80币/6连接减少代理并发压力; 单连接120币仍远离OKX单连接静默阈值100)
	reconnectBase = 1 * time.Second                                  // 初始重连延迟（从2s降到1s，加速持仓币恢复）
	reconnectMax  = 30 * time.Second                                 // 最大重连延迟（从60s降到30s）
	maxReconnects = 0                                                // 最大重连次数（0=无限）
	// [2026-09-16] 原 100 次硬顶: 代理抖动下约 50 分钟内失败 100 次 → 整批 ~120 币永久断供。
	// 存活>=5 分钟的断线已会重置计数, 但「从未连上」场景仍会撞顶自杀。改为 0=无限退避重连。
	// 健康断线仍靠 5 分钟重置避免退避风暴; 连接失败侧靠 reconnectMax(30s) 封顶延迟。
	pingInterval = 25 * time.Second // ping间隔
	readTimeout  = 30 * time.Second // 读超时
)

// MarketData 实时行情
type MarketData struct {
	PrevPrice   float64
	Symbol      string
	Price       float64
	Open24h     float64
	High24h     float64
	Low24h      float64
	Vol24h      float64
	ChangePct   float64
	Turnover24h float64
	Timestamp   time.Time
}

// WSManager WebSocket管理器
type WSManager struct {
	mu                sync.RWMutex
	priceCache        map[string]*MarketData
	running           bool
	symbols           []string
	proxyURL          string
	restNoProxyWarned bool // [2026-09-12] 无代理导致REST补价未启动的告警只打一次
	wsConns           []*websocket.Conn
	onUpdate          func(symbol string, data *MarketData)
	demo              bool  // true=订阅模拟盘行情（模拟盘价格与实盘可差30%+，必须一致）
	generation        int64 // 代际号：每次Start自增，旧wsLoop发现代际变了就退出，防goroutine泄漏
	lastStartTime     int64 // 最后一次Start的Unix时间戳(atomic用, 暖机期判断)
	restRunning       int32 // REST兜底goroutine唯一标志：0=无实例 1=已运行(atomic保护，防Start密集调用时累积)
	restSeq           int64 // REST实例发号器(atomic): 每次拉起发一个唯一代号
	restOwner         int64 // 当前存活REST实例的代号(atomic): 旧实例靠代号失配自退, 不碰全局标志
	// wsConnsByBatch: batchID -> 当前连接，用于按batch主动重连（过期币过多时）。
	wsConnsBatchMu     sync.Mutex
	wsConnsByBatch     map[int]*websocket.Conn
	lastBatchReconnect map[int]int64 // batchID -> 上次主动重连的unix秒（冷却防抖）
	// [P1-6 Fix] 健康检查重连与主动重连互斥：防止假活检测(15s)与ReconnectStaleBatch(20s)叠加风暴
	healthReconnecting map[int]int64 // batchID -> 健康检查触发重连的时间戳(atomic)
	// [2026-08-29 F-06 Fix] 行情更新异步通道：WS读取goroutine→worker pool解耦，防回调阻塞
	updateCh chan *MarketData
	// workerPool 控制并发worker数量（默认8），通过channel分发行情更新
	workerStopCh chan struct{}
	// [2026-11-20 P0-2] workerStopCh 关闭/重建的互斥与单次关闭标志:
	// 原 select-default-close 非原子, 并发 Stop/Start 双关 panic 崩进程;
	// 直接重建字段还会把旧 worker 遗弃在旧通道上(泄漏)。
	workerMu         sync.Mutex
	workerStopClosed bool
	// [2026-11-20 P1-9] batch 级 WS 真实推送时钟: 仅在 readMessages 收到 tickers 帧时写。
	// priceCache.Timestamp 被 REST 兜底每 3s 无条件重置, 区分不了「WS 在推」与「REST 在补」
	// → WS 真断流/订阅失败(假活)时引擎显示一切正常, 无任何检测手段。本字段是唯一可信
	// WS 推送时钟, 用于真断流告警(只告警不自动重连: 闭市币"无推送"与断流在时钟上不可分,
	// 直接接重连判据会重现 4fcdaf1 压掉的风暴; 安全判据需交叉 REST 成交 ts, 暂缓)。
	wsLastMsgAt   map[int]int64 // batchID → 最近 tickers 帧 unix 秒
	wsLastMsgAtMu sync.RWMutex
}

// NewWSManager 创建WS管理器
func NewWSManager(proxyURL string) *WSManager {
	return &WSManager{
		priceCache:         make(map[string]*MarketData),
		proxyURL:           proxyURL,
		wsConnsByBatch:     make(map[int]*websocket.Conn),
		lastBatchReconnect: make(map[int]int64),
		healthReconnecting: make(map[int]int64),
		// [2026-08-29 F-06 Fix] 行情更新异步通道：缓冲区1024防短时洪峰
		updateCh:     make(chan *MarketData, 1024),
		workerStopCh: make(chan struct{}),
		wsLastMsgAt:  make(map[int]int64), // [P1-9] WS 真实推送时钟
	}
}

// SetDemo 切换模拟盘/实盘行情源。
// 必须和 okx.Client 的 demo 保持一致：模拟盘有独立订单簿，
// 冷门币（YB/CAP等）价格能偏离实盘 30%+，混用会导致信号价和成交价完全对不上。
func (w *WSManager) SetDemo(demo bool) {
	w.mu.Lock()
	changed := w.demo != demo
	w.demo = demo
	running := w.running
	syms := make([]string, len(w.symbols))
	copy(syms, w.symbols)
	cb := w.onUpdate
	w.mu.Unlock()

	if !changed {
		return
	}
	logInfo("ws-manager", "[WS] 行情源切换为 %s", map[bool]string{true: "模拟盘", false: "实盘"}[demo])
	// 清空旧行情缓存：两个市场价格不可混用
	w.mu.Lock()
	w.priceCache = make(map[string]*MarketData)
	w.mu.Unlock()
	// 运行中则重连到新端点
	if running && len(syms) > 0 {
		w.Stop()
		time.Sleep(500 * time.Millisecond) // 等旧 wsLoop goroutine 看到 running=false 后退出
		w.Start(syms, cb)
	}
}

// wsEndpoint 当前应连接的WS地址
func (w *WSManager) wsEndpoint() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.demo {
		return wsDemoURL
	}
	return wsURL
}

// Start 启动WS连接
func (w *WSManager) Start(symbols []string, onUpdate func(string, *MarketData)) {
	// 【P0修复】先停掉旧的WS连接/goroutine，防止重复Start导致旧wsLoop卡在
	// readMessages阻塞读永不退出（conn没被Close），旧pingLoop/healthStop goroutine
	// 永久泄漏。Stop()会关掉所有旧conn→旧readMessages返回error→旧wsLoop退出。
	// 之后generation++让任何残留旧loop下一圈自退，彻底杜绝goroutine累积泄漏。
	w.Stop()

	// 记录启动时间（暖机期判断：freshAllPrices在N秒内跳过兜底，等WS推送数据）
	atomic.StoreInt64(&w.lastStartTime, time.Now().Unix())
	w.mu.Lock()
	w.running = true
	w.symbols = symbols
	w.onUpdate = onUpdate
	w.generation++ // 代际+1，旧wsLoop下一圈自行退出
	gen := w.generation
	w.mu.Unlock()

	// 只保留SWAP合约符号
	var swapSymbols []string
	for _, s := range symbols {
		if strings.Contains(s, "SWAP") {
			swapSymbols = append(swapSymbols, s)
		}
	}
	if len(swapSymbols) == 0 {
		swapSymbols = symbols // fallback
	}
	logInfo("ws-manager", "[WS] 过滤后%d个SWAP合约 (代际%d)", len(swapSymbols), gen)

	// 清空旧行情缓存中不在本次订阅列表里的币种：避免运行时 UpdateSymbols 切换币种后，
	// priceCache 残留旧币种 entry（WS 不再推送它们 → 永远过期 → 价格兜底每轮疯狂补）。
	// 持仓币必然在当前 swapSymbols 里，不会误删。WS 重启后会立即重新推送这些币。
	keep := make(map[string]bool, len(swapSymbols))
	for _, s := range swapSymbols {
		keep[s] = true
		keep[strings.TrimSuffix(s, "-SWAP")] = true
	}
	w.mu.Lock()
	for k := range w.priceCache {
		if !keep[k] {
			delete(w.priceCache, k)
		}
	}
	w.mu.Unlock()

	// 分批启动WS连接
	for i := 0; i < len(swapSymbols); i += batchSize {
		end := i + batchSize
		if end > len(swapSymbols) {
			end = len(swapSymbols)
		}
		batch := swapSymbols[i:end]
		bid := i / batchSize
		go w.wsLoop(batch, bid, gen)
		time.Sleep(reconnectBase) // 连接间隔防限流
	}
	logInfo("ws-manager", "[WS] 启动%d个连接，共%d个币种", (len(symbols)+batchSize-1)/batchSize, len(symbols))
	// 批量tickers REST刷新: 每3秒拉全市场SWAP实时价写priceCache
	// 绕开WS单IP推流上限(423币订阅100%冻价), REST批量一次返回438币无冻价
	// 【2026-08-13 v1.34.50 修复】传 gen 代际号: 切盘(SetDemo→Stop→Start)时旧 goroutine
	// 睡醒看见 running==true 会永不退出→新旧两个 REST 轮询叠加泄漏(每次切盘+1)。
	// 【2026-08-15 根治】REST 兜底独立拉起，不再依赖 Start() 的代际守卫生命周期。
	// 原 refreshTickersREST(gen) 由 Start() 内部 go 拉起，但 Start() 被密集调用多次
	// (模拟盘→实盘切换+前端update-symbols) 导致代际 1→6 反复 Stop/Start，旧 REST 看到
	// running=false 自退、新 REST 拉起。竞态下最终代际的 REST 可能未真正存活 → 全市场冻价 → 0 信号。
	// 全局唯一 REST 兜底 goroutine：用原子标志保证只跑一个，避免 Start() 密集调用时累积。
	// 旧 goroutine 在 Stop() 设 running=false 后会因循环守卫退出，这里仅在无实例时新起。
	if atomic.CompareAndSwapInt32(&w.restRunning, 0, 1) {
		w.goRefreshTickersREST()
	}
	// [2026-08-29 F-06 Fix] 启动行情更新worker pool：从updateCh消费并调用onUpdate
	// 解耦WS读取goroutine和行情处理逻辑，防止回调阻塞导致WS读取延迟
	w.startUpdateWorkers(8)
}

// startUpdateWorkers 启动N个worker goroutine消费updateCh中的行情更新
// 每个worker独立调用onUpdate处理分配到的行情数据
func (w *WSManager) startUpdateWorkers(n int) {
	// [2026-11-20 P0-2] 旧实现两处缺陷: ①208-211 空 select 是死代码(什么都不做),
	// 旧 worker 从未被停, 直接重建字段会把它们永久遗弃在旧通道上(泄漏, 且 Stop 后
	// 仍在消费 updateCh 调 onUpdate); ②无锁读写 workerStopCh, 与 Stop() 并发可双关 panic。
	// 现: workerMu 内先关旧通道(旧 worker 退出)再建新通道, worker 持启动时快照通道。
	w.workerMu.Lock()
	if w.workerStopCh != nil && !w.workerStopClosed {
		close(w.workerStopCh)
	}
	stopCh := make(chan struct{})
	w.workerStopCh = stopCh
	w.workerStopClosed = false
	w.workerMu.Unlock()
	w.mu.RLock()
	onUpd := w.onUpdate // 快照回调, worker 不再裸读字段(与 Start 的写解耦)
	w.mu.RUnlock()
	for i := 0; i < n; i++ {
		go func(id int) {
			for {
				select {
				case <-stopCh: // 启动时快照的通道, 与字段重建解耦
					return
				case md := <-w.updateCh:
					if md == nil {
						continue
					}
					if onUpd != nil {
						onUpd(md.Symbol, md)
					}
				}
			}
		}(i)
	}
}

// goRefreshTickersREST 独立拉起批量 REST 兜底（不受 WS 代际切换影响）
func (w *WSManager) goRefreshTickersREST() {
	// [P2 CAS竞态修复] 每个实例发一个唯一代号并登记为 owner。实例退出判定只认
	// 「代号还是不是我的」+ running, 绝不自己 Store(0) 清全局标志 —— 标志的
	// 置位(CAS in Start)/复位(Stop) 成对管理, 堵死「旧实例退出清标志把新实例清掉」
	// 与「Start 撞上旧实例未退 → CAS 失败不拉新 → 全局 0 实例」两个竞态窗口。
	token := atomic.AddInt64(&w.restSeq, 1)
	atomic.StoreInt64(&w.restOwner, token)
	go w.refreshTickersREST(token)
}

// Stop 停止WS
func (w *WSManager) Stop() {
	w.mu.Lock()
	w.running = false
	for _, conn := range w.wsConns {
		conn.Close()
	}
	w.wsConns = nil
	w.mu.Unlock()
	// [P2 CAS竞态修复] 顺序关键: 先置 running=false(上面), 再复位 restRunning=0。
	// 原实现只靠 refreshTickersREST 退出时 Store(0): Stop→Start 窗口里 Start 的 CAS(0→1)
	// 撞上「旧实例还没退出(标志仍为1)」→ CAS 失败不拉新 → 旧实例随即退出并清标志 →
	// 全局 0 个 REST 实例且永远没人再拉起 → 全市场冻价。
	// 现在 Stop 保证任何后续 Start 必能 CAS 成功拉起新实例; 旧实例靠实例代号失配自退,
	// 不会与新实例长期并存(见 goRefreshTickersREST/restAlive)。
	atomic.StoreInt32(&w.restRunning, 0)
	// [2026-08-29 F-06 Fix] 停止行情更新worker pool
	// [2026-11-20 P0-2] 原 select-default-close 非原子: 两个并发 Stop()/Stop+Start
	// 同时过 default 分支 → close of closed channel panic 崩进程。改 workerMu+标志单次关闭。
	w.workerMu.Lock()
	if w.workerStopCh != nil && !w.workerStopClosed {
		close(w.workerStopCh)
		w.workerStopClosed = true
	}
	w.workerMu.Unlock()
}

// GetPrice 获取最新价格
func (w *WSManager) GetPrice(symbol string) *MarketData {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.priceCache[symbol]
}

// RemovePrice 删除某个币的缓存 entry（幽灵持仓清理/不再扫描时调用，避免孤儿 entry
// 永远不被WS更新 → 持续触发价格兜底刷屏）。
func (w *WSManager) RemovePrice(symbol string) {
	if symbol == "" {
		return
	}
	w.mu.Lock()
	delete(w.priceCache, symbol)
	delete(w.priceCache, strings.TrimSuffix(symbol, "-SWAP"))
	w.mu.Unlock()
}

// UpdatePrice 回写价格（REST兜底刷新时调用）。更新缓存并记录当前时间戳，
// 使 stale 检测（time.Since(Timestamp) > maxAge）能够复位，避免兜底后立刻再次触发。
func (w *WSManager) UpdatePrice(symbol string, price float64) {
	if price <= 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	baseSym := strings.TrimSuffix(symbol, "-SWAP")
	md := &MarketData{
		Symbol:    symbol,
		Price:     price,
		Timestamp: time.Now(),
	}
	if old, ok := w.priceCache[symbol]; ok {
		md.PrevPrice = old.Price
		md.Open24h = old.Open24h
		md.High24h = old.High24h
		md.Low24h = old.Low24h
		md.Vol24h = old.Vol24h
		md.ChangePct = old.ChangePct
		md.Turnover24h = old.Turnover24h
	}
	w.priceCache[symbol] = md
	w.priceCache[baseSym] = md
}

// GetPreviousPrice 获取上次价格（用于插针检测）
func (w *WSManager) GetPreviousPrice(symbol string) float64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if md, ok := w.priceCache[symbol]; ok {
		return md.PrevPrice
	}
	return 0
}

// GetConnectionCount 获取WS连接数
func (w *WSManager) GetConnectionCount() int {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return len(w.wsConns)
}

// GetCachedSymbolCount 获取缓存的币种数
func (w *WSManager) GetCachedSymbolCount() int {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return len(w.priceCache)
}

// GetAllPrices 获取所有价格
func (w *WSManager) GetAllPrices() map[string]*MarketData {
	w.mu.RLock()
	defer w.mu.RUnlock()
	result := make(map[string]*MarketData, len(w.priceCache))
	for k, v := range w.priceCache {
		result[k] = v
	}
	return result
}

// wsLoop WS连接循环（指数退避+最大重试+ping/pong）
// gen: 启动时的代际号。Start()被再次调用（切模式/换币种）时代际会+1，
// 旧loop发现代际过期就退出，否则会和新loop一起无限重连（goroutine泄漏）。
func (w *WSManager) wsLoop(symbols []string, batchID int, gen int64) {
	reconnectCount := 0
	for {
		w.mu.RLock()
		stale := !w.running || w.generation != gen
		w.mu.RUnlock()
		if stale {
			return
		}

		// 检查最大重连次数
		if maxReconnects > 0 && reconnectCount >= maxReconnects {
			logInfo("ws-manager", "[WS-%d] 达到最大重连次数%d，停止", batchID, maxReconnects)
			return
		}

		conn, err := w.connect(symbols, batchID)
		if err != nil { // [非关键] degrade
			// 指数退避: 2s, 4s, 8s, 16s, 32s, 60s, 60s...
			delay := reconnectBase * time.Duration(1<<uint(min(reconnectCount, 5)))
			if delay > reconnectMax {
				delay = reconnectMax
			}
			logError("ws-manager", "[WS-%d] 连接失败: %v, %v后重连 (第%d次)", batchID, err, delay, reconnectCount+1)
			time.Sleep(delay)
			reconnectCount++
			continue
		}

		// [2026-09-16 修复] 记录连接建立时间, 供断开时判断是否重置重连计数
		// (原注释承诺"存活>5分钟才重置"但代码从未实现 -> 累计100次后整批~120币永久断供)
		connStart := time.Now()

		// [2026-11-20 P1-8] connect() 可阻塞 10s+(握手+订阅写), 返回后代际可能已被
		// Stop→Start(engine_api.UpdateSymbols 零间隔)翻新: 不复核直接注册会把旧代际 conn
		// 覆盖进 wsConnsByBatch[batchID] → 同批双推价/ReconnectStaleBatch 关错连接。
		w.mu.RLock()
		staleConn := !w.running || w.generation != gen
		w.mu.RUnlock()
		if staleConn {
			conn.Close()
			return
		}

		w.mu.Lock()
		// 追加新连接，清理已关闭的旧连接
		var alive []*websocket.Conn
		for _, c := range w.wsConns {
			if c != conn {
				alive = append(alive, c)
			}
		}
		alive = append(alive, conn)
		w.wsConns = alive
		// 记录 batchID -> 当前连接，供过期币主动重连定位
		w.wsConnsBatchMu.Lock()
		w.wsConnsByBatch[batchID] = conn
		w.wsConnsBatchMu.Unlock()
		w.mu.Unlock()

		// 启动ping保活（done channel控制生命周期）
		done := make(chan struct{})
		// [2026-11-20 P0-2] done 的两个关闭者(wsLoop/pingLoop defer)原用 select-default-close,
		// 并发双关 panic 崩进程 → 收敛到 sync.Once 单次关闭, 两者共用 closeDone。
		var doneOnce sync.Once
		closeDone := func() { doneOnce.Do(func() { close(done) }) }
		go w.pingLoop(conn, batchID, done, closeDone)

		// 连接级健康检查：OKX有时TCP不断(pong正常回)但停止推ticker行情
		// → readTimeout(基于任何WS帧)检测不到"假活"，被迫用REST兜底打爆限流。
		// 旧逻辑只看整批最后一次ticker时间(lastTicker[batchID])，会被"1个币在推
		// 掩盖其余79个静默"完美绕过(全日志假活检测0次触发)。改为per-symbol检测：
		// 遍历本batch订阅币种，统计"N秒未收到ticker"的静默币占比，≥50%即判定整批假活，
		// 强制close触发wsLoop重连(重新订阅)，自愈假活连接。
		// 暖机期(warmupSecs内)跳过：新连接订阅后OKX需要几秒才推首批ticker，
		// 此时静默占比高但非假活，避免误杀刚建立的连接。
		healthStop := make(chan struct{})
		go func() {
			t := time.NewTicker(15 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-healthStop:
					return
				case <-t.C:
					// 暖机期跳过：连接建立后N秒内不判假活
					if time.Now().Unix()-atomic.LoadInt64(&w.lastStartTime) < warmupSecs {
						continue
					}
					// [2026-11-20 P1-9] 真断流告警(batch 级 WS 推送时钟): 连接"存活"但
					// tickers 帧静默超 10 分钟 = 订阅失败/假活/断流 —— 此前无任何检测手段
					// (priceCache.Timestamp 被 REST 兜底每 3s 重置, 全部旧判据恒不成立)。
					// 只告警不自动重连: 闭市/周末全市场无成交时同样无帧, 与故障在时钟上不可分,
					// 自动重连会重现 4fcdaf1 压掉的风暴。从未收到帧的用 connStart 兜底锚点。
					w.wsLastMsgAtMu.RLock()
					lastMsg := w.wsLastMsgAt[batchID]
					w.wsLastMsgAtMu.RUnlock()
					anchor := lastMsg
					if anchor == 0 {
						anchor = connStart.Unix()
					}
					if time.Since(time.Unix(anchor, 0)) > 10*time.Minute {
						logWarnThrottled(fmt.Sprintf("ws-stall-%d", batchID), 10*time.Minute,
							"ws-manager", "[WS-%d] 真断流告警: 连接存活但 tickers 帧已静默 %.0f 分钟(订阅失败/假活可能; 闭市时段可忽略)", batchID, time.Since(time.Unix(anchor, 0)).Minutes())
					}
					// 统计本batch订阅币种的价格冻结占比，≥50%即判假活/冻结合连
					ratio, frozen, total := w.silentRatio(symbols)
					if ratio >= 0.5 {
						// 模拟盘: 端点推流本身常"冻价"(WS价≈REST价), B会持续假阳性。
						// 强制重连只是换个连接订阅同一冻价端点→重连后还是冻→死循环风暴。
						// 所以模拟盘只告警不重连, 靠A方案的REST兜底慢慢补(稳定不风暴)。
						// 实盘(demo=false): WS真冻时REST能取到不同真价, 兜底写回刷新
						// Timestamp, B与A协同; 若整批仍冻(连接假活)则强制重连自愈。
						if w.demo {
							logInfo("ws-manager", "[WS-%d] 模拟盘冻结告警: 冻结币%d/%d(%.0f%%) 不重连(靠REST兜底)", batchID, frozen, total, ratio*100)
							continue
						}
						logInfo("ws-manager", "[WS-%d] 假活检测: 冻结币%d/%d(%.0f%%)价格90s内无变化，强制重连", batchID, frozen, total, ratio*100)
						// [P1-6 Fix] 记录健康检查触发重连的时间戳，与主动重连互斥
						w.wsConnsBatchMu.Lock()
						w.healthReconnecting[batchID] = time.Now().Unix()
						w.wsConnsBatchMu.Unlock()
						conn.Close() // 触发readMessages返回→wsLoop重连
						return
					}
				}
			}
		}()

		w.readMessages(conn, batchID)

		// readMessages返回=连接断开，通知pingLoop退出
		closeDone() // [P0-2] sync.Once 单次关闭, 防与 pingLoop defer 并发双关 panic
		select {
		case <-healthStop:
		default:
			close(healthStop)
		}
		conn.Close()
		// 连接断开后立即清理死连接
		w.mu.Lock()
		var alive2 []*websocket.Conn
		for _, c := range w.wsConns {
			if c != conn {
				alive2 = append(alive2, c)
			}
		}
		w.wsConns = alive2
		w.mu.Unlock()
		// [2026-09-16 修复] P1-16: 连接存活>=5分钟的断线属"健康断线"(重启/网络切换),
		// 重置重连计数。原注释承诺了重置但代码从未实现 -> 累计100次后整批~120币永久断供。
		if time.Since(connStart) >= 5*time.Minute {
			reconnectCount = 0
			logInfo("ws-manager", "[WS-%d] 连接存活%.0f分钟后断开(健康断线), 重连计数已重置", batchID, time.Since(connStart).Minutes())
		}
		logInfo("ws-manager", "[WS-%d] 连接断开，%v后重连", batchID, reconnectBase)
		time.Sleep(reconnectBase)
	}
}

// pingLoop 定期发送ping保持连接
// [2026-11-20 P0-2] closeDone 由 wsLoop 传入(sync.Once 单次关闭): 原 defer 里的
// select-default-close 与 wsLoop 的同款写法在断网瞬间(ReadMessage 报错 + WriteMessage
// 报错同时发生)双 close panic 崩进程。
func (w *WSManager) pingLoop(conn *websocket.Conn, batchID int, done chan struct{}, closeDone func()) {
	defer closeDone()
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			w.mu.RLock()
			if !w.running {
				w.mu.RUnlock()
				return
			}
			w.mu.RUnlock()
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil { // [非关键] degrade
				// [P2-13] 原静默 return: ping 写失败=连接已坏, 留痕方便对齐断线时间线
				logWarn("ws-manager", "[WS-%d] ping发送失败, 退出保活: %v", batchID, err)
				return
			}
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// connect 建立WS连接并订阅
func (w *WSManager) connect(symbols []string, batchID int) (*websocket.Conn, error) {
	// TLS 强制 1.2：OKX 模拟盘端点 wspap.okx.com 前面的 WAF 会对 Go 默认的
	// TLS1.3 握手指纹直接返回 403（实测 TLS1.3 0/5 成功，TLS1.2 5/5 成功）。
	// 实盘端点两种都通，所以统一降到 1.2，代价为零。
	dialer := &websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		TLSClientConfig:  &tls.Config{MaxVersion: tls.VersionTLS12},
	}
	if w.proxyURL != "" {
		proxyURL, err := url.Parse(w.proxyURL)
		if err == nil {
			switch proxyURL.Scheme {
			case "socks5", "socks5h":
				// SOCKS5 原生支持长连接，比 HTTP 代理更适合 WS 推流（避免 HTTP 代理掐长连接导致推流静默）
				socksDialer, derr := proxy.SOCKS5("tcp", proxyURL.Host, nil, proxy.Direct)
				if derr == nil {
					dialer.NetDial = socksDialer.Dial
				} else {
					logError("ws-manager", "[WS] SOCKS5代理初始化失败(%v)，降级为直连", derr)
				}
			default:
				// http/https 代理（现状）：用标准库 http.ProxyURL
				dialer.Proxy = http.ProxyURL(proxyURL)
			}
		}
	}

	conn, _, err := dialer.Dial(w.wsEndpoint(), nil)
	if err != nil { // [非关键] degrade
		return nil, err
	}

	// 订阅tickers: 逐币订阅(批量频道{"channel":"tickers"}在实盘Key+代理下推流为0, 已实测验证失败)
	for i := 0; i < len(symbols); i += 20 {
		end := i + 20
		if end > len(symbols) {
			end = len(symbols)
		}
		subBatch := symbols[i:end]
		args := make([]map[string]string, 0, len(subBatch))
		for _, sym := range subBatch {
			args = append(args, map[string]string{
				"channel": "tickers",
				"instId":  sym,
			})
		}
		msg, _ := json.Marshal(map[string]interface{}{
			"op":   "subscribe",
			"args": args,
		})
		if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil { // [非关键] degrade
			conn.Close()
			return nil, err
		}
		if end < len(symbols) {
			time.Sleep(200 * time.Millisecond)
		}
	}

	logInfo("ws-manager", "[WS-%d] 连接成功，订阅%d个币种", batchID, len(symbols))
	return conn, nil
}

// BatchSize 返回每批订阅币数（供engine按batch聚合过期币触发重连）
func (w *WSManager) BatchSize() int { return batchSize }

// silentRatio 统计某batch订阅币种中"价格缓存过期"的冻结币占比。
// 冻结基准直接读 priceCache[s].Timestamp —— 它是唯一权威"价格新鲜度"：
// WS ticker 到达(line 634)和 REST 兜底(line 217)都会刷新它。
// 旧实现用独立 lastTickerSym 时钟，但 REST 兜底不更新它 → 模拟盘WS推冻价时
// B永远判冻→强制重连→重连还是冻价→风暴死循环(见2026-08-07日志)。
// 现在直接复用 priceCache：REST 兜底成功刷新了 Timestamp，B就认为"已恢复"不重连；
// 实盘若某连接真假活(推冻价且REST也取不到真价)，Timestamp停滞>priceStaleMax→精准触发。
// 阈值与 engine.priceMoved 一致用 priceStaleMax(90s)。返回[占比, 冻结数, 总数]。
// 无订阅币时返回(0,0,0)由调用方跳过。
func (w *WSManager) silentRatio(symbols []string) (float64, int, int) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	total := len(symbols)
	if total == 0 {
		return 0, 0, 0
	}
	frozen := 0
	now := time.Now()
	for _, s := range symbols {
		md, ok := w.priceCache[s]
		if !ok || md == nil || md.Price <= 0 || now.Sub(md.Timestamp) > priceStaleMax {
			frozen++
		}
	}
	return float64(frozen) / float64(total), frozen, total
}

// ReconnectStaleBatch 主动重连过期币集中的批次。
// 过期币不是"连接假活"(那由30s健康检查处理)，而是"该batch大面积过期——
// 比如OKX某连接从断到重连期间推送空窗、或重连后部分币没收到首次ticker"。
// WS重连+重新订阅几秒即可让整批80币恢复，远比REST每60秒补20个币快且不占限额。
// expiredBatches: 一批里过期币数量≥threshold的batchID集合。
// heldBatches: 含持仓币的batchID集合——持仓币单独过期(即使<threshold)也强制重连(实时性优先)。
// 返回真正触发重连的batch数。
// [2026-11-20] 10s → 300s：重连判据是"价格90秒不变"，而 REST 每3秒全市场刷新会把
// priceCache.Timestamp 重置为 time.Now()（ws_manager.go:905），所以「Timestamp过期」分支永不成立，
// 实际在触发的只剩「低流动性币90秒无成交」——那不是故障，是市场没交易（414币里233个美股代币占多数）。
// 实测 8322 次/天（≈每10秒一次，4条连接合计）；300s 后约 1150 次/天，推送丢失窗口从 27s一次降到 5min一次。
// ⚠ 本次只降频、不改判据语义。根治要靠独立的 wsLastMsgAt(WS真实推送时间)，须先测量分布再切。
const batchReconnectCooldown = 300
// [2026-11-20 P2-WS-06] 死常量 batchReconnectCooldownHeld(=5) 已删除: v1.34.25 移除
// heldBatches 强制重连后全项目零使用点; 702 行"30秒"注释与实际 300 秒差 10 倍, 一并修正。
func (w *WSManager) ReconnectStaleBatch(expiredBatches map[int]int, threshold int, heldBatches map[int]bool) int {
	if len(expiredBatches) == 0 && len(heldBatches) == 0 {
		return 0
	}
	now := time.Now().Unix()
	reconnected := 0
	// 合并：持仓batch(强制) + 过期数≥threshold的batch
	trigger := make(map[int]bool)
	for bid, cnt := range expiredBatches {
		if cnt >= threshold {
			trigger[bid] = true
		}
	}
	// 【v1.34.25修复】移除heldBatches强制重连:
	// v1.34.24已让持仓币盈亏/平仓走REST实时价(不依赖WS), 持仓币的WS ticker静默
	// 不再影响显示与平仓。保留"持仓币强制重连"会导致NOW等冻结币每5秒重连→
	// 重连后ticker仍卡→下一轮又重连→死循环(日志每秒断重连)。
	// 只保留"batch大面积过期(>=threshold)才重连"的正常逻辑。
	for bid := range trigger {
		// 冷却防抖：同batch batchReconnectCooldown(300s)内不重复主动重连(防抖)
		cooldown := int64(batchReconnectCooldown)
		w.wsConnsBatchMu.Lock()
		last := w.lastBatchReconnect[bid]
		// [P1-6 Fix] 健康检查已在30s内重连过该batch，跳过避免叠加风暴
		if hc := w.healthReconnecting[bid]; hc > 0 && now-hc < 30 {
			w.wsConnsBatchMu.Unlock()
			continue
		}
		w.wsConnsBatchMu.Unlock()
		if now-last < cooldown {
			continue
		}
		w.wsConnsBatchMu.Lock()
		conn, ok := w.wsConnsByBatch[bid]
		w.wsConnsBatchMu.Unlock()
		if !ok || conn == nil {
			continue // 该batch当前无活连接（正在重连中），交给健康检查/重连逻辑
		}
		w.wsConnsBatchMu.Lock()
		w.lastBatchReconnect[bid] = now
		w.healthReconnecting[bid] = now // [P1-6 Fix] 主动重连也标记，双向互斥
		w.wsConnsBatchMu.Unlock()
		// [10-24 日志治理] 主动重连是正常机制(每6分钟刷新订阅), WARN 会淹没真问题 -> INFO
		logInfo("ws-manager", "[WS-%d] 主动重连恢复推送(持仓币优先/过期集中)", bid)
		conn.Close() // 触发readMessages返回 → wsLoop下一轮重连(重新订阅整批)
		reconnected++
	}
	return reconnected
}

// readMessages 读取WS消息
func (w *WSManager) readMessages(conn *websocket.Conn, batchID int) {
	for {
		w.mu.RLock()
		if !w.running {
			w.mu.RUnlock()
			return
		}
		w.mu.RUnlock()

		conn.SetReadDeadline(time.Now().Add(readTimeout))
		_, message, err := conn.ReadMessage()
		if err != nil { // [非关键] degrade
			// [P2-13] 原静默 return: 补断开原因上下文(batch/错误值)
			// [10-24 日志治理] 主动 Close() 产生的 "use of closed network connection" 是预期结果 -> DEBUG
			if strings.Contains(err.Error(), "use of closed network connection") {
				logDebug("ws-manager", "[WS-%d] 读中断开(主动关闭): %v", batchID, err)
			} else {
				logWarn("ws-manager", "[WS-%d] 读中断开: %v", batchID, err)
			}
			return // 连接断开
		}

		// 解析消息
		var msg struct {
			Arg struct {
				Channel string `json:"channel"`
				InstID  string `json:"instId"`
			} `json:"arg"`
			Data []json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(message, &msg); err != nil { // [非关键] degrade
			// [P2-13] 原静默 continue: 非预期帧/解析失败要留痕(30s节流)
			logWarnThrottled("err-ws-msg-unmarshal", 30*time.Second, "ws-manager",
				"[WS-%d] 消息解析失败: %v (帧前80字节=%.80s)", batchID, err, message)
			continue
		}

		if msg.Arg.Channel != "tickers" || len(msg.Data) == 0 {
			continue
		}
		// [2026-11-20 P1-9] WS 真实推送时钟(唯一可信的 WS 存活判据来源)
		w.wsLastMsgAtMu.Lock()
		w.wsLastMsgAt[batchID] = time.Now().Unix()
		w.wsLastMsgAtMu.Unlock()

		// 解析ticker数据
		for _, raw := range msg.Data {
			var ticker struct {
				InstID    string `json:"instId"`
				Last      string `json:"last"`
				Open24h   string `json:"open24h"`
				High24h   string `json:"high24h"`
				Low24h    string `json:"low24h"`
				Vol24h    string `json:"vol24h"`
				VolCcy24h string `json:"volCcy24h"`
				Ts        string `json:"ts"`
			}
			if err := json.Unmarshal(raw, &ticker); err != nil { // [非关键] degrade
				// [P2-13] 原静默 continue: ticker 帧解析失败要留痕(30s节流)
				logWarnThrottled("err-ws-ticker-unmarshal", 30*time.Second, "ws-manager",
					"[WS-%d] ticker解析失败: %v (instId=%.20s)", batchID, err, ticker.InstID)
				continue
			}

			price := parseFloat(ticker.Last)
			if price <= 0 {
				continue
			}

			ts := parseInt64(ticker.Ts)
			open24h := parseFloat(ticker.Open24h)
			changePct := 0.0
			if open24h > 0 {
				changePct = (price - open24h) / open24h * 100
			}
			baseSym := strings.TrimSuffix(ticker.InstID, "-SWAP")
			// 更新缓存（加锁，防止并发读写panic）
			w.mu.Lock()
			var prevPrice float64
			if old, ok := w.priceCache[ticker.InstID]; ok {
				prevPrice = old.Price
			}
			md := &MarketData{
				Symbol:      ticker.InstID,
				Price:       price,
				Open24h:     open24h,
				High24h:     parseFloat(ticker.High24h),
				Low24h:      parseFloat(ticker.Low24h),
				Vol24h:      parseFloat(ticker.Vol24h),
				ChangePct:   changePct,
				Turnover24h: parseFloat(ticker.VolCcy24h),
				Timestamp:   time.UnixMilli(ts),
				PrevPrice:   prevPrice,
			}
			w.priceCache[ticker.InstID] = md
			w.priceCache[baseSym] = md
			w.mu.Unlock()

			// 回调（异步，不阻塞WS读取）
			if w.onUpdate != nil {
				// [2026-08-29 F-06 Fix] 通过channel + worker pool限流，避免goroutine爆炸
				select {
				case w.updateCh <- md:
					// 成功入队
				default:
					// channel满时丢弃，避免阻塞WS读取
					// [P2-13] 原静默丢弃: 丢更新=回调路径积压, 必须留痕(30s节流)
					logWarnThrottled("err-ws-updatech-full", 30*time.Second, "ws-manager",
						"[WS-%d] 行情更新队列满, 丢弃 %s 更新(回调积压)", batchID, ticker.InstID)
				}
			}
		}
	}
}

func parseFloat(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func parseInt64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// refreshTickersREST 定时拉OKX全市场SWAP实时价, 批量写priceCache
// 解决WS单IP推流上限导致423币订阅大面积冻价(100%冻结)的问题
// REST批量接口(market/tickers?instType=SWAP)一次返回438合约, 无WS冻价限制
// token: 本实例代号(goRefreshTickersREST 发号), 循环守卫只认自己的代号 —— 代号失配
// 说明 Stop→Start 已由新实例接管, 本实例自退且【不动】restRunning 标志(见 restAlive)。
func (w *WSManager) refreshTickersREST(token int64) {
	// [修复] 无代理也启动 REST 补价: market/tickers 是公开接口, 直连可用。
	// 原实现无代理直接 return, 导致 WS 假活时无兜底 -> 全市场冻价 -> 0 信号。
	client := &http.Client{Timeout: 10 * time.Second}
	if w.proxyURL != "" {
		if pu, err := url.Parse(w.proxyURL); err == nil {
			transport := &http.Transport{
				Proxy:               http.ProxyURL(pu),
				ForceAttemptHTTP2:   false,
				TLSClientConfig:     &tls.Config{NextProtos: []string{"http/1.1"}},
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 50,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
			}
			client.Transport = transport
		}
	} else if !w.restNoProxyWarned {
		w.restNoProxyWarned = true
		logInfo("ws-manager", "[WS] 无代理, REST补价走直连 (公开行情接口无需认证)")
	}
	const tickerURL = "https://www.okx.com/api/v5/market/tickers?instType=SWAP"
	// 【2026-08-15 修复】symSet 不再启动时一次性快照，改为每轮实时从 w.symbols 取。
	// 否则 Start() 密集调用时旧 goroutine 会带着 123 币的旧快照永久跑，导致 REST 只覆盖子集。
	// 用 RLock 读，与 UpdateSymbols 的 Lock 互斥，无数据竞争。
	var symSet map[string]bool
	buildSymSet := func() {
		w.mu.RLock()
		defer w.mu.RUnlock()
		s := make(map[string]bool, len(w.symbols))
		for _, sym := range w.symbols {
			s[sym] = true
		}
		symSet = s
	}
	buildSymSet()
	// 诊断：仅 REST 失败时打印错误（成功不刷屏）。正常每轮静默刷新全市场价。
	failCnt := 0
	round := 0
	// [P2 CAS竞态修复] 循环守卫改用实例代号归属判定(见 restAlive), 不再读 gen/自行清标志。
	for w.restAlive(token) {
		// 每轮刷新符号集，确保前端改符号池后 REST 自动覆盖最新全集
		buildSymSet()
		round++
		req, _ := http.NewRequest("GET", tickerURL, nil)
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64)")
		resp, err := client.Do(req)
		if err != nil { // [非关键] degrade
			failCnt++
			// 静默刷屏控制：连续失败才打印，避免每3秒一条噪音
			if failCnt%5 == 0 {
				logError("ws-manager", "[REST兜底] 第%d轮失败(累计失败%d): %v", round, failCnt, err)
			}
			if transport, ok := client.Transport.(*http.Transport); ok {
				transport.CloseIdleConnections()
			}
			time.Sleep(3 * time.Second)
			continue
		}
		func() {
			defer resp.Body.Close()
			body, readErr := io.ReadAll(resp.Body)
			if readErr != nil { // [P2-13] 原静默吞错(`body, _ :=`)
				logWarnThrottled("err-rest-tickers-read", 30*time.Second, "ws-manager",
					"[REST兜底] 响应体读取失败(第%d轮): %v", round, readErr)
				time.Sleep(3 * time.Second) // 与原解析失败分支同节奏, 不改轮询频率
				return
			}
			var jr struct {
				Code string `json:"code"`
				Data []struct {
					InstID   string `json:"instId"`
					Last     string `json:"last"`
					Open24h  string `json:"open24h"`
					High24h  string `json:"high24h"`
					Low24h   string `json:"low24h"`
					Vol24h   string `json:"vol24h"`
					VolCcy   string `json:"volCcy24h"`
					LastTime string `json:"ts"`
				} `json:"data"`
			}
			if uerr := json.Unmarshal(body, &jr); uerr != nil || jr.Code != "0" {
				// [P2-13] 原静默吞错: REST兜底解析/业务码失败直接跳过本轮, 无任何上下文
				logWarnThrottled("err-rest-tickers-parse", 30*time.Second, "ws-manager",
					"[REST兜底] tickers解析失败(第%d轮): unmarshalErr=%v code=%q body前80字节=%.80s",
					round, uerr, jr.Code, body)
				time.Sleep(3 * time.Second)
				return
			}
			w.mu.Lock()
			for _, t := range jr.Data {
				if !symSet[t.InstID] {
					continue
				}
				price := parseFloat(t.Last)
				if price <= 0 {
					continue
				}
				// [修复] Timestamp 必须用「拉取时刻」而非交易所最后一笔成交时间。
				// 冷门币长时间不成交时 ts 很旧, freshPrice 会误判为过期 → 全场跳过 → 0 信号。
				ts := time.Now().UnixMilli()
				var prevPrice float64
				if old, ok := w.priceCache[t.InstID]; ok {
					prevPrice = old.Price
				}
				md := &MarketData{
					Symbol:      t.InstID,
					Price:       price,
					Open24h:     parseFloat(t.Open24h),
					High24h:     parseFloat(t.High24h),
					Low24h:      parseFloat(t.Low24h),
					Vol24h:      parseFloat(t.Vol24h),
					Turnover24h: parseFloat(t.VolCcy),
					Timestamp:   time.UnixMilli(ts),
					PrevPrice:   prevPrice,
				}
				w.priceCache[t.InstID] = md
				// [P2 修复] 原来只写全名 key: WS 路径(UpdatePrice/readMessages)是裸名+全名双写,
				// REST 路径只写全名 → 裸名 key 的消费侧查到的是 WS 旧价/查不到。双写对齐。
				w.priceCache[strings.TrimSuffix(t.InstID, "-SWAP")] = md
			}
			w.mu.Unlock()
		}()
		time.Sleep(3 * time.Second)
	}
	// [P2 CAS竞态修复] 退出【不】复位 restRunning: 标志生命周期与 Stop(Store 0)/
	// Start(CAS 置 1) 成对管理。原实现在这里 Store(0), Stop→Start 窗口期会把
	// 新实例的标志清掉(或让 Start 的 CAS 落空), 形成 0 实例冻价/双实例叠加。
}

// restAlive [P2 CAS竞态修复] REST 兜底实例归属判定。
// 只看「owner 是不是我」+ running, 绝不写 restRunning —— 旧实例一旦自行清标志,
// 就会误清新实例的标志(下次 Start 拉起第三个)或让 Start 的 CAS 落空(0 实例)。
// 不变量: running==true 期间 restRunning 恒为 1 且 owner 恒指向存活实例:
//
//	Stop: running=false → Store(restRunning,0); Start: CAS(0→1) 成功才发号拉起。
//	旧实例在下一轮守卫发现 owner 已易主 → 自退(最多多跑一轮, 无害幂等写)。
func (w *WSManager) restAlive(token int64) bool {
	if atomic.LoadInt64(&w.restOwner) != token {
		return false // 已被 Stop→Start 的新实例接管, 本实例退出(标志归新实例管)
	}
	w.mu.RLock()
	running := w.running
	w.mu.RUnlock()
	return running
}
