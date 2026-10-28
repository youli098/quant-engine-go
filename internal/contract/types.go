// Package contract — 统一信号与策略契约 (architecture-flex S2.2)
package contract

import (
	"fmt"
	"strings"
)

type Side string

const (
	SideBuy  Side = "buy"
	SideSell Side = "sell"
)

// ExecParams 本策略执行意图 (由策略声明, Portfolio/Executor 采用)
type ExecParams struct {
	SLAtr      float64 `json:"sl_atr"`
	SLCapPct   float64 `json:"sl_cap_pct"`
	TPAtr      float64 `json:"tp_atr"`
	MaxHoldMin int     `json:"max_hold_min"`
	StakePct   float64 `json:"stake_pct"`
	MaxPosHint int     `json:"max_pos_hint"` // 0=用全局槽
}

// Signal 统一出口; Side 在构造时锁死
type Signal struct {
	Symbol   string
	Side     Side
	Score    float64
	Exec     ExecParams
	Strategy string
	Reason   string
	Ts       int64
	Price    float64
}

// strategySideOf 按 strategy 名固定合法侧 (分侧铁律).
// 显式表优先, 其后按命名约定 *_long→buy / *_short→sell; 未知策略返回 ok=false.
func strategySideOf(strategy string) (Side, bool) {
	switch strategy {
	case "lgb_long", "lgb_long_r12":
		return SideBuy, true
	case "lr_short":
		return SideSell, true
	}
	if strings.HasSuffix(strategy, "_long") {
		return SideBuy, true
	}
	if strings.HasSuffix(strategy, "_short") {
		return SideSell, true
	}
	return "", false
}

// NewSignal 串侧锁: 合法侧由 strategy 名决定, 不信任调用方传入的 strategySide.
// [审计#12] 原实现只比对 side==strategySide, 调用方谎报 strategySide 即可绕过。
func NewSignal(strategy string, strategySide Side, symbol string, side Side, score float64, exec ExecParams, reason string, ts int64, price float64) (*Signal, error) {
	if side != SideBuy && side != SideSell {
		return nil, fmt.Errorf("invalid side %q", side)
	}
	if locked, ok := strategySideOf(strategy); ok {
		// 策略名锁死合法侧: side 必须吻合, 调用方声明的 strategySide 也不得与之矛盾
		if side != locked {
			return nil, fmt.Errorf("side-lock: strategy %s may only %s, got %s", strategy, locked, side)
		}
		if strategySide != "" && strategySide != locked {
			return nil, fmt.Errorf("side-lock: strategy %s declared %s but name locks %s", strategy, strategySide, locked)
		}
	} else if side != strategySide {
		return nil, fmt.Errorf("side-lock: strategy %s may only %s, got %s", strategy, strategySide, side)
	}
	if symbol == "" {
		return nil, fmt.Errorf("empty symbol")
	}
	if score < 0 || score > 1 {
		return nil, fmt.Errorf("score out of range: %v", score)
	}
	return &Signal{
		Symbol: symbol, Side: side, Score: score,
		Exec: exec, Strategy: strategy, Reason: reason, Ts: ts, Price: price,
	}, nil
}

// MarketCtx 策略评估上下文 (只读)
type MarketCtx struct {
	Symbol  string
	NowMs   int64
	C5m     []OHLC
	C1H     []OHLC
	C4H     []OHLC
	PoolMom [3]float64
	// PoolRet24h 全池过去24h收益中位数 (trailing, 无未来函数)。
	// 质量包双门槛的 regime 输入: >0=涨regime。engine/v2_bridge.go 灌入。
	PoolRet24h float64
	// Btc30dChg BTC 30天趋势 (最近【已完成】日线收盘 vs 30日前, 严格因果)。
	//   >0=涨段: 多头放行前置条件 (g1LongBlock ②)。
	//   [真话] 空头【不】硬禁 —— "G1 涨段空头禁开"已删, 照抄即架空 U2/E24 涨段放行;
	//   空头方向性裁判 = lr_short.pickThr 双涨(BTC30d涨 且 本币30d涨)收紧 thrUp。
	// Btc30dOK=false = 未知(预热/API失败): 多头 fail-closed, 空头 fail-open。
	Btc30dChg float64
	Btc30dOK  bool
	// Btc6hPct BTC 6h 涨跌幅(百分点, 最近已收盘 5m bar 对 72 根前) [10-22 山寨阴跌闸]。
	//   与 momPct(C5m,72) 同口径(百分点), 由 engine/btc_trend.go refreshBtc6h 灌入。
	//   Btc6hOK=false = 未知(预热/拉取失败) → longCrashGate fail-open(不拦), 与 StockBreadthOK 同惯例。
	Btc6hPct float64
	Btc6hOK  bool
	// Btc24hPct BTC 24h 涨跌幅(百分点, 最近【已完成】5m bar 对 288 根前) [10-29 extreme_dip_long]。
	//   用途: 极端崩盘接刀做多的唯一触发条件 (<= -8.0 才开多)。
	//   Btc24hOK=false = 未知(预热/拉取失败) → 该策略 fail-closed 不出单
	//   (低频高置信形态, 宁可错过一次崩盘也不在数据盲区接刀)。
	Btc24hPct float64
	Btc24hOK  bool
	// BtcER3 BTC 日线 Kaufman 趋势效率比 ER(3日), 0~1 [10-22 招二形态闸 longRegimeGate]。
	//   口径: |C_t - C_{t-3}| / Σ|日间变动|, 只用【已收盘】日线(OKX GetCandles 丢未收盘 bar)。
	//   高 = 单边趋势(走得直); 低 = 来回震荡(走了很多路但净位移≈0)。
	//   ER(1日) 数学恒等 1、ER(2日)≈0.99, 故 3 日是可用最短窗口(滞后 3 天=指标下限)。
	// BtcER3OK=false = 未知(预热/拉取失败) → longRegimeGate fail-open(不启用该规则)。
	BtcER3   float64
	BtcER3OK bool
	// StockBreadth24h 美股币板块24h上涨占比 [灾难闸 2026-10-11] (engine/stock_breadth.go 灌入,
	//   口径=有效对中 close[t]>close[t-288] 的美股币占比)。>阈值=板块集体拉爆,美股币空单禁开。
	// StockBreadthOK=false=未知(预热): 空头侧 fail-open(与 Btc30dOK 同惯例)。
	StockBreadth24h float64
	StockBreadthOK  bool
	// Coin30dChg 本币30天趋势 (同口径)。[S3] 空单裁判=BTC涨 且 本币涨 才收紧 (双涨)。
	// Coin30dOK=false → fail-open (按非涨处理, 不收紧)。
	Coin30dChg float64
	Coin30dOK  bool
	Price      float64
	// Backtest [P0-D1 2026-10-10] 回测标记: internal/sim.RunDual 置 true, 时间窗闸用 NowMs(历史 bar 时刻)判窗,
	//   保证回测可复现; 实盘(零值 false)时间窗闸改用墙钟 —— NowMs 是最后【已收盘】5m bar 的开盘 ts,
	//   慢 5-10 分钟, 用它判窗=窗口整体右移: 墙钟 23:00-23:04 夜窗/night_mom24 未生效(拉盘币照开空)、
	//   06:00-06:04 误拦、周末会话日归属同歪。
	Backtest bool
}

// OHLC 与 okx.Candle 字段对齐 (避免 internal 依赖 okx 包)
type OHLC struct {
	Ts     int64
	Open   float64
	High   float64
	Low    float64
	Close  float64
	Volume float64
	// QuoteVol 成交额(USDT); 0 表示上游未提供(v4 特征回退到 Volume*Close)
	QuoteVol float64
}

// Strategy 可插拔策略
type Strategy interface {
	Name() string
	Side() Side
	Enabled() bool
	Evaluate(ctx MarketCtx) *Signal // nil=无信号; 禁止发出对侧
	Exec() ExecParams
}
