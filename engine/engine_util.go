package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"quant-engine/internal/risk"
	"quant-engine/okx"
	"sort"
	"strconv"
	"strings"
	"time"
)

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

// lastBarAgeMs 最后一根 K 线距今毫秒数。空序列返回极大值。
func lastBarAgeMs(cs []okx.Candle) int64 {
	if len(cs) == 0 {
		return 1 << 62
	}
	return time.Now().UnixMilli() - cs[len(cs)-1].Ts
}

// sigVolBurst 观测用：最近一根【已收盘】5m 的成交额，相对前 12 根中位的倍数。
//
// 纯观测，不参与任何决策 —— 只给 [信号]/[下单成功] 行打一个 vol 标签，
// 攒样本后回答「爆量信号 vs 安静信号的实盘每笔收益差多少」。
//
// 依据（2026-11-25，3 年 419 币共 56.2 万个爆量事件，5m 成交额矩阵）:
//   - 爆量本身对方向零预测力: 之后 30 分钟中位 +0.000%、上涨占比 49.7%
//   - 但同一批爆量事件按模型 p 分层单调: p<=0.36 时 30 分钟后中位 -0.231% /
//     上涨占比 41.4%；p 0.36-0.5 为 -0.031%/46.2%；p>0.5 为 +0.043%/52.4%
//   - 信号落在 x50 以上爆量 bar 的密度是基线的 6.6 倍
//     => lr_short 吃的就是「爆量后的衰竭」，本字段用来在实盘验证这条机制。
//
// ok=false 的情形（不打标签，避免噪音）:
//   - 缓存不足 14 根（窗口 12 + 当前 1 + 余量 1）
//   - 当前根或中位成交额 <= 0（死盘 / 股票代币闭市，倍数无意义）
//   - 窗口内有效成交额少于 6 根（一半以上零成交 => 中位不可信）
//
// 缓存里只存已收盘 bar（okx/client.go 已按 confirm 过滤未收盘根），
// 所以 cs[n-1] 就是信号所依据的那根 5m。
func (e *Engine) sigVolBurst(sym string) (mult, cur, med float64, ok bool) {
	e._cache5mMu.RLock()
	cs := e.cache5m[sym]
	n := len(cs)
	var win []float64
	if n >= 14 {
		cur = cs[n-1].QuoteVol
		win = make([]float64, 0, 12)
		for _, c := range cs[n-13 : n-1] {
			if c.QuoteVol > 0 {
				win = append(win, c.QuoteVol)
			}
		}
	}
	e._cache5mMu.RUnlock()
	if n < 14 || cur <= 0 || len(win) < 6 {
		return 0, 0, 0, false
	}
	sort.Float64s(win)
	med = win[len(win)/2]
	if med <= 0 {
		return 0, 0, 0, false
	}
	return cur / med, cur, med, true
}

// fmtVolUSD 成交额人类可读格式（避免日志里出现科学计数法）。
func fmtVolUSD(v float64) string {
	switch {
	case v >= 1e6:
		return fmt.Sprintf("%.1fM", v/1e6)
	case v >= 1e3:
		return fmt.Sprintf("%.0fk", v/1e3)
	default:
		return fmt.Sprintf("%.0f", v)
	}
}

// volTag 返回可直接拼进日志的成交额倍数字段，取不到时返回空串。
// 形如 ` vol=15.8x($25k/中位$1.6k)`。
func (e *Engine) volTag(sym string) string {
	mult, cur, med, ok := e.sigVolBurst(sym)
	if !ok {
		return ""
	}
	return fmt.Sprintf(" vol=%.1fx($%s/中位$%s)", mult, fmtVolUSD(cur), fmtVolUSD(med))
}

// barCloseAgeMs 最后一根【已收盘】bar 的收盘时刻距今毫秒数。空序列返回极大值。
//
// [2026-09-25 P0] 4H 闸门专用。4H 缓存只存已收盘 bar（OKX confirm==0 已被过滤，
// 09-25 gob 实证 419/419 币无未收 bar），last.Ts 是【开盘】时刻 —— 它距现在
// 永远在 4~8 小时之间循环。旧口径 lastBarAgeMs(开盘) 配 max4HLagMs=6h 的
// 组合等于「每个 4H 周期聋最后 2 小时」：16:00 bar 收盘后 16:00~18:00 放行、
// 18:00~20:00 全币拦截（4h旧=5811），如此往复。LR 空单和 LGB 多单一起被拦。
// 新口径: 收盘时刻 = Ts+4h，距现在正常范围 [0,4h)，>6h = 连续错过 ≥1.5 个
// 周期没刷新，才是真脏。
func barCloseAgeMs(cs []okx.Candle, barMs int64) int64 {
	if len(cs) == 0 {
		return 1 << 62
	}
	return time.Now().UnixMilli() - (cs[len(cs)-1].Ts + barMs)
}

// max5mLagMs / max4HLagMs：缓存超过该滞后视为脏数据，禁止出信号。
// 5m 允许 ~2 根（最后一根可能是未收盘，Ts=开盘时刻）；4H 允许 1.5 根。
const (
	max5mLagMs = 12 * 60 * 1000
	max4HLagMs = 6 * 3600 * 1000
)

// ==================== [P2-10 告警埋点] (只打日志, 绝不触发任何交易动作) ====================
//
// 三类埋点: ①数据新鲜度 ②信号频率异常 ③单日已实现亏损。
// 统一格式: logWarn("[告警][分类] ...", ...)。告警只打日志 —— 不停机、不熔断、
// 不减仓、不拒单, 任何告警分支都不改变控制流。

// 告警参数集中常量化 (节流/阈值), 便于父代理后续整合到 engine/alerts.go 聚合通道。
const (
	alertThrottle60s  = 60 * time.Second // ①每类告警 60s 节流
	alertCache5mMaxMs = 15 * 60 * 1000   // ①5m缓存末根K线滞后阈值: 15分钟
	alertLossDefU     = -5.0             // ③默认单日已实现亏损阈值: -5U(USDT)
	alertSigWindow    = 24               // ②滑动窗口小时数(自适应均值基准)
	alertSigBurstX    = 3.0              // ②每小时信号数 > 滑动均值×3 判异常
	alertSigZeroRun   = 2                // ②连续 N 小时 0 信号判异常
)

// alertCfg 引擎侧告警/仓位开关配置(config.json 顶层或 risk 段 + env 覆盖)。
// [P2-14] vol_target_sizing 默认 false —— 默认关闭时行为与改造前完全一致(零行为变化)。
type alertCfg struct {
	volTargetSizing bool    // ATR反比缩放下单量开关(默认 false)
	dailyLossAlertU float64 // 单日已实现亏损告警阈值(U=USDT, 默认 -5; 只告警)
}

// loadAlertConfig 读取告警/仓位开关配置。优先级: env > config.json(risk 段/顶层) > 默认值。
// config.json 路径: exe 目录优先、回退 cwd(与 cachePath 同口径)。读不到/解析失败一律用默认值,
// 不影响启动。注意 main.applyRiskConfig 会把 risk 段键值注入 env, 故 env 通道天然覆盖 config。
func loadAlertConfig() alertCfg {
	cfg := alertCfg{volTargetSizing: false, dailyLossAlertU: alertLossDefU}
	// —— 1) config.json ——
	candidates := []string{"config.json"}
	if exe, err := os.Executable(); err == nil {
		candidates = append([]string{filepath.Join(filepath.Dir(exe), "config.json")}, candidates...)
	}
	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var parsed struct {
			VolTargetSizing *bool                      `json:"vol_target_sizing"`
			DailyLossAlertU *float64                   `json:"daily_loss_alert_u"`
			MaxDailyLoss    *float64                   `json:"max_daily_loss"` // 别名兼容(monitor 阈值同名)
			Risk            map[string]json.RawMessage `json:"risk"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil {
			logWarnThrottled("alert-cfg-parse", alertThrottle60s, "engine-alert",
				"[告警配置] config.json 解析失败(%s): %v, 用默认值", p, err)
			break
		}
		// risk 段(map, 键名原样)与顶层字段都认, risk 段优先(与 applyRiskConfig 的注入口径一致)
		var riskBool func(key string) *bool
		var riskFloat func(key string) *float64
		riskBool = func(key string) *bool {
			raw, ok := parsed.Risk[key]
			if !ok {
				return nil
			}
			var v bool
			if json.Unmarshal(raw, &v) == nil {
				return &v
			}
			return nil
		}
		riskFloat = func(key string) *float64 {
			raw, ok := parsed.Risk[key]
			if !ok {
				return nil
			}
			var v float64
			if json.Unmarshal(raw, &v) == nil {
				return &v
			}
			return nil
		}
		if v := riskBool("vol_target_sizing"); v != nil {
			cfg.volTargetSizing = *v
		} else if v := riskBool("VOL_TARGET_SIZING"); v != nil {
			cfg.volTargetSizing = *v
		} else if parsed.VolTargetSizing != nil {
			cfg.volTargetSizing = *parsed.VolTargetSizing
		}
		if v := riskFloat("daily_loss_alert_u"); v != nil {
			cfg.dailyLossAlertU = *v
		} else if v := riskFloat("DAILY_LOSS_ALERT_U"); v != nil {
			cfg.dailyLossAlertU = *v
		} else if v := riskFloat("max_daily_loss"); v != nil {
			cfg.dailyLossAlertU = *v
		} else if v := riskFloat("MAX_DAILY_LOSS"); v != nil {
			cfg.dailyLossAlertU = *v
		} else if parsed.DailyLossAlertU != nil {
			cfg.dailyLossAlertU = *parsed.DailyLossAlertU
		} else if parsed.MaxDailyLoss != nil {
			cfg.dailyLossAlertU = *parsed.MaxDailyLoss
		}
		break
	}
	// —— 2) env 覆盖(applyRiskConfig 注入的 risk 段也走 env, 大小写键名都认) ——
	for _, k := range []string{"VOL_TARGET_SIZING", "vol_target_sizing"} {
		if v := os.Getenv(k); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				cfg.volTargetSizing = b
			}
			break
		}
	}
	for _, k := range []string{"DAILY_LOSS_ALERT_U", "daily_loss_alert_u", "MAX_DAILY_LOSS", "max_daily_loss"} {
		if v := os.Getenv(k); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				cfg.dailyLossAlertU = f
			}
			break
		}
	}
	return cfg
}

// mainlineCoins 主流币口径(P2-14 同轮同向敞口告警): 这些币不计入"非主流币同向敞口"。
// 组合相关性风险主要来自中小市值币的同向共振, BTC/ETH 等主流币分散性较好。
var mainlineCoins = map[string]bool{"BTC": true, "ETH": true, "SOL": true, "BNB": true, "XRP": true}

func isMainlineCoin(symbol string) bool {
	base := strings.TrimSuffix(strings.TrimSuffix(symbol, "-SWAP"), "-USDT")
	return mainlineCoins[base]
}

// alertNoteSignal [P2-10②] 记录一次过线信号(小时窗口计数)。scanCycle 出信号处调用。
func (e *Engine) alertNoteSignal() {
	e.alertMu.Lock()
	if e.sigHourStart.IsZero() {
		e.sigHourStart = time.Now()
	}
	e.sigHourCount++
	e.alertMu.Unlock()
}

// alertMarkSignal [2026-09-30] 信号去重: 同币同向在窗口内只放行一次, true=新信号。
// 根因: 限价单没成交→币不进持仓→模型每30秒重发同一信号→频率告警被灌水(54/h vs 均值14/h)。
// 窗口5分钟 < maker冷却15分钟, 不损失重试能力(反正冷却期内也下不了单)。
func (e *Engine) alertMarkSignal(key string) bool {
	now := time.Now()
	e.alertMu.Lock()
	defer e.alertMu.Unlock()
	if e.sigSeen == nil {
		e.sigSeen = map[string]time.Time{}
	}
	if t, ok := e.sigSeen[key]; ok && now.Sub(t) < 5*time.Minute {
		return false // 窗口内重复, 压制
	}
	e.sigSeen[key] = now
	if len(e.sigSeen) > 512 { // 偶尔清过期防泄漏
		for k, t := range e.sigSeen {
			if now.Sub(t) >= 5*time.Minute {
				delete(e.sigSeen, k)
			}
		}
	}
	return true
}

// checkSignalRateAlert [P2-10②] 信号频率异常告警(只打日志):
//   - 本小时信号数 > 最近24个整小时滑动均值 × 3
//   - 连续 2 个整小时 0 信号
//
// 均值用滑动窗口自适应(不硬编码"正常值"), 引擎停机空窗不结算(避免误报0信号)。
func (e *Engine) checkSignalRateAlert() {
	e.alertMu.Lock()
	defer e.alertMu.Unlock()
	now := time.Now()
	if e.sigHourStart.IsZero() {
		e.sigHourStart = now
		e.sigHourTick = now
		return
	}
	// 停机/挂起空窗 >1h: 不结算空窗小时, 直接重置窗口(否则会误报"连续2小时0信号")
	if !e.sigHourTick.IsZero() && now.Sub(e.sigHourTick) > time.Hour {
		e.sigHourStart = now
		e.sigHourCount = 0
		e.sigZeroRun = 0
	}
	e.sigHourTick = now

	// 滑动均值(先算, 不含当前小时)
	mean := 0.0
	if n := len(e.sigHourHist); n > 0 {
		for _, v := range e.sigHourHist {
			mean += v
		}
		mean /= float64(n)
	}

	// 小时翻转: 结算上一整小时(每调用最多结算一个, 防多小时误并)
	if now.Sub(e.sigHourStart) >= time.Hour {
		e.sigHourStart = e.sigHourStart.Add(time.Hour)
		hourCount := e.sigHourCount
		e.sigHourCount = 0
		e.sigHourHist = append(e.sigHourHist, float64(hourCount))
		if len(e.sigHourHist) > alertSigWindow {
			e.sigHourHist = e.sigHourHist[len(e.sigHourHist)-alertSigWindow:]
		}
		if hourCount == 0 {
			e.sigZeroRun++
			if e.sigZeroRun >= alertSigZeroRun {
				logWarnThrottled("alert-sig-rate-zero", 30*time.Minute, "engine-alert",
					"[告警][SIGNAL_ANOMALY] 信号荒: 连续%d个整小时0信号(滑动均值%.1f/h) — 仅告警", e.sigZeroRun, mean)
			}
		} else {
			e.sigZeroRun = 0
			if mean > 0 && float64(hourCount) > alertSigBurstX*mean {
				logWarnThrottled("alert-sig-rate-burst", 30*time.Minute, "engine-alert",
					"[告警][SIGNAL_ANOMALY] 信号频率异常: 上一小时%d个信号 > 滑动均值%.1f/h×%.0f — 仅告警",
					hourCount, mean, alertSigBurstX)
			}
		}
		return
	}

	// 运行中提前预警: 当前小时累计已超 滑动均值×3 (小时总数必然超, 提前报)
	if mean > 0 && len(e.sigHourHist) >= 3 && float64(e.sigHourCount) > alertSigBurstX*mean {
		cur := e.sigHourCount
		logWarnThrottled("alert-sig-rate-burst", 30*time.Minute, "engine-alert",
			"[告警][SIGNAL_ANOMALY] 信号频率异常: 本小时已出%d个信号 > 滑动均值%.1f/h×%.0f — 仅告警",
			cur, mean, alertSigBurstX)
	}
}

// checkDataFreshnessAlerts [P2-10①] 数据新鲜度告警(只打日志): WS价格超 priceStaleMax(90s)
// 未更新 / 5m缓存超 15 分钟未更新。每类 60s 节流(logWarnThrottled)。
func (e *Engine) checkDataFreshnessAlerts() {
	if e.ws == nil {
		return
	}
	// ① WS 价格新鲜度
	all := e.ws.GetAllPrices()
	stale, total := 0, 0
	worst := time.Duration(0)
	for _, md := range all {
		if md == nil || md.Price <= 0 {
			continue
		}
		total++
		if age := time.Since(md.Timestamp); age > priceStaleMax {
			stale++
			if age > worst {
				worst = age
			}
		}
	}
	if stale > 0 {
		logWarnThrottled("alert-stale-ws", alertThrottle60s, "engine-alert",
			"[告警][DATA_STALE] WS价格 %d/%d 个币超过%v未更新(最久%.0f秒) — 仅告警",
			stale, total, priceStaleMax, worst.Seconds())
	}
	// ② 5m 缓存新鲜度(末根K线滞后 > 15 分钟, 或整体刷新 > 15 分钟没跑完过)
	e._cache5mMu.RLock()
	n5 := len(e.cache5m)
	stale5 := 0
	for _, cs := range e.cache5m {
		if len(cs) == 0 || lastBarAgeMs(cs) > alertCache5mMaxMs {
			stale5++
		}
	}
	e._cache5mMu.RUnlock()
	if n5 == 0 {
		return // 预热前无缓存不告警(避免启动噪音)
	}
	ts5 := e._cache5mTs // 与 refreshCacheGeneric 的 *ts 直写口径一致
	refreshAge := time.Now().Unix() - ts5
	if stale5 > 0 || (ts5 > 0 && refreshAge > 15*60) {
		logWarnThrottled("alert-stale-5m", alertThrottle60s, "engine-alert",
			"[告警][DATA_STALE] 5m缓存 %d/%d 个币末根K线超过15分钟未更新(整体刷新距今%d秒) — 仅告警",
			stale5, n5, refreshAge)
	}
}

// dayRealizedPnl 当日(CST自然日)已实现盈亏(U)统计: trades.db 最近300条平仓按今日 exit_time 前缀汇总。
// [日亏熔断 2026-10-12] 接手 checkDailyLossAlert 的数据源 —— 告警与熔断共用同一次 DB 查询(60s 缓存),
// 两条阈值看到的是同一个数字, 不各查各的。日界=AsiaShanghai(与 risk 闸的 gateNowMs 同口径, 机器 CST 下与原本地日一致)。
// 并发: 全程单锁(本地 SQLite 查询, 无网络调用 —— 网络零锁铁律), 主循环与扫描并发调用安全。
func (e *Engine) dayRealizedPnl() (pnl float64, n int, day string) {
	day = time.Now().In(asiaShanghai).Format("2006-01-02")
	e.dayPnlMu.Lock()
	defer e.dayPnlMu.Unlock()
	if e.executor == nil {
		return 0, 0, day
	}
	if !e.dayPnlAt.IsZero() && e.dayPnlDay == day && time.Since(e.dayPnlAt) < time.Minute {
		return e.dayPnlVal, e.dayPnlN, day
	}
	val, cnt := 0.0, 0
	for _, t := range e.executor.GetRecentTrades(300) {
		et, _ := t["exit_time"].(string)
		if !strings.HasPrefix(et, day) {
			continue // 最近300条按id倒序, 越过今天即后面的都更早, 但map无序稳妥起见全量过滤
		}
		ps, _ := t["pnl"].(string)
		v, err := strconv.ParseFloat(ps, 64)
		if err != nil {
			continue
		}
		val += v
		cnt++
	}
	e.dayPnlVal, e.dayPnlN, e.dayPnlAt, e.dayPnlDay = val, cnt, time.Now(), day
	return val, cnt, day
}

// checkDailyLossAlert [P2-10③] 单日已实现亏损超阈值告警(只打日志, 绝不触发任何交易动作)。
// 阈值读 config(env/config.json, 键 daily_loss_alert_u 或别名 max_daily_loss), 默认 -5U(USDT)。
// 数据源: dayRealizedPnl(与 [日亏熔断] 共用, 60s 缓存一次 DB 查询)。
func (e *Engine) checkDailyLossAlert() {
	if e.executor == nil {
		return
	}
	dayPnl, n, _ := e.dayRealizedPnl()
	if n == 0 {
		return
	}
	th := e.alertConfig.dailyLossAlertU
	if th >= 0 {
		th = alertLossDefU // 阈值语义为负数(U计价亏损), 非法值回落默认
	}
	if dayPnl <= th {
		logWarnThrottled("alert-daily-loss", time.Hour, "engine-alert",
			"[告警][DAILY_LOSS] 单日已实现亏损 %.2fU 超阈值 %.2fU(今日%d笔平仓) — 仅告警, 不触发任何交易动作",
			dayPnl, th, n)
	}
}

// dailyLossHaltPct [日亏熔断 2026-10-12] 熔断阈值(%, 0=off)。唯一真源 = config.flex.json
// gates.daily_loss_halt_pct → risk.Config → risk.Pipeline(经 V2Bridge 透传) —— 触发线与拦截线同源,
// 不给 engine 开第二配置通道(双结构体双源漂移教训)。
func (e *Engine) dailyLossHaltPct() float64 {
	if e.v2Bridge == nil {
		return 0
	}
	return e.v2Bridge.DailyLossHaltPct()
}

// checkDailyLossHalt [日亏熔断 2026-10-12] 当日(CST自然日)已实现亏损 <= -pct%×当前权益 → 熔断:
// 停止开一切新仓(多空都禁)直到次日0点(CST)。与 daily_loss_alert_u 的"仅告警"不同 —— 本闸可执行。
//
//	拦截点唯一 = risk.Pipeline.dailyLossHaltGate(同一裁判层, 10-01 S3 铁律: 不在 engine/v2_bridge
//	再加第二道拦截)。本函数只负责状态转移: 触发判定(risk.DailyLossHaltBreached, 与闸同口径)
//	→ 内存标志位+risk_state.json 原子落盘(tmp+rename, 重启后同日仍熔断) → 触发瞬间一条醒目 log
//	(只打一次; 换日后 DayPnl 重新累计、HaltDay≠今日自动失效, 盈利日永不触发)。
//	主循环每轮调用; DB 查询走 dayRealizedPnl 60s 缓存, 网络调用零锁。
func (e *Engine) checkDailyLossHalt() {
	if e.executor == nil {
		return
	}
	pct := e.dailyLossHaltPct()
	if pct <= 0 {
		return // 0=off
	}
	dayPnl, n, day := e.dayRealizedPnl()
	if n == 0 {
		return
	}
	equity := e.getTotalEq()
	if !risk.DailyLossHaltBreached(dayPnl, equity, pct) {
		return
	}
	if e.executor.DailyLossHaltDay() == day {
		return // 已熔断(含重启读盘恢复), 醒目 log 只打一次
	}
	e.executor.SetDailyLossHalt(day) // 内存标志位 + risk_state.json 落盘
	msg := fmt.Sprintf("[日亏熔断] 当日已实现%.2fU(权益%.2f的%.1f%%) — 停止开新仓至次日0点", dayPnl, equity, pct)
	logWarn("engine-alert", "%s", msg)
	e.addLog(msg) // 前端可见通道(醒目)
}

// openLagFields [2026-11-23 埋点] 开仓滞后三件套（纯日志, 不参与任何决策）。
//
//	滞后   = 手上这根 5m K 线【收盘】到现在多少秒 —— 直接度量"信号已经过期多久"
//	缓存龄 = 5m 缓存上次刷新完成到现在多少秒 —— 暴露刷新节拍与收盘时刻的错位
//	偏离   = 信号价 vs 最后已收盘 Close(RefPx), bp（空单为正=成交在更差价位）
//
// 与 refreshCacheGeneric 的 [5m收盘延迟] 探针配合, 可把"滞后 N 秒 → 滑点多少 bp"量化出来。
// 缓存缺失时打 -1 便于识别（而不是假装 0 秒）。
// openLagNums [2026-11-28 P0] openLagFields 的唯一数值源: 日志字段与 trades.db 观测列都从这里取,
//   保证两边的「滞后/缓存龄/偏离」不可能在定义上漂移(此前只有字符串版, 落库只能再算一遍)。
//   返回 (barAge 秒, cacheAge 秒, devBp)。缓存缺失时 barAge/cacheAge 记 -1(不假装 0 秒)。
func (e *Engine) openLagNums(sym string, sigPrice, refPx float64) (barAge, cacheAge, devBp float64) {
	barAge, cacheAge = -1, -1
	e._cache5mMu.RLock()
	if cs := e.cache5m[sym]; len(cs) > 0 {
		barAge = float64(time.Now().UnixMilli()-(cs[len(cs)-1].Ts+5*60*1000)) / 1000
	}
	e._cache5mMu.RUnlock()
	// [2026-11-24 修] _cache5mTs 存的是 Unix【秒】(refreshCacheGeneric 里 *ts = time.Now().Unix()),
	// 原来按毫秒相减 → 日志打出 1793647626s(57年) 的垃圾值。
	if ts := e._cache5mTs; ts > 0 {
		cacheAge = float64(time.Now().Unix() - ts)
	}
	if refPx > 0 {
		devBp = (sigPrice/refPx - 1) * 1e4
	}
	return
}

// openLagFmt 由数值拼日志字段(与 trades.db 观测列同源)。
func openLagFmt(barAge, cacheAge, devBp float64) string {
	return fmt.Sprintf(" 滞后=%.0fs 缓存龄=%.0fs 偏离=%+.1fbp", barAge, cacheAge, devBp)
}

func (e *Engine) openLagFields(sym string, sigPrice, refPx float64) string {
	barAge, cacheAge, devBp := e.openLagNums(sym, sigPrice, refPx)
	return openLagFmt(barAge, cacheAge, devBp)
}

// markSigRecent [2026-11-24 A+] 记录本币最近一次出信号的时刻(unix 秒)。
// 供 refreshCacheGeneric 排序: 持仓 > 近 24h 出过信号 > 其余 —— 让"大概率会被交易的币"
// 排在并发队列前面(12 并发时前 36 名在 2-10 秒内到位, 队尾仍 40-50 秒)。
// 实测依据: 实盘 79 笔里 100% 的币开仓前 24h 内出过信号(6h 内 97%), 随机基线仅 7%。
// 注意: 这是纯观测/排队优先级, 不参与任何交易决策, 排序错只影响该币晚几十秒到位。
func (e *Engine) markSigRecent(sym string) {
	if sym == "" {
		return
	}
	e.sigRecentMu.Lock()
	if e.sigRecent == nil {
		e.sigRecent = make(map[string]int64, 128)
	}
	e.sigRecent[sym] = time.Now().Unix()
	e.sigRecentMu.Unlock()
}

// prioritizeCacheSyms 按「持仓 > 近 24h 出过信号(越近越前) > 其余」重排本轮刷新顺序。
// 只改顺序, 不增不减任何币 —— 猜错无成本, 只是该币回到原来的队尾位置。
func (e *Engine) prioritizeCacheSyms(syms []string) []string {
	if len(syms) < 2 {
		return syms
	}
	const fresh = int64(24 * 3600)
	now := time.Now().Unix()
	held := map[string]bool{}
	if e.executor != nil {
		for _, p := range e.executor.GetPositions() {
			held[p.Symbol] = true
		}
	}
	e.sigRecentMu.Lock()
	recent := make(map[string]int64, len(e.sigRecent))
	for k, v := range e.sigRecent {
		if now-v <= fresh {
			recent[k] = v
		}
	}
	e.sigRecentMu.Unlock()

	out := make([]string, 0, len(syms))
	seen := make(map[string]bool, len(syms))
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range syms { // ① 持仓
		if held[s] {
			add(s)
		}
	}
	// ② 近期出过信号: 按时间倒序
	type kv struct {
		s string
		t int64
	}
	// [修正] 只允许已在本轮池子里的币参与排序 —— 否则会把池外币塞进刷新列表(测试 Z 用例抓到)
	inSet := make(map[string]bool, len(syms))
	for _, s := range syms {
		inSet[s] = true
	}
	rs := make([]kv, 0, len(recent))
	for s, t := range recent {
		if seen[s] || !inSet[s] {
			continue
		}
		rs = append(rs, kv{s, t})
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].t > rs[j].t })
	for _, x := range rs {
		add(x.s)
	}
	for _, s := range syms { // ③ 其余保持原序
		add(s)
	}
	return out
}

// scanPriorityCap 扫描优先币上限: 持仓 + 近24h出过信号 的币每轮必扫。
// 上限 25 是留余量(追加式, 不占轮转槽位) —— 实测近 24h 出信号的币只有 29 个(5 天累计 68), 加上 4 个持仓仍远低于 40;
// 超上限时按"持仓优先、信号越新越前"截断, 保证轮转池不被吃光。
const scanPriorityCap = 25

// scanPrioritySyms 返回"每轮必扫"的币: ① 当前持仓 ② 近 24h 出过信号(越近越前)。
// 与 prioritizeCacheSyms 同一优先级口径, 区别是这里返回子集(而那边是重排全池)。
// 依据: 实盘 79 笔里 100% 的币在开仓前 24h 内出过信号(6h 内 97%), 随机基线 7%。
func (e *Engine) scanPrioritySyms(limit int) []string {
	if limit <= 0 {
		return nil
	}
	out := make([]string, 0, limit)
	seen := make(map[string]bool, limit)
	add := func(s string) bool {
		if seen[s] || len(out) >= limit {
			return false
		}
		seen[s] = true
		out = append(out, s)
		return true
	}
	if e.executor != nil {
		for _, p := range e.executor.GetPositions() {
			add(p.Symbol)
		}
	}
	const fresh = int64(24 * 3600)
	now := time.Now().Unix()
	type kv struct {
		s string
		t int64
	}
	e.sigRecentMu.Lock()
	rs := make([]kv, 0, len(e.sigRecent))
	for s, t := range e.sigRecent {
		if now-t <= fresh && !seen[s] {
			rs = append(rs, kv{s, t})
		}
	}
	e.sigRecentMu.Unlock()
	sort.Slice(rs, func(i, j int) bool { return rs[i].t > rs[j].t })
	for _, x := range rs {
		add(x.s)
	}
	return out
}

// shadowParallel [2026-11-24] 并行影子开关(config risk.SHADOW_PARALLEL=1 注入为 env)。
//
// 实盘开仓成功后, 再按【同一笔真实下单参数】建一个独立影子仓, 用于同期对照:
//
//	实盘出场: OKX OCO 服务端触发(slTriggerPxType=mark) + 真实市价成交
//	影子出场: 引擎 CheckShadowPositions 按 WS last 判定 + 理论价成交(SL 再吃 0.3pp 穿仓)
//
// 只有这样才能把「影子止损率 4.6% vs 实盘 8.9%」的差异归因到执行机制上 —— 之前的
// 影子样本(10-28~11-19)与实盘样本(11-19~24)跨了两段行情, 且分别跑 abs 与 rel30 两套
// TRAIL, 任何差异都混着三个变量。
//
// 默认 false(零行为变化); 影子仓不占实盘床位、不碰资金、不参与任何交易决策。
func shadowParallel() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SHADOW_PARALLEL")))
	return v == "1" || v == "true" || v == "yes"
}

// atrGateMin 该币种适用的 ATR 下限(%), 分币类。
//
// [2026-11-24 单源化] 原逻辑内联在 engine_scan 的逐候选循环里; 并行影子的满仓分支
// 拿的是"未过逐币闸"的原始候选, 必须先过这道闸 —— 实测漏了一次: ROK(代币化美股,
// 15:06 BJT = 美东休市) ATR=0.0056% 仍被影子开仓, 价格冻住, 白占一张床 10 小时。
func atrGateMin(symbol string) float64 {
	am := envFloat("ATR_MIN", ATRFloorPct)
	if stkMin := envFloat("ATR_MIN_STOCK", 0); stkMin > 0 && risk.IsStockToken(symbol) {
		am = stkMin
	}
	return am
}
