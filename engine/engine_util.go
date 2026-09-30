package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"quant-engine/okx"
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

// checkDailyLossAlert [P2-10③] 单日已实现亏损超阈值告警(只打日志, 绝不触发任何交易动作)。
// 阈值读 config(env/config.json, 键 daily_loss_alert_u 或别名 max_daily_loss), 默认 -5U(USDT)。
// 数据源: trades.db 最近平仓记录按今天(本地日)汇总 pnl。60s 节流一次 DB 查询。
func (e *Engine) checkDailyLossAlert() {
	if e.executor == nil {
		return
	}
	now := time.Now()
	if now.Sub(e.alertLossChk) < time.Minute {
		return
	}
	e.alertLossChk = now
	trades := e.executor.GetRecentTrades(300)
	if len(trades) == 0 {
		return
	}
	today := now.Format("2006-01-02")
	dayPnl, n := 0.0, 0
	for _, t := range trades {
		et, _ := t["exit_time"].(string)
		if !strings.HasPrefix(et, today) {
			continue // 最近300条按id倒序, 越过今天即后面的都更早, 但map无序稳妥起见全量过滤
		}
		ps, _ := t["pnl"].(string)
		v, err := strconv.ParseFloat(ps, 64)
		if err != nil {
			continue
		}
		dayPnl += v
		n++
	}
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
