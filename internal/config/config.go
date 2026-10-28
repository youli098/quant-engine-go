// Package config — config.flex.json 唯一源
package config

import (
	"encoding/json"
	"log"
	"os"
	"sort"

	"quant-engine/internal/portfolio"
	"quant-engine/internal/risk"
)

type Exec struct {
	SLAtr      float64 `json:"sl_atr"`
	SLCapPct   float64 `json:"sl_cap_pct"`
	TPAtr      float64 `json:"tp_atr"`
	MaxHoldMin int     `json:"hold_min"`
	// CooldownMin [10-29 extreme_dip_long] 同币事件去重窗口(分钟)。仅该策略读取, 0=默认240。
	CooldownMin int `json:"cooldown_min"`
}

type Strat struct {
	Enabled bool   `json:"enabled"`
	Model   string `json:"model"`
	// BlendPack [2026-10-27] 可选集成包路径(v4, 14维); 空=只用 Model 单模型
	BlendPack string  `json:"blend_pack"`
	Side      string  `json:"side"`
	Thr       float64 `json:"thr"`
	// ThrHi [A方案 2026-10-01] 多单分数带上限: thr <= p < thr_hi 才开多 (0.85-0.90带=赚钱带,
	//   拒 0.90+ 狂热尾巴)。0=无上限。仅 lgb_long_r12 使用。
	ThrHi float64 `json:"thr_hi"`
	// ThrUp [S3 2026-10-01] 双涨(BTC30d涨 且 本币30d涨)空单门槛; 0=双涨全禁(T4)。
	//   [P2-11 口径刷新] 现役0.30=与基准同(E55终审取消涨段收紧), 双涨仅禁急跌放宽(双涨段不走 thr_strong=0.35);
	//   旧注释"现役0.15(conf>0.85)"是 0.15 时代口径, 已作废。出线含边界 p<=ThrUp。
	//   [真话] 不是"BTC涨段禁空"(硬禁已删), 非双涨/趋势未知走基准 thr。
	ThrUp float64 `json:"thr_up"`
	// ThrStrong G1: 急跌段(池24h<-1%)放宽门槛 (p <= ThrStrong → sell, 含边界, conf>=0.65)。0=关闭。
	ThrStrong float64 `json:"thr_strong"`
	// Pool [10-29 extreme_dip_long] 策略专属币池白名单(裸名或全名均可)。
	//   仅 extreme_dip_long 读取; 其他策略留空即零影响。空池 = 该策略永不生效(fail-closed)。
	Pool []string `json:"pool"`
	Exec Exec     `json:"exec"`
}

type Account struct {
	MaxPos      int     `json:"max_pos"`
	Leverage    float64 `json:"leverage"`
	StakePct    float64 `json:"stake_pct"`
	CostBp      float64 `json:"cost_bp"`
	MinMargin   float64 `json:"min_margin"`
	MinNotional float64 `json:"min_notional"`
}

// Gates [P1-D4] json tag 与 risk.Config 严格同键 (config.flex.json gates 真键 = _on 族);
//
//	双端解码一致性测试要求: 同一 json 解到两结构体, 逐字段必须相等。
type Gates struct {
	SideLock                bool    `json:"side_lock"`
	ConflictDrop            bool    `json:"conflict_drop"`
	Session                 bool    `json:"session"`
	SessionBuy              string  `json:"session_buy"`  // [P1-D4] 与 risk.Config 同键; 缺省 Risk() 落回 "6-23"
	SessionSell             string  `json:"session_sell"` // 同上, 缺省落回 "0-24"
	BtcUpPauseOn            bool    `json:"btc_up_pause_short_on"`
	BtcUpPausePct           float64 `json:"btc_up_pause_pct"`
	LossCooldownOn          bool    `json:"loss_cooldown_on"`
	LossN                   int     `json:"loss_n"`    // [P1-D3 仅文档] 死键: 闸不读; 生效值=executor env LOSS_STREAK_N(默认2)
	LossBars                int     `json:"loss_bars"` // [P1-D3 仅文档] 死键: 闸不读; 生效值=executor env CD_H(默认24h)
	VolGateK                float64 `json:"vol_gate_k"`
	ChaseShortOn            bool    `json:"chase_short_on"`
	ChaseShortPct           float64 `json:"chase_short_pct"`
	BtcDayLongOn            bool    `json:"btc_day_long_on"`   // [A方案] 多单只在BTC当日涨时开
	MaxLongPos              int     `json:"max_long_pos"`      // [A方案] 多单床位上限; 0=不限
	UsOpenBlock             string  `json:"us_open_block"`     // [美盘开盘闸] "21:20-23:00" 北京多空全禁, ""=off
	NightMom24Hours         string  `json:"night_mom24_hours"` // [night_mom24] 夜段拉盘币禁空时段
	NightMom24Pct           float64 `json:"night_mom24_pct"`   // 24h涨幅>该值夜段禁空; 0=off
	UsOpenStockBlock        string  `json:"us_open_stock_block"`
	UsOpenStockBlockSummer  string  `json:"us_open_stock_block_summer"`
	UsOpenStockBlockWinter  string  `json:"us_open_stock_block_winter"`
	UsOpenStockBlockWeekend string  `json:"us_open_stock_block_weekend"`
	StockPanicBreadthPct    float64 `json:"stock_panic_breadth_pct"`     // [灾难闸] 带拒模式=毒带上沿(60-70%带禁); 0=off
	StockPanicBreadthLowPct float64 `json:"stock_panic_breadth_low_pct"` // [灾难闸 10-19 带拒] 毒带下沿; 0=旧单点模式
	ShortTopProxPct         float64 `json:"short_top_prox_pct"`          // [贴顶禁空 2026-10-12] 距24h高点<该值(小数)禁空; 0=off
	ShortPumpMom24Pct       float64 `json:"short_pump_mom24_pct"`        // [拉盘禁空 2026-10-21] 全天24h涨幅>(%)禁开空(只拦空); 0=off
	ShortBlockHours         string  `json:"short_block_hours"`           // [空单时段禁开 2026-10-21] "HH:MM-HH:MM"该窗禁开空(只拦空); ""=off
	DailyLossHaltPct        float64 `json:"daily_loss_halt_pct"`         // [日亏熔断 2026-10-12] 当日亏损<=-该%×权益熔断开新仓至次日0点; 0=off
	ShortDynOn              bool    `json:"short_dyn_on"`                // [动态空闸 2026-10-15] 滚动战绩转负→空单并发收至 ShortDynCap
	ShortDynCap             int     `json:"short_dyn_cap"`               // 收紧时空单并发上限; 0=off
	ShortDynWindow          int     `json:"short_dyn_window"`            // 滚动窗笔数; 0=off
	LongStockBlock          bool    `json:"long_stock_block"`            // [多单禁美股 2026-10-12] 美股代币禁开多(只拦多, 空单零影响); 默认 true
	UsOpenBlockSummer       string  `json:"us_open_block_summer"`
	UsOpenBlockWinter       string  `json:"us_open_block_winter"`  // 冬令晚间闸
	UsOpenBlockWeekend      string  `json:"us_open_block_weekend"` // 周末窗
	// [振幅闸 2026-10-23] 入场 bar 振幅 (H-L)/C < AmpMinPct% 禁开(多空都拦)
	AmpMinOn  bool    `json:"amp_min_on"`
	AmpMinPct float64 `json:"amp_min_pct"`
	// [做多追高四闸 2026-10-22] 只拦多单(IOST 事故画像), 空单零影响
	LongMomOn bool `json:"long_mom_on"`
	// [10-22 山寨阴跌闸] 本币 6h 跌 > LongCrashPct 且 |BTC 6h| < LongBtcCalmPct → 禁多
	LongCrashOn    bool    `json:"long_crash_on"`
	LongCrashPct   float64 `json:"long_crash_pct"`
	LongBtcCalmPct float64 `json:"long_btc_calm_pct"`
	// [10-22 招二形态闸] 市场形态识别(BTC 日线 ER(3日)) + 单币日累计亏损禁开(只 lr_long)
	LongRegimeOn   bool    `json:"long_regime_on"`
	LongERThr      float64 `json:"long_er_thr"`
	LongDayLossPct float64 `json:"long_day_loss_pct"`
	LongM5dMaxPct  float64 `json:"long_m5d_max_pct"`
	LongAtrMaxPct  float64 `json:"long_atr_max_pct"`
	LongM1dLoPct   float64 `json:"long_m1d_band_lo"`
	LongM1dHiPct   float64 `json:"long_m1d_band_hi"`
	LongM6hMaxPct  float64 `json:"long_m6h_max_pct"`
}

type Flex struct {
	Account    Account          `json:"account"`
	Strategies map[string]Strat `json:"strategies"`
	Gates      Gates            `json:"gates"`
}

func Load(path string) (*Flex, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f Flex
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	// [P1-D2] 启动期窗口串校验: 任一段解析失败(全角冒号/en-dash 等) = 对应闸 fail-closed(禁开),
	//   这里红字告警。旧行为=坏段被静默跳过, 整窗死亡 fail-open。
	if bad := risk.ValidateWindowSpecs(f.Risk()); len(bad) > 0 {
		keys := make([]string, 0, len(bad))
		for k := range bad {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			log.Printf("\x1b[1;31m[红字告警][风控窗口串] %s = %q 无法解析 — 对应闸已 fail-closed(禁开), 请修复 config.flex.json\x1b[0m", k, bad[k])
		}
	}
	// [贴顶禁空/日亏熔断 2026-10-12] 数值型闸配置校验: 负值=笔误红字(闸按 0=off 关闭), 0=off 合法不报。
	if bad := risk.ValidateGateNums(f.Risk()); len(bad) > 0 {
		keys := make([]string, 0, len(bad))
		for k := range bad {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			log.Printf("\x1b[1;31m[红字告警][风控数值配置] %s = %q 为负值(语义未定义), 对应闸按 0=off 关闭 — 请修复 config.flex.json\x1b[0m", k, bad[k])
		}
	}
	return &f, nil
}

func (f *Flex) Portfolio() portfolio.Config {
	return portfolio.Config{
		MaxPos: f.Account.MaxPos, MinMargin: f.Account.MinMargin,
		MinNotional: f.Account.MinNotional, PerPosFloor: 1.5,
	}
}

// Risk [P1-D4] 与直接反序列化 gates json 到 risk.Config 必须逐字段一致 (双端解码测试钉死);
//
//	仅 session 窗口在缺键时落回现役口径 "6-23"/"0-24"。
func (f *Flex) Risk() risk.Config {
	rc := risk.Config{
		SideLock: f.Gates.SideLock, ConflictDrop: f.Gates.ConflictDrop,
		Session: f.Gates.Session, SessionBuy: f.Gates.SessionBuy, SessionSell: f.Gates.SessionSell,
		BtcUpPauseShort: f.Gates.BtcUpPauseOn, BtcUpPausePct: f.Gates.BtcUpPausePct,
		LossCooldown: f.Gates.LossCooldownOn, LossN: f.Gates.LossN, LossBars: f.Gates.LossBars,
		VolGateK:   f.Gates.VolGateK,
		ChaseShort: f.Gates.ChaseShortOn, ChaseShortPct: f.Gates.ChaseShortPct,
		BtcDayLongOn: f.Gates.BtcDayLongOn, MaxLongPos: f.Gates.MaxLongPos,
		UsOpenBlock:             f.Gates.UsOpenBlock,
		NightMom24Hours:         f.Gates.NightMom24Hours,
		NightMom24Pct:           f.Gates.NightMom24Pct,
		UsOpenStockBlock:        f.Gates.UsOpenStockBlock,
		UsOpenStockBlockSummer:  f.Gates.UsOpenStockBlockSummer,
		UsOpenStockBlockWinter:  f.Gates.UsOpenStockBlockWinter,
		UsOpenStockBlockWeekend: f.Gates.UsOpenStockBlockWeekend,
		StockPanicBreadthPct:    f.Gates.StockPanicBreadthPct, StockPanicBreadthLowPct: f.Gates.StockPanicBreadthLowPct,
		ShortTopProxPct:   f.Gates.ShortTopProxPct,
		ShortPumpMom24Pct: f.Gates.ShortPumpMom24Pct,
		ShortBlockHours:   f.Gates.ShortBlockHours,
		DailyLossHaltPct:  f.Gates.DailyLossHaltPct,
		ShortDynOn:        f.Gates.ShortDynOn, ShortDynCap: f.Gates.ShortDynCap, ShortDynWindow: f.Gates.ShortDynWindow,
		LongStockBlock:     f.Gates.LongStockBlock,
		UsOpenBlockSummer:  f.Gates.UsOpenBlockSummer,
		UsOpenBlockWinter:  f.Gates.UsOpenBlockWinter,
		UsOpenBlockWeekend: f.Gates.UsOpenBlockWeekend,
		// [做多追高四闸 2026-10-22] 双结构体同键映射(dualdecode_test 钉死逐字段一致)
		AmpMinOn:       f.Gates.AmpMinOn,
		AmpMinPct:      f.Gates.AmpMinPct,
		LongMomOn:      f.Gates.LongMomOn,
		LongCrashOn:    f.Gates.LongCrashOn,
		LongCrashPct:   f.Gates.LongCrashPct,
		LongBtcCalmPct: f.Gates.LongBtcCalmPct,
		LongRegimeOn:   f.Gates.LongRegimeOn,
		LongERThr:      f.Gates.LongERThr,
		LongDayLossPct: f.Gates.LongDayLossPct,
		LongM5dMaxPct:  f.Gates.LongM5dMaxPct,
		LongAtrMaxPct:  f.Gates.LongAtrMaxPct,
		LongM1dLoPct:   f.Gates.LongM1dLoPct,
		LongM1dHiPct:   f.Gates.LongM1dHiPct,
		LongM6hMaxPct:  f.Gates.LongM6hMaxPct,
	}
	if rc.SessionBuy == "" {
		rc.SessionBuy = "6-23"
	}
	if rc.SessionSell == "" {
		rc.SessionSell = "0-24"
	}
	return rc
}
