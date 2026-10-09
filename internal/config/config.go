// Package config — config.flex.json 唯一源
package config

import (
	"encoding/json"
	"os"

	"quant-engine/internal/portfolio"
	"quant-engine/internal/risk"
)

type Exec struct {
	SLAtr      float64 `json:"sl_atr"`
	SLCapPct   float64 `json:"sl_cap_pct"`
	TPAtr      float64 `json:"tp_atr"`
	MaxHoldMin int     `json:"hold_min"`
}

type Strat struct {
	Enabled bool    `json:"enabled"`
	Model   string  `json:"model"`
	Side    string  `json:"side"`
	Thr     float64 `json:"thr"`
	// ThrHi [A方案 2026-10-01] 多单分数带上限: thr <= p < thr_hi 才开多 (0.85-0.90带=赚钱带,
	//   拒 0.90+ 狂热尾巴)。0=无上限。仅 lgb_long_r12 使用。
	ThrHi float64 `json:"thr_hi"`
	// ThrUp [S3 2026-10-01] 双涨(BTC30d涨 且 本币30d涨)空单门槛: p<ThrUp(conf>0.85 严格>, 现役0.15)才放行;
	//   0=双涨全禁(T4)。[真话] 不是"BTC涨段禁空"(硬禁已删), 非双涨/趋势未知走基准 thr。
	ThrUp float64 `json:"thr_up"`
	// ThrStrong G1: 急跌段(池24h<-1%)放宽门槛 (p < ThrStrong → sell, conf>0.65)。0=关闭。
	ThrStrong float64 `json:"thr_strong"`
	Exec      Exec    `json:"exec"`
}

type Account struct {
	MaxPos      int     `json:"max_pos"`
	Leverage    float64 `json:"leverage"`
	StakePct    float64 `json:"stake_pct"`
	CostBp      float64 `json:"cost_bp"`
	MinMargin   float64 `json:"min_margin"`
	MinNotional float64 `json:"min_notional"`
}

type Gates struct {
	SideLock           bool    `json:"side_lock"`
	ConflictDrop       bool    `json:"conflict_drop"`
	Session            bool    `json:"session"`
	BtcUpPauseOn       bool    `json:"btc_up_pause_short_on"`
	BtcUpPausePct      float64 `json:"btc_up_pause_pct"`
	LossCooldownOn     bool    `json:"loss_cooldown_on"`
	LossN              int     `json:"loss_n"`
	LossBars           int     `json:"loss_bars"`
	VolGateK           float64 `json:"vol_gate_k"`
	ChaseShortOn       bool    `json:"chase_short_on"`
	ChaseShortPct      float64 `json:"chase_short_pct"`
	BtcDayLongOn       bool    `json:"btc_day_long_on"`       // [A方案] 多单只在BTC当日涨时开
	MaxLongPos         int     `json:"max_long_pos"`          // [A方案] 多单床位上限; 0=不限
	UsOpenBlock        string  `json:"us_open_block"`         // [美盘开盘闸] "21:20-23:00" 北京多空全禁, ""=off
	NightMom24Hours    string  `json:"night_mom24_hours"`     // [night_mom24] 夜段拉盘币禁空时段
	NightMom24Pct      float64 `json:"night_mom24_pct"`       // 24h涨幅>该值夜段禁空; 0=off
	UsOpenStockBlock   string  `json:"us_open_stock_block"`   // [10-07] 美股代币时段禁开
	UsOpenBlockSummer  string  `json:"us_open_block_summer"`  // [10-08] 夏令晚间闸
	UsOpenBlockWinter  string  `json:"us_open_block_winter"`  // 冬令晚间闸
	UsOpenBlockWeekend string  `json:"us_open_block_weekend"` // 周末窗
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
	return &f, nil
}

func (f *Flex) Portfolio() portfolio.Config {
	return portfolio.Config{
		MaxPos: f.Account.MaxPos, MinMargin: f.Account.MinMargin,
		MinNotional: f.Account.MinNotional, PerPosFloor: 1.5,
	}
}

func (f *Flex) Risk() risk.Config {
	return risk.Config{
		SideLock: f.Gates.SideLock, ConflictDrop: f.Gates.ConflictDrop,
		Session: f.Gates.Session, SessionBuy: "6-23", SessionSell: "0-24",
		BtcUpPauseShort: f.Gates.BtcUpPauseOn, BtcUpPausePct: f.Gates.BtcUpPausePct,
		LossCooldown: f.Gates.LossCooldownOn, LossN: f.Gates.LossN, LossBars: f.Gates.LossBars,
		VolGateK:   f.Gates.VolGateK,
		ChaseShort: f.Gates.ChaseShortOn, ChaseShortPct: f.Gates.ChaseShortPct,
		BtcDayLongOn: f.Gates.BtcDayLongOn, MaxLongPos: f.Gates.MaxLongPos,
		UsOpenBlock:        f.Gates.UsOpenBlock,
		NightMom24Hours:    f.Gates.NightMom24Hours,
		NightMom24Pct:      f.Gates.NightMom24Pct,
		UsOpenStockBlock:   f.Gates.UsOpenStockBlock,
		UsOpenBlockSummer:  f.Gates.UsOpenBlockSummer,
		UsOpenBlockWinter:  f.Gates.UsOpenBlockWinter,
		UsOpenBlockWeekend: f.Gates.UsOpenBlockWeekend,
	}
}
