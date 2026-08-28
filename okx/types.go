package okx

import (
	"encoding/json"
	"strconv"
	"time"
)

// FlexFloat 兼容 OKX 对数值字段的两种返回格式：
//   - 裸 number（如 7.7、-1.4）→ 直接解析
//   - 字符串包裹（如 "7"、"-2"）→ 去引号后解析
// OKX 的 pos 字段历史上反复在 string/number/带小数 之间漂移，
// 用 int64 或带 ,string 的 float64 都会 unmarshal 失败（见 engine.log 大量
// "cannot unmarshal number 7.7 into ... int64"），导致整个持仓同步崩溃。
type FlexFloat float64

func (f *FlexFloat) UnmarshalJSON(b []byte) error {
	// 先试裸 number
	var n float64
	if err := json.Unmarshal(b, &n); err == nil {
		*f = FlexFloat(n)
		return nil
	}
	// 再试字符串包裹（去首尾引号）
	s := string(b)
	s = trimQuotes(s)
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		*f = FlexFloat(v)
		return nil
	}
	// 空/null → 0
	*f = 0
	return nil
}

func trimQuotes(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// MarketData 实时行情数据
type MarketData struct {
	Symbol    string    `json:"symbol"`
	Price     float64   `json:"price"`
	High24h   float64   `json:"high24h"`
	Low24h    float64   `json:"low24h"`
	Vol24h    float64   `json:"vol24h"`
	Timestamp time.Time `json:"timestamp"`
}

// Candle K线数据
type Candle struct {
	Ts     int64   `json:"ts"`
	Open   float64 `json:"open"`
	High   float64 `json:"high"`
	Low    float64 `json:"low"`
	Close  float64 `json:"close"`
	Volume float64 `json:"volume"`
}

// Position 持仓信息
type Position struct {
	Symbol        string  `json:"instId"`
	Side          string  `json:"posSide"`      // long/short/""(净持仓)
	Size          float64 `json:"posSz,string"` // OKX v5 字段名为 posSz；net模式偶发返回null→解析为0
	Pos           FlexFloat `json:"pos"` // OKX对pos字段类型不稳定(string/number/带小数), 用FlexFloat兼容; net模式持仓方向+张数源兜底
	AvgPrice      float64 `json:"avgPx,string"`
	Leverage      float64 `json:"lever,string"`
	LiquidPrice   float64 `json:"liqPx,string"`
	MarkPrice     float64 `json:"markPx,string"`
	UnrealizedPnl float64 `json:"upl,string"`
	Margin        float64 `json:"margin,string"`
	MMR           float64 `json:"mgnRatio,string"` // 维持保证金率
}

// OrderResult 下单结果
//
// ⚠️ OKX v5 交易类接口是双层错误码：
//
//	顶层 code=0 只表示「请求被受理」，单条订单的成败在 data[0].sCode / sMsg。
//	旧定义只有 code/msg（那是顶层字段名），json 解析时 sCode 被静默丢弃 →
//	Code 恒为 ""，拒单(51008保证金不足/51121规格不符/51115/59000)被当成功，
//	executor 照样建本地持仓 → 幽灵仓占死 max_positions，平仓被拒也当已平。
//	2026-08-11 补 SCode/SMsg 并在 client 层校验。
type OrderResult struct {
	OrderID string `json:"ordId"`
	Code    string `json:"code"`
	Msg     string `json:"msg"`
	SCode   string `json:"sCode"` // 订单级错误码，"0"=成功
	SMsg    string `json:"sMsg"`  // 订单级错误信息
}

// AlgoOrderResult OCO/条件单结果（同样是双层错误码，见 OrderResult 注释）
type AlgoOrderResult struct {
	AlgoID string `json:"algoId"`
	Code   string `json:"code"`
	Msg    string `json:"msg"`
	SCode  string `json:"sCode"` // 订单级错误码，"0"=成功
	SMsg   string `json:"sMsg"`  // 订单级错误信息
}

// Fill 成交记录
type Fill struct {
	TradeID   string  `json:"tradeId"`
	OrderID   string  `json:"ordId"`
	Symbol    string  `json:"instId"`
	Side      string  `json:"side"`
	Price     float64 `json:"fillPx,string"`
	Size      float64 `json:"fillSz,string"`
	Fee       float64 `json:"fee,string"`
	Timestamp int64   `json:"ts,string"`
}

// Instrument 交易对规则
type Instrument struct {
	InstID    string  `json:"instId"`
	CtVal     float64 `json:"ctVal,string"` // 合约面值
	CtMult    float64 `json:"ctMult,string"`
	TickSz    float64 `json:"tickSz,string"`   // 价格精度
	LotSz     float64 `json:"lotSz,string"`    // 最小下单量
	MinSz     float64 `json:"minSz,string"`    // 最小下单张数
	MaxLmtSz  float64 `json:"maxLmtSz,string"` // 最大限价单张数
	Lever     float64 `json:"lever,string"`    // 该合约最大杠杆（股票类只有5-20x，超了报59102）
	State     string  `json:"state"`           // live/suspend/preopen/expired，非 live 不可下单
	SettleCcy string  `json:"settleCcy"`
}

// Balance 账户余额
type Balance struct {
	TotalEq float64         `json:"totalEq,string"` // 总权益
	Details []BalanceDetail `json:"details"`
}

// BalanceDetail 币种余额明细
type BalanceDetail struct {
	Ccy      string  `json:"ccy"`
	Eq       float64 `json:"eq,string"`       // 权益
	CashBal  float64 `json:"cashBal,string"`  // 现金余额
	AvailBal float64 `json:"availBal,string"` // 可用余额
}

// FundingRate 资金费率
type FundingRate struct {
	Symbol    string `json:"instId"`
	Rate      string `json:"fundingRate"`
	NextRate  string `json:"nextFundingRate"`
	Timestamp string `json:"fundingTime"`
}

// OpenInterest 持仓量
type OpenInterest struct {
	InstId string `json:"instId"`
	OI     string `json:"oi"`    // 持仓量(张)
	OICcy  string `json:"oiCcy"` // 持仓量(币)
	Ts     string `json:"ts"`    // 时间戳
}
