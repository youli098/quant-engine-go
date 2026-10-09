package okx

import (
	"encoding/json"
	"strconv"
	"strings"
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
	// 空/null → 0；垃圾串也归 0（保持兼容），但记日志便于排查。[审计#54]
	trimmed := strings.TrimSpace(s)
	if trimmed != "" && trimmed != "null" {
		logInfo("types", "[okx][审计#54] FlexFloat 无法解析 %q, 归 0（兼容行为）", string(b))
	}
	*f = 0
	return nil
}

func trimQuotes(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// parseFlex 同时接受裸 number 与 "number"，用于替代脆弱的 `,string` tag。[审计#24/#53]
func parseFlex(raw json.RawMessage) float64 {
	if len(raw) == 0 {
		return 0
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	v, _ := strconv.ParseFloat(strings.Trim(string(raw), `"`), 64)
	return v
}

func rawStr(raw json.RawMessage) string {
	s := strings.Trim(string(raw), `"`)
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
	Symbol string  `json:"instId"`
	Side   string  `json:"posSide"` // long/short/""(净持仓)
	Size   float64 `json:"posSz"`
	// [P0-A2] ⚠️ Size 的 json:"posSz" 是【假字段】: OKX /account/positions 的真字段是
	// pos(带符号), 响应里根本没有 posSz。旧实现 Size 恒 0 → 调用方 p.Size!=0 判活仓
	// 恒 false → 平仓失败被误判已平、删本地记录 → 裸奔。UnmarshalJSON 改解析 raw["pos"]
	// 并保留符号(多头+/空头-); 仅当 pos 缺失时退回 posSz(兼容旧 fixture)。
	Pos           FlexFloat `json:"pos"`      // OKX对pos字段类型不稳定(string/number/带小数), 用FlexFloat兼容; net模式持仓方向+张数源兜底
	AvailPos      float64   `json:"availPos"` // 可平仓张数(OKX availPos), [P2-⑤] 过滤空仓行用
	AvgPrice      float64   `json:"avgPx"`
	Leverage      float64   `json:"lever"`
	LiquidPrice   float64   `json:"liqPx"`
	MarkPrice     float64   `json:"markPx"`
	UnrealizedPnl float64   `json:"upl"`
	Margin        float64   `json:"margin"`
	MMR           float64   `json:"mgnRatio"` // 维持保证金率
}

// UnmarshalJSON [审计#24] 兼容裸数字与字符串数字，防整包解析失败
func (p *Position) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	p.Symbol = rawStr(raw["instId"])
	p.Side = rawStr(raw["posSide"])
	// [P0-A2] Size 改解析真字段 raw["pos"](保留符号)。pos 缺失时退回 posSz 兜底,
	// 防手工构造/旧 fixture 里只有 posSz 的情形归 0。
	if len(raw["pos"]) > 0 {
		p.Size = parseFlex(raw["pos"])
	} else {
		p.Size = parseFlex(raw["posSz"])
	}
	var pf FlexFloat
	if len(raw["pos"]) > 0 {
		_ = pf.UnmarshalJSON(raw["pos"])
	}
	p.Pos = pf
	p.AvailPos = parseFlex(raw["availPos"])
	p.AvgPrice = parseFlex(raw["avgPx"])
	p.Leverage = parseFlex(raw["lever"])
	p.LiquidPrice = parseFlex(raw["liqPx"])
	p.MarkPrice = parseFlex(raw["markPx"])
	p.UnrealizedPnl = parseFlex(raw["upl"])
	p.Margin = parseFlex(raw["margin"])
	p.MMR = parseFlex(raw["mgnRatio"])
	return nil
}

// IsActive [P0-A2] 是否为有效持仓(Size != 0)。Size=带符号张数: 多头为正、空头为负,
// 双向都算活仓。调用方原有的 p.Size != 0 判断与此等价, 无需改动。
func (p Position) IsActive() bool { return p.Size != 0 }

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
	// [P1-④] 成交明细: GET /trade/order 查询订单状态时返回真实值;
	// 下单/撤单响应里 accFillSz="0"、avgPx=""。OKX 数值字段在不同端点时而裸 number
	// 时而字符串, 走自定义 UnmarshalJSON 解析, 不能用 float64 直接吃(会把整包解析打崩)。
	AccFillSz float64 `json:"accFillSz"` // 累计成交数量
	AvgPx     float64 `json:"avgPx"`     // 平均成交价(未成交为空 → 0)
}

// UnmarshalJSON [P1-④] 兼容裸数字与字符串数字, 防 accFillSz/avgPx 格式漂移打崩整包解析
func (o *OrderResult) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	o.OrderID = rawStr(raw["ordId"])
	o.Code = rawStr(raw["code"])
	o.Msg = rawStr(raw["msg"])
	o.SCode = rawStr(raw["sCode"])
	o.SMsg = rawStr(raw["sMsg"])
	o.AccFillSz = parseFlex(raw["accFillSz"])
	o.AvgPx = parseFlex(raw["avgPx"])
	return nil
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
	Price     float64 `json:"fillPx"`
	Size      float64 `json:"fillSz"`
	Fee       float64 `json:"fee"`
	Timestamp int64   `json:"ts"`
}

// UnmarshalJSON [审计#24] 兼容裸数字与字符串数字，防整包解析失败
func (f *Fill) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	f.TradeID = rawStr(raw["tradeId"])
	f.OrderID = rawStr(raw["ordId"])
	f.Symbol = rawStr(raw["instId"])
	f.Side = rawStr(raw["side"])
	f.Price = parseFlex(raw["fillPx"])
	f.Size = parseFlex(raw["fillSz"])
	f.Fee = parseFlex(raw["fee"])
	f.Timestamp = int64(parseFlex(raw["ts"]))
	return nil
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
	TotalEq float64         `json:"totalEq"`
	Details []BalanceDetail `json:"details"`
}

// UnmarshalJSON [审计#53] 兼容裸数字与字符串数字
func (b *Balance) UnmarshalJSON(data []byte) error {
	var raw struct {
		TotalEq json.RawMessage   `json:"totalEq"`
		Details []json.RawMessage `json:"details"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	b.TotalEq = parseFlex(raw.TotalEq)
	b.Details = make([]BalanceDetail, 0, len(raw.Details))
	for _, d := range raw.Details {
		var bd BalanceDetail
		if err := bd.UnmarshalJSON(d); err != nil {
			continue
		}
		b.Details = append(b.Details, bd)
	}
	return nil
}

// BalanceDetail 币种余额明细
type BalanceDetail struct {
	Ccy      string  `json:"ccy"`
	Eq       float64 `json:"eq"`
	CashBal  float64 `json:"cashBal"`
	AvailBal float64 `json:"availBal"`
}

// UnmarshalJSON [审计#53] 兼容裸数字与字符串数字
func (d *BalanceDetail) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	d.Ccy = rawStr(raw["ccy"])
	d.Eq = parseFlex(raw["eq"])
	d.CashBal = parseFlex(raw["cashBal"])
	d.AvailBal = parseFlex(raw["availBal"])
	return nil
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
