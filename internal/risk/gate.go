// Package risk — 可组合风控门 (architecture-flex S2.3)
// 顺序固定; 配置只许关不许插队; 新门默认 OFF 直至 A/B 回测净增益为正.
package risk

import "quant-engine/internal/contract"

// PortfolioState 门决策所需持仓快照
type PortfolioState struct {
	OpenCount   int
	MaxPos      int
	Held        map[string]bool
	CdUntil     map[string]int64
	LossStreak  map[string]int
	BtcDayOpen  float64
	BtcPrice    float64
	CurDay      int64
	Equity      float64
	PaperBal    float64
	MinMargin   float64
	MinNotional float64
	NsPerDayBar int64
	BtcVolRatio float64            // BTC 1h 振幅/ATR%; 0=无数据
	SymChg24h   map[string]float64 // [night_mom24] 各币24h涨幅%; nil=无数据(fail-open)
	// [贴顶禁空 2026-10-12] 各币距24h最高价的相对距离 dist=(high24-px)/px (小数, 0.023=距高点2.3%)。
	// 与 SymChg24h 同一供给路径(engine/v2_bridge.go portfolioStateForGates → topDist24hSnapshot);
	// nil/缺币 = 无数据 fail-open(放行), 与 SymChg24h 同语义。
	SymTopDist24h map[string]float64
	// [日亏熔断 2026-10-12] 当日(CST自然日)已实现盈亏(U), 0=当日无平仓/无数据。
	DayPnl float64
	// [日亏熔断 2026-10-12] 熔断触发日 "2006-01-02"(CST), ""=未熔断。
	//   engine 触发时写入并落盘 risk_state.json(haltDay), 重启后同日仍熔断, 次日自动失效。
	HaltDay   string
	Conflict  bool // 本 bar 多空同响 (conflictGate 读取)
	LongCount int  // [A方案] 当前多单数 (maxLongPosGate 读取)
	// [动态空闸 2026-10-15] 当前空单数 (shortDynCapGate 读取)
	ShortCount int
	// [动态空闸 2026-10-15] 最近已实现盈亏(U)旧→新(≤16笔, executor 平仓喂入),
	//   闸按窗口取均值; nil/短于窗口 = 样本不足 fail-open。
	RecentPnls []float64
	// [10-22 招二形态闸 longRegimeGate] 各币当日(CST自然日)累计已实现亏损(U, 只累负, 盈利不清零)。
	//   来源 executor.CoinDayLossU(); nil 或缺币 = 当日无亏损/无数据 → 闸 fail-open。
	//   闸内部再除以 Equity 换算成"占权益百分比"与阈值比较, 避免两处口径漂移。
	SymDayLossU map[string]float64
}

// Gate 纯函数门: 不做 IO
type Gate interface {
	Name() string
	Enabled() bool
	Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string)
}

// Config 门开关 (来自 config.flex.json)。false=关闭该门(跳过/放行), 与 Pipeline 语义一致.
//
//	[P1-D4 2026-10-10] json tag 与 config.Flex.Gates 严格同键(_on 族是 config.flex.json 真键):
//	错配(btc_up_pause_short/loss_cooldown/chase_short)曾使同一 json 直接反序列化到本结构体时三门全灭。
//	双端解码一致性由 internal/config TestRiskConfigGatesDualDecode 钉死。
type Config struct {
	SideLock                bool    `json:"side_lock"` // false=跳过侧锁(不全拒); 默认 true
	ConflictDrop            bool    `json:"conflict_drop"`
	Session                 bool    `json:"session"`
	SessionBuy              string  `json:"session_buy"`  // "6-23"
	SessionSell             string  `json:"session_sell"` // "0-24"
	BtcUpPauseShort         bool    `json:"btc_up_pause_short_on"`
	BtcUpPausePct           float64 `json:"btc_up_pause_pct"`
	LossCooldown            bool    `json:"loss_cooldown_on"`
	LossN                   int     `json:"loss_n"`     // [P1-D3 仅文档] 死键, 闸不读; 生效值=executor env LOSS_STREAK_N(默认2)
	LossBars                int     `json:"loss_bars"`  // [P1-D3 仅文档] 死键, 闸不读; 生效值=executor env CD_H(默认24h≈288根5m)
	VolGateK                float64 `json:"vol_gate_k"` // 0=off
	ChaseShort              bool    `json:"chase_short_on"`
	ChaseShortPct           float64 `json:"chase_short_pct"`
	BtcDayLongOn            bool    `json:"btc_day_long_on"`             // [A方案] 只在 BTC 当日涨时开多
	MaxLongPos              int     `json:"max_long_pos"`                // [A方案] 多单床位上限; 0=不限
	UsOpenBlock             string  `json:"us_open_block"`               // [美盘开盘闸] "21:20-23:00" 北京多空全禁, ""=off
	NightMom24Hours         string  `json:"night_mom24_hours"`           // [night_mom24] 夜段拉盘币禁空时段 "23:00-06:00"
	NightMom24Pct           float64 `json:"night_mom24_pct"`             // 24h涨幅>该值禁空; 0=off
	UsOpenStockBlock        string  `json:"us_open_stock_block"`         // [10-07] 美股代币时段禁开(多空全禁) "21:20-23:00"
	UsOpenStockBlockSummer  string  `json:"us_open_stock_block_summer"`  // [2026-10-11 美股放开] 美股币夏令禁开窗(优先于 UsOpenStockBlock), DST自动
	UsOpenStockBlockWinter  string  `json:"us_open_stock_block_winter"`  // 美股币冬令禁开窗(美股22:30开→22:20收工)
	UsOpenStockBlockWeekend string  `json:"us_open_stock_block_weekend"` // 美股币周末窗(美股休市, 21:20-23:00可放)
	StockPanicBreadthPct    float64 `json:"stock_panic_breadth_pct"`     // [灾难闸 2026-10-11] 带拒模式=毒带上沿; 单点模式(无low)= >该值禁空; 0=off
	StockPanicBreadthLowPct float64 `json:"stock_panic_breadth_low_pct"` // [灾难闸 2026-10-19 带拒] 毒带下沿: 只禁(low,pct]带, 两头放行; 0=旧单点模式
	ShortTopProxPct         float64 `json:"short_top_prox_pct"`          // [贴顶禁空 2026-10-12] 距24h高点<该值(小数)禁空; 0=off
	ShortPumpMom24Pct       float64 `json:"short_pump_mom24_pct"`        // [拉盘禁空 2026-10-21] 全天: 24h涨幅>(%)禁开空(只拦空); 0=off
	ShortBlockHours         string  `json:"short_block_hours"`           // [空单时段禁开 2026-10-21] "HH:MM-HH:MM[,..]"该窗禁开空(只拦空); ""=off
	DailyLossHaltPct        float64 `json:"daily_loss_halt_pct"`         // [日亏熔断 2026-10-12] 当日已实现亏损<=-该%×权益 → 多空禁开新仓至次日0点(CST); 0=off
	ShortDynOn              bool    `json:"short_dyn_on"`                // [动态空闸 2026-10-15] 滚动战绩转负→空单并发收至 ShortDynCap; false=off
	ShortDynCap             int     `json:"short_dyn_cap"`               // 收紧时空单并发上限; 0=off
	ShortDynWindow          int     `json:"short_dyn_window"`            // 滚动窗笔数(最近N笔已实现盈亏均值<0触发); 0=off
	LongStockBlock          bool    `json:"long_stock_block"`            // [多单禁美股 2026-10-12] 美股代币禁开多(只拦多, 空单零影响); 默认 true
	UsOpenBlockSummer       string  `json:"us_open_block_summer"`        // [10-08] 夏令晚间闸 "21:20-06:00"
	UsOpenBlockWinter       string  `json:"us_open_block_winter"`        // 冬令晚间闸 "22:20-06:00"(美股22:30开)
	UsOpenBlockWeekend      string  `json:"us_open_block_weekend"`       // [10-09] 周末窗 "23:00-06:00"(美股休市)
	// [振幅闸 2026-10-23] 入场 bar 振幅 (H-L)/C < AmpMinPct% 禁开(多空都拦)
	AmpMinOn  bool    `json:"amp_min_on"`
	AmpMinPct float64 `json:"amp_min_pct"`
	// [做多追高四闸 2026-10-22] 只拦多单(IOST 事故画像), 空单零影响
	LongMomOn bool `json:"long_mom_on"` // 总开关
	// [10-22 山寨阴跌闸] 只拦多: 本币6h跌>LongCrashPct 且 |BTC6h|<LongBtcCalmPct (BTC横盘=山寨阴跌)
	LongCrashOn    bool    `json:"long_crash_on"`
	LongCrashPct   float64 `json:"long_crash_pct"`
	LongBtcCalmPct float64 `json:"long_btc_calm_pct"`
	// [10-22 招二形态闸 longRegimeGate] 只在震荡市(BTC 日线 ER(3日)<=LongERThr)启用:
	//   本币当日累计亏损 >= 权益的 LongDayLossPct% → 该币当日禁开多(只 lr_long)。
	//   回测(3675笔, 真实成本): 固定off +785.0%/+21.36bp → ER3<=0.35+日限4% +892.2%/+25.10bp
	//   早段 +23.24→+26.32 / 晚段 +10.59→+18.15 两时代同向; 邻域 2%~6% 全 +862~+904。
	//   空单侧反证: 固定off 最好, 任何切换版 -12% 以上, 故只作用于 lr_long。
	LongRegimeOn   bool    `json:"long_regime_on"`
	LongERThr      float64 `json:"long_er_thr"`       // 形态阈值: ER<=此值=震荡市(回测 0.35)
	LongDayLossPct float64 `json:"long_day_loss_pct"` // 单币日累计亏损占权益%上限(回测 4.0)
	LongM5dMaxPct  float64 `json:"long_m5d_max_pct"`  // 5日(1440根5m)涨幅>该%禁多; 0=off
	LongAtrMaxPct  float64 `json:"long_atr_max_pct"`  // ATR14%>该值禁多; 0=off
	LongM1dLoPct   float64 `json:"long_m1d_band_lo"`  // 24h涨幅落在[lo,hi)禁多; lo<=0=off
	LongM1dHiPct   float64 `json:"long_m1d_band_hi"`
	LongM6hMaxPct  float64 `json:"long_m6h_max_pct"` // 6h(72根5m)涨幅>该%禁多; 0=off
}

// Default 现役对齐默认: G4/G5 ON, G3/G6/G7 OFF (回测证据见 spec)
func Default() Config {
	return Config{
		SideLock: true, ConflictDrop: true,
		Session: false, SessionBuy: "6-23", SessionSell: "0-24",
		BtcUpPauseShort: true, BtcUpPausePct: 2.0,
		LossCooldown: true, LossN: 2, LossBars: 288, // LossN/LossBars 仅文档(见 Config 字段注释)
		VolGateK: 0, ChaseShort: true, ChaseShortPct: 20,
		LongStockBlock: true, // [多单禁美股 2026-10-12] 美股币多单3年-242%, 默认禁
	}
}

// Pipeline 固定顺序
type Pipeline struct {
	cfg   Config
	gates []Gate
}

func NewPipeline(cfg Config) *Pipeline {
	p := &Pipeline{cfg: cfg}
	p.gates = []Gate{
		dailyLossHaltGate{pct: cfg.DailyLossHaltPct},                                          // [日亏熔断 2026-10-12] 账户级熔断最先拦(多空全禁开新仓)
		shortDynCapGate{on: cfg.ShortDynOn, cap: cfg.ShortDynCap, window: cfg.ShortDynWindow}, // [动态空闸 2026-10-15] 坏时段扎堆限流(2年回测+599→+940)
		sideLockGate{on: cfg.SideLock},
		conflictGate{on: cfg.ConflictDrop},
		sessionGate{on: cfg.Session, buy: cfg.SessionBuy, sell: cfg.SessionSell},
		btcUpPauseShortGate{on: cfg.BtcUpPauseShort, pct: cfg.BtcUpPausePct},
		btcDayLongGate{on: cfg.BtcDayLongOn},                               // [A方案] 多单只在BTC涨日(回测判赢格)
		maxLongPosGate{max: cfg.MaxLongPos},                                // [A方案] 多单床位(保空单床位)
		lossCooldownGate{on: cfg.LossCooldown},                             // [P1-D3] n/bars 死字段已删; 生效值=executor env LOSS_STREAK_N/CD_H
		usOpenBlockGate{spec: cfg.UsOpenBlock},                             // [2026-10-06 美盘开盘闸] 21:20-23:00 多空全禁
		nightMom24Gate{hours: cfg.NightMom24Hours, pct: cfg.NightMom24Pct}, // [10-07] 夜段拉盘币禁空
		shortTopProxGate{pct: cfg.ShortTopProxPct},                         // [贴顶禁空 2026-10-12] 贴24h高点<1%禁空(只拦空)
		shortPumpMom24Gate{pct: cfg.ShortPumpMom24Pct},                     // [拉盘禁空 2026-10-21] 全天24h涨幅>45%禁空(只拦空; DOOD 3连损-119U画像)
		shortHourBlockGate{spec: cfg.ShortBlockHours},                      // [空单时段禁开 2026-10-21] 06:00-07:00禁开空(45天真账06时空单-112U; 只拦空)
		longStockBlockGate{on: cfg.LongStockBlock},                         // [多单禁美股 2026-10-12] 美股代币禁开多(只拦多)
		longMomGate{on: cfg.LongMomOn, m5dMax: cfg.LongM5dMaxPct, atrMax: cfg.LongAtrMaxPct,
			m1dLo: cfg.LongM1dLoPct, m1dHi: cfg.LongM1dHiPct, m6hMax: cfg.LongM6hMaxPct}, // [做多追高四闸 2026-10-22] 只拦多(IOST 单币瀑布画像)
		ampGate{on: cfg.AmpMinOn, minPct: cfg.AmpMinPct}, // [振幅闸 2026-10-23] 入场bar振幅<阈值禁开(多空都拦; 三段验证过)
		// [10-22] 山寨阴跌闸: 本币6h跌>阈值 且 BTC6h横盘 -> 禁多(回测 +197.2%->+332.1%, 拦单均笔-18.6bp)
		longCrashGate{on: cfg.LongCrashOn, crashPct: cfg.LongCrashPct, btcCalmPct: cfg.LongBtcCalmPct},                                                                 // 只拦 SideBuy
		longRegimeGate{on: cfg.LongRegimeOn, erThr: cfg.LongERThr, lossPct: cfg.LongDayLossPct},                                                                        // [10-22 招二] 只拦 lr_long 多单
		stockTokenBlockGate{hours: cfg.UsOpenStockBlock, summer: cfg.UsOpenStockBlockSummer, winter: cfg.UsOpenStockBlockWinter, weekend: cfg.UsOpenStockBlockWeekend}, // [10-07/10-11] 美股币时段闸(夏/冬令/周末自动)
		stockPanicGate{pct: cfg.StockPanicBreadthPct, lowPct: cfg.StockPanicBreadthLowPct},                                                                             // [灾难闸 2026-10-11] 美股币板块普涨禁空 [10-19 带拒60-70%]
		usOpenDstGate{summer: cfg.UsOpenBlockSummer, winter: cfg.UsOpenBlockWinter, weekend: cfg.UsOpenBlockWeekend},                                                   // [10-08] 冬夏令+周末自动晚间闸
		// vol/chase 默认配置控制, 实现见 gate_optional.go
		volGateKGate{k: cfg.VolGateK},
		chaseShortGate{on: cfg.ChaseShort, pct: cfg.ChaseShortPct},
	}
	return p
}

// DailyLossHaltPct [日亏熔断 2026-10-12] 熔断阈值(%, 0=off)透传。
// engine 的触发判定(状态转移/落盘/触发瞬间log)必须与闸同源读此值, 禁止再开第二配置通道 ——
// 双源不一致 = 触发线与拦截线漂移(双结构体教训同款)。
func (p *Pipeline) DailyLossHaltPct() float64 { return p.cfg.DailyLossHaltPct }

// Check 依次过门; 返回 (allow, first-block-reason)
// 任一门 Enabled()=false 时跳过该门(放行), 与 side_lock=false 语义一致.
func (p *Pipeline) Check(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx, conflict bool) (bool, string) {
	if sig == nil {
		return false, "nil"
	}
	if st == nil {
		st = &PortfolioState{}
	}
	// conflictGate 需要外部告知是否多空同响; 经 st.Conflict 走 Allow(), 不做类型断言旁路
	stc := *st
	stc.Conflict = conflict
	for _, g := range p.gates {
		if !g.Enabled() {
			continue
		}
		ok, reason := g.Allow(sig, &stc, ctx)
		if !ok {
			return false, g.Name() + ": " + reason
		}
	}
	return true, ""
}

// CheckAll [10-23] 不短路评估全部门, 仅日志诊断用(控制流仍走 Check=第一条拒绝即返回)。
// 各门 Allow 均为只读判断(只读 sig/st/ctx), 重复调用不改变状态。
// 用途: 区分"仅差时段"与"本来就被别的闸拦" —— 前者是用户唯一想看的清单。
func (p *Pipeline) CheckAll(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx, conflict bool) []string {
	if sig == nil {
		return []string{"nil"}
	}
	if st == nil {
		st = &PortfolioState{}
	}
	stc := *st
	stc.Conflict = conflict
	out := make([]string, 0, 4)
	for _, g := range p.gates {
		if !g.Enabled() {
			continue
		}
		if ok, reason := g.Allow(sig, &stc, ctx); !ok {
			out = append(out, g.Name()+": "+reason)
		}
	}
	return out
}

type sideLockGate struct{ on bool }

func (g sideLockGate) Name() string  { return "side_lock" }
func (g sideLockGate) Enabled() bool { return g.on }
func (g sideLockGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	// NewSignal 已锁; 此处再拦一次
	switch sig.Strategy {
	case "lr_short":
		if sig.Side != contract.SideSell {
			return false, "lr_short cannot buy"
		}
	case "lgb_long", "lgb_long_r12":
		if sig.Side != contract.SideBuy {
			return false, sig.Strategy + " cannot sell"
		}
	}
	return true, ""
}

type conflictGate struct{ on bool }

func (g conflictGate) Name() string  { return "conflict_drop" }
func (g conflictGate) Enabled() bool { return g.on }
func (g conflictGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if st != nil && st.Conflict {
		return false, "long+short same symbol"
	}
	return true, ""
}
