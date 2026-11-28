package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"quant-engine/signal"
	"quant-engine/trade"
	"runtime"
	"sort"
	"sync/atomic"
	"time"
)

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

// checkPositionPrice 检查单个持仓的价格（WS回调驱动，毫秒级）
// [2026-11-19 价源分离] 兼容入口: WS 路径三个价同源(都是 last), 与拆分前逐位一致。
func (e *Engine) checkPositionPrice(pos *trade.Position, price float64) {
	e.checkPositionPriceEx(pos, price, price, price)
}

// checkPositionPriceEx 价源分离版 —— 三条出场判定的价格基准各不相同:
//
//	px      止损判定 + 浮盈展示基准。实盘传 OKX markPx, 对齐 OCO slTriggerPxType="mark"
//	        (标记价平滑, 不会被薄盘一笔单打穿)。
//	trailPx TRAIL 判定价。传 WS 最新成交价 last, 对齐市价平仓的真实成交价,
//	        并与影子仓(纯 last)保持同一口径 —— 否则影子账本无法验证实盘行为。
//	tpPx    止盈判定价。传 WS last, 对齐 OCO tpTriggerPxType="last"。
//
// 为什么必须分离(2026-11-19 UVXY 实盘证据): 同一秒 mark=20.46(浮盈0.81%) 与 last=20.36
// (浮盈1.25%) 相差 0.49%, 薄盘美股代币上两价源常态差 0.3-0.5%。混用会让"该不该启动
// TRAIL"由两条路径竞争决定(WS 每秒多次 vs 定时轮30秒一次), 且实盘/影子/回测三方不可比。
func (e *Engine) checkPositionPriceEx(pos *trade.Position, px, trailPx, tpPx float64) {
	// [2026-09-29 UNH幽灵止盈修复] 未成交的限价挂单记录不是持仓, 一律不监控:
	//   OpenPosition 挂单瞬间就写 positions 记录(Filled=false, 先占仓位数防重复开仓)。
	//   若不拦截, 监控拿信号价当入场价算 pnl, TP 微距(UNH TP仅0.2%)被普通波动穿过
	//   就触发 [L1止盈] → ClosePosition 查 OKX 发现根本没仓位 → "删除本地记录(不记账)"
	//   的幽灵止盈/幽灵平仓 (实测 UNH 2026-09-29 12:12:01)。
	//   成交后 placeOCO/看门狗会置 Filled=true, 从那一刻起才开始监控。
	if !pos.Filled {
		return
	}
	// [2026-10-26 纯影子·占床] 影子仓: 交易所侧没有 OCO, 由这里用 WS 实时价按触发价结算(等价于 OCO 服务端触发)。
	//   其它分支(插针保护/裸奔看门狗/L1兜底)对影子无意义, 直接返回。
	if pos.Shadow {
		// [10-28 BUG修复] 影子仓的 HighestPnl 从未被更新过 —— 原实现在 pos.Shadow 分支之后才写,
		//   而影子在这里就 return, 于是持仓明细日志的"最高"恒为 0.00%(用户可见)。
		//   实测 ARX 真实峰值 +3.93% 却显示 0.00%, 2026-10-28 差点据此误判"ARX 一开仓就反向、
		//   TRAIL 救不了"; 实际它和 POET(真实峰值 +1.92%) 都在 TRAIL 的 1.5% 启动线之上。
		sp := 0.0
		if pos.EntryPrice > 0 {
			sp = (trailPx/pos.EntryPrice - 1) * 100
			if pos.Side == "sell" {
				sp = -sp
			}
			if sp > pos.HighestPnl {
				peak := sp
				// [2026-11-24 必修] 必须走 shadowPos 表。原 UpdatePositionField 只查 e.positions,
				//   分表后影子仓不在里面 → 写了等于没写 → 面板「最高」恒 0.00%
				//   (实测三笔现价 +0.11~+0.31% 却全显示 0.00%)。
				//   注: 函数末尾(实盘路径)那处 HighestPnl 更新影子永远到不了 —— 影子在本块 150 行就 return 了。
				e.executor.UpdateShadowPositionField(pos.Symbol, func(p *trade.Position) {
					if peak > p.HighestPnl {
						p.HighestPnl = peak
					}
				})
			}
		}
		// [2026-10-26] 出场判定统一走 trade.ShadowTryExit(触发价/跳空/数据缺口口径唯一真源)
		if e.executor.ShadowTryExit(pos, trailPx) {
			return
		}
		// [TRAIL 2026-10-28] 影子仓同样走追踪止损。
		//   顺序必须放在 SL/TP 之后: 实盘是 OKX OCO 服务端先触发 SL/TP、本地 TRAIL 后判;
		//   影子若先判 TRAIL, 同一笔单会在影子/实盘以不同原因、不同价位出场,
		//   影子账本立刻失去验证实盘的价值。
		if lvl, hit, justArmed, ok := e.trailStep(pos, trailPx); ok {
			if justArmed {
				e.addLog(fmt.Sprintf("[TRAIL·影子] %s 追踪止损启动 pnl=%.2f%% 回落即平 lvl=%.6f",
					pos.Symbol, sp, lvl))
			}
			if hit {
				devPct := 0.0
				if lvl > 0 {
					if pos.Side == "sell" {
						devPct = (trailPx/lvl - 1) * 100
					} else {
						devPct = (lvl/trailPx - 1) * 100
					}
				}
				e.addLog(fmt.Sprintf("[TRAIL·影子] %s 触发平仓 price=%.6f lvl=%.6f pnl=%.2f%% dev=%+.3f%%",
					pos.Symbol, trailPx, lvl, sp, devPct))
				e.executor.ShadowExit(pos.Symbol, "影子TRAIL", trailPx)
			}
		}
		return
	}

	pnl := 0.0
	if pos.Side == "buy" {
		pnl = (px/pos.EntryPrice - 1)
	} else {
		pnl = (1 - px/pos.EntryPrice)
	}
	// [2026-11-20] 浮盈的 last 口径: 监控展示、HighestPnl、TRAIL 判定三方同源。
	// px(markPx) 口径的 pnl 只用于止损/止盈日志 —— 薄盘美股代币上两者能差 0.5%
	// (11-19 UVXY 同一秒 mark 0.81% vs last 1.25%)。
	trailPnl := 0.0
	if pos.EntryPrice > 0 {
		if pos.Side == "buy" {
			trailPnl = trailPx/pos.EntryPrice - 1
		} else {
			trailPnl = 1 - trailPx/pos.EntryPrice
		}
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

	// [2026-09-21 评分器已删] CheckProfitProtection(评分平仓+盈利回撤保护)整体移除(用户决策;
	//   quant-v2 判死清单含盈利回撤保护, exp179 后出场口径回归回测三条)。
	// 出场只剩: SL(OKX OCO服务端+插针放行) / TP(OCO+L1兜底) / 超时(CheckPositions兜底, 已补读 MAX_HOLD_MIN)。
	// HighestPnl 保留: 持仓明细日志(engine.go)用它展示峰值浮盈。
	// [2026-11-20] 改用 last 口径(trailPnl): 与监控行「现」和 TRAIL best 同源,
	// 否则又会出现"最高0.86% 却在 1.25% 启动 TRAIL"的自相矛盾(11-19 UVXY)。
	// 创新高且比上次落盘值高 >=0.1pp 才写盘 —— WS 每秒多次, 不节流会打爆磁盘。
	highUpdated := false
	highNew := 0.0
	// [2026-11-24] 影子仓走 shadowPos 表 —— UpdatePositionField 只查 e.positions,
	//   不分表前影子仓和实盘同表所以能用; 分表后不分派 = 影子 HighestPnl 恒 0(实测三笔全 0.00%)。
	upd := e.executor.UpdatePositionField
	if pos.Shadow {
		upd = e.executor.UpdateShadowPositionField
	}
	upd(pos.Symbol, func(p *trade.Position) {
		pnlPct := trailPnl * 100
		// [2026-11-28 P0 观测列] 最高/最低浮盈统一走纯函数 TrackExtremes(唯一出处, 单测钉死)。
		//   LowestPnl 只落库归因, 不参与任何出场判定; 不落 pos_stops(重启后该笔只覆盖重启后窗口)。
		if trade.TrackExtremes(p, pnlPct) {
			highUpdated = true
			highNew = p.HighestPnl
		}
	})
	// SaveHighestPnl 写的是实盘 pos_stops 文件, 影子不写(影子状态随 shadow_state 落盘)。
	// [2026-11-28 P1 修] 节流已下沉到 SaveHighestPnl(基准=上次落盘值)。这里曾经写
	//   `highNew-pos.HighestPnl >= 0.1`, 而 pos 是深拷贝 → 比的是本 tick 增量 →
	//   峰值小步爬升时永不落盘(ROBO 实测丢 0.38pp)。现在只要创新高就交给它判。
	if highUpdated && e.executor != nil && !pos.Shadow {
		e.executor.SaveHighestPnl(pos.Symbol, highNew)
	}

	// 插针保护：暂停止损以躲过影线。
	// 但价格已经越过止损线时必须放行 —— 否则连续急变会让计数器反复续期，
	// 止损被永久豁免直到强平（07-30 ACH 实亏 -3.21 就是这么来的）。
	if pos.PinProtectedCount > 0 {
		crossed := pos.StopLoss > 0 &&
			((pos.Side == "buy" && px <= pos.StopLoss) ||
				(pos.Side == "sell" && px >= pos.StopLoss))
		if !crossed {
			return
		}
		e.addLog(fmt.Sprintf("[插针保护] %s 价格已越过止损线 %.6f，放行止损",
			pos.Symbol, pos.StopLoss))
	}

	// [TRAIL 2026-10-28] 追踪止损 —— 浮盈达 ARM% 后启动, 从最优价回落 GAP% 即市价平。
	//   口径与回测 bt_live_1026.py 逐项对齐(见 engine/trail.go 头注释)。
	//   放在插针保护之后: 插针保护生效期间(价格未越止损线)整体 return, TRAIL 同步暂停, 语义一致。
	//   与影子仓共用 e.trailStep 同一份实现, 禁止两处各写一套(必然漂移)。
	//   默认 0=关闭, 不改变现役行为。
	// [2026-11-19 价源分离] TRAIL 判定与日志一律用 trailPx(last), 不用 px(markPx)。
	if lvl, hit, justArmed, ok := e.trailStep(pos, trailPx); ok {
		if justArmed {
			e.addLog(fmt.Sprintf("[TRAIL] %s 追踪止损启动 pnl=%.2f%% 回落即平 lvl=%.6f px_src=last mode=%s entry=%.6f best=%.6f",
				pos.Symbol, trailPnl*100, lvl, trailModeTag(), pos.EntryPrice, pos.TrailBest))
		}
		if hit {
			e.executor.UpdateLastPPLog(pos.Symbol)
			// [2026-11-24 A档] 记录"触发价偏离平仓线"多少 —— 用于量化"WS 断流/脏 tick 穿越 TRAIL"
			// 造成的额外损失(偏离越大 = 越可能在错误价位出场)。纯观测, 不改行为。
			devPct := 0.0
			if lvl > 0 {
				if pos.Side == "sell" {
					devPct = (trailPx/lvl - 1) * 100
				} else {
					devPct = (lvl/trailPx - 1) * 100
				}
			}
			tag := ""
			if devPct > 0.30 {
				tag = " [TRAIL跳空]"
			}
			e.addLog(fmt.Sprintf("[TRAIL]%s %s 触发平仓 price=%.6f lvl=%.6f pnl=%.2f%% mode=%s entry=%.6f best=%.6f dev=%+.3f%%",
				tag, pos.Symbol, trailPx, lvl, trailPnl*100, trailModeTag(), pos.EntryPrice, pos.TrailBest, devPct))
			go e.executor.ClosePosition(pos.Symbol, "TRAIL")
			return
		}
	}

	// 【v1.35.2】L1本地止损检查去掉 —— 实盘由OKX OCO保护单服务端触发，本地不再重复检查
	// 回测器通过 hitSL 判定模拟OCO效果，保持对齐

	// 止盈（零值防护：TakeProfit=0时跳过）
	// [P1-5 Fix] 止盈前先检查 OCO 是否已触发：若 OCO 已触发则仓位已不存在，ClosePosition 会报 51023
	// [2026-09-13] 加 30 秒节流。原实现【每个 tick】都对同一仓位调一次 REST(GetPendingProtectAlgos)
	//   并打一条 log, PONS 那笔因此刷了几十条/秒 —— 既淹没引擎日志(排查全靠它)、又白耗 API 配额。
	//   同时: 确认 OCO 已触发后触发一次 SyncFromOKX, 让该仓位走"OKX端已被平(补记)"流程清掉,
	//   否则它会一直挂在内存里被反复检查。
	if pos.TakeProfit > 0 && pos.Side == "buy" && tpPx >= pos.TakeProfit {
		if time.Since(pos.LastPPLog) <= 30*time.Second {
			return // 节流窗口内: 不重复查REST/不刷屏, 也不本地平仓(避免51023)
		}
		e.executor.UpdateLastPPLog(pos.Symbol)
		// 检查 OCO 状态：若已无保护单，说明 OCO 已触发，跳过本地平仓
		if algos, err := e.client.GetPendingProtectAlgos(pos.Symbol); err == nil && len(algos) == 0 && pos.AlgoID != "" {
			logWarn("engine-monitor", "[L1止盈] %s OCO已触发(无保护单)，跳过本地止盈并触发对账清理", pos.Symbol)
			go e.executor.SyncFromOKX()
			return
		}
		e.addLog(fmt.Sprintf("[L1止盈] %s price=%.4f tp=%.4f pnl=%.2f%%", pos.Symbol, tpPx, pos.TakeProfit, pnl*100))
		go e.executor.ClosePosition(pos.Symbol, "L1止盈")
		return
	}
	if pos.TakeProfit > 0 && pos.Side == "sell" && tpPx <= pos.TakeProfit {
		if time.Since(pos.LastPPLog) <= 30*time.Second {
			return // [2026-09-13] 同上节流
		}
		e.executor.UpdateLastPPLog(pos.Symbol)
		if algos, err := e.client.GetPendingProtectAlgos(pos.Symbol); err == nil && len(algos) == 0 && pos.AlgoID != "" {
			logWarn("engine-monitor", "[L1止盈] %s OCO已触发(无保护单)，跳过本地止盈并触发对账清理", pos.Symbol)
			go e.executor.SyncFromOKX()
			return
		}
		e.addLog(fmt.Sprintf("[L1止盈] %s price=%.4f tp=%.4f pnl=%.2f%%", pos.Symbol, tpPx, pos.TakeProfit, pnl*100))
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
	if err != nil { // [非关键] degrade
		// [P2-13] 原静默 return nil: 白名单加载失败原因不可见
		logWarn("engine-monitor", "[白名单] 获取exe路径失败, PF14名单加载中止: %v", err)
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
	if err := json.Unmarshal(data, &parsed); err != nil { // [非关键] degrade
		// [P2-13] 原静默 return nil: 解析失败原因不可见
		logWarn("engine-monitor", "[白名单] symbols_v6.json 解析失败: %v", err)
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
	if err != nil { // [非关键] degrade
		// [P2-13] 原静默 return nil: 白名单加载失败原因不可见
		logWarn("engine-monitor", "[白名单] 获取exe路径失败, z1_pf14名单加载中止: %v", err)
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
	if err := json.Unmarshal(data, &parsed); err != nil { // [非关键] degrade
		// [P2-13] 原静默 return nil: 解析失败原因不可见
		logWarn("engine-monitor", "[白名单] smart_coins.json 解析失败: %v", err)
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

// btcVolRatio [2026-09-12 波动率异常门] BTC 当前小时"已实现振幅" / 近20个完整小时的平均小时振幅。
// 返回 (比值, 当前小时振幅%, ATR1H%, 是否有效)。仅用已收盘的5m数据, 无前视。
func (e *Engine) btcVolRatio() (float64, float64, float64, bool) {
	const sym = "BTC-USDT-SWAP"
	e._cache5mMu.RLock()
	cs := e.cache5m[sym]
	e._cache5mMu.RUnlock()
	if len(cs) < 240 {
		return 0, 0, 0, false
	}
	type hourAgg struct {
		hi, lo, open float64
	}
	hours := make(map[int64]*hourAgg)
	var keys []int64
	for _, c := range cs {
		h := c.Ts / 3600000
		v, ok := hours[h]
		if !ok {
			v = &hourAgg{hi: c.High, lo: c.Low, open: c.Open}
			hours[h] = v
			keys = append(keys, h)
			continue
		}
		if c.High > v.hi {
			v.hi = c.High
		}
		if c.Low < v.lo {
			v.lo = c.Low
		}
	}
	if len(keys) < 22 {
		return 0, 0, 0, false
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	start := len(keys) - 21
	if start < 0 {
		start = 0
	}
	sum, cnt := 0.0, 0
	for _, k := range keys[start : len(keys)-1] {
		v := hours[k]
		if v.open <= 0 {
			continue
		}
		sum += (v.hi - v.lo) / v.open * 100
		cnt++
	}
	if cnt == 0 {
		return 0, 0, 0, false
	}
	atr := sum / float64(cnt)
	cur := hours[keys[len(keys)-1]]
	if atr <= 0 || cur.open <= 0 {
		return 0, 0, 0, false
	}
	curR := (cur.hi - cur.lo) / cur.open * 100
	return curR / atr, curR, atr, true
}
