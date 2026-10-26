package okx

import (
	"encoding/json"
	"fmt"
	"math"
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
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("FlexFloat: 非有限值 %q（风控字段拒绝静默归0）", string(b))
		}
		*f = FlexFloat(n)
		return nil
	}
	// 再试字符串包裹（去首尾引号）
	s := strings.TrimSpace(trimQuotes(string(b)))
	if s == "" || s == "null" {
		// 空/null = 字段未提供（OKX 常态），按 0 处理，由调用方按「不可用」消费。
		*f = 0
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		// [2026-10-11 F组①] 垃圾串不再归 0: FlexFloat 覆盖 pos 等风控字段，
		// 静默归 0 = 活仓被当空仓/强平距算错（实测有仓位强平线算错的事故）。
		// 格式漂移（string/number/带小数）继续兼容，但真解析不了必须报错拒收，
		// 宁可整包解析失败，也不拿错值继续算。
		return fmt.Errorf("FlexFloat: 无法解析 %q（风控字段拒绝静默归0）", string(b))
	}
	*f = FlexFloat(v)
	return nil
}

func trimQuotes(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// parseFlex 同时接受裸 number 与 "number"，用于替代脆弱的 `,string` tag。[审计#24/#53]
// [2026-10-11 F组①] 仅限非风控字段(Balance/fee/ts 等)；mmr/liqPx/markPx/avgPx/pos/size
// 等风控字段必须走 parseFlexStrict —— 垃圾值静默归 0 会让强平距高估（实测事故）。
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

// parseFlexStrict [2026-10-11 F组①] 严格版 parseFlex：失败返回 error，绝不返回 0 蒙混。
// 语义约定：
//   - 缺失/空串/null → (0, nil)：字段「未提供」（OKX 常态，如未成交 avgPx=""），
//     0 表示不可用而非真值，由调用方按不可用消费（告警不猜值）；
//   - 垃圾串/NaN/Inf → (0, error)：解析不了必须报错拒收，宁可整包解析失败，
//     也不拿 0 继续算风控（归 0 会高估强平距 → 止损贴强平被抢跑）。
func parseFlexStrict(raw json.RawMessage) (float64, error) {
	trimmed := strings.TrimSpace(string(raw))
	if len(raw) == 0 || trimmed == "" || trimmed == "null" {
		return 0, nil
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err == nil {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, fmt.Errorf("parseFlexStrict: 非有限值 %q", trimmed)
		}
		return n, nil
	}
	s := strings.TrimSpace(trimQuotes(trimmed))
	if s == "" || s == "null" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("parseFlexStrict: 无法解析 %q: %w", trimmed, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("parseFlexStrict: 非有限值 %q", trimmed)
	}
	return v, nil
}

// parseFlexLenient [P2-②] 宽松解析+留痕: 垃圾值归 0 但 logWarn, 绝不静默。
// 用于 Position 的非行级必需字段(liqPx/mgnRatio/avgPx/markPx/availPos) —— 它们
// 解析失败不该拖垮整行/整批持仓同步(单行坏值致 GetPositions 全瞎 = 裸奔),
// 归 0 后由调用方按「不可用」消费(>0 校验兜底), logWarn 保证留痕不等于成功。
// 缺失/空串/null 仍安静归 0(OKX 常态, 不刷屏)。
func parseFlexLenient(symbol, field string, raw json.RawMessage) float64 {
	v, err := parseFlexStrict(raw)
	if err != nil {
		logWarn("types", "[okx][P2-②] Position %s %s 宽松解析失败, 归0按不可用处理(留痕不拖垮整批): %v", symbol, field, err)
		return 0
	}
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
	// QuoteVol 成交额(USDT, OKX 第8列 volCcyQuote); v4 特征用它算量比(张数×价 与它有 0.09% 偏差)
	QuoteVol float64 `json:"quote_vol"`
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

// UnmarshalJSON [审计#24] 兼容裸数字与字符串数字，防整包解析失败。
// [2026-10-11 F组①] pos/posSz 为行级关键字段(仓位有无/张数是保护判定的根基),
// 走严格解析: 垃圾值报错 → 由 GetPositions 逐行解析丢弃该行(不拖垮整批)。
// [P2-② 修复] liqPx/mgnRatio/avgPx/markPx/availPos 等非行级必需字段降级宽松解析
// (参照 lever/upl/margin 现有宽松处理): 垃圾值归 0 + logWarn 留痕, 不再让单行任意
// 字段垃圾值报错 —— 旧实现整包 []Position Unmarshal, 一行 liqPx 垃圾 → 整批持仓
// 解析失败 → GetPositions 全瞎 → 裸奔/对账失明。归 0 的字段调用方均按「不可用」
// 消费(liqPx=0 不当强平价用、avgPx=0 不算成本、markPx=0 走WS缓存兜底、
// availPos=0 仅影响空仓行过滤), 且有 logWarn 留痕, 不等于静默放行。
func (p *Position) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	p.Symbol = rawStr(raw["instId"])
	p.Side = rawStr(raw["posSide"])
	// [P0-A2] Size 改解析真字段 raw["pos"](保留符号)。pos 缺失时退回 posSz 兜底,
	// 防手工构造/旧 fixture 里只有 posSz 的情形归 0。
	// [P2-②] pos/posSz 保持严格: 这是「有没有仓/多大仓」的判定根基, 垃圾值宁可
	// 丢行(GetPositions 逐行丢弃+logError)也不归 0 把活仓当空仓。
	if posRaw := raw["pos"]; len(posRaw) > 0 {
		var pf FlexFloat
		if err := pf.UnmarshalJSON(posRaw); err != nil {
			return fmt.Errorf("Position %s pos: %w", p.Symbol, err)
		}
		p.Pos = pf
		p.Size = float64(pf)
	} else {
		sz, err := parseFlexStrict(raw["posSz"])
		if err != nil {
			return fmt.Errorf("Position %s posSz: %w", p.Symbol, err)
		}
		p.Size = sz
	}
	// [P2-②] 非行级必需字段宽松解析(垃圾值归0+logWarn, 不拖垮整行/整批)。
	p.AvailPos = parseFlexLenient(p.Symbol, "availPos", raw["availPos"])
	p.AvgPrice = parseFlexLenient(p.Symbol, "avgPx", raw["avgPx"])
	p.LiquidPrice = parseFlexLenient(p.Symbol, "liqPx", raw["liqPx"])
	p.MarkPrice = parseFlexLenient(p.Symbol, "markPx", raw["markPx"])
	p.MMR = parseFlexLenient(p.Symbol, "mgnRatio", raw["mgnRatio"])
	// 非风控字段(不参与强平/止损/仓位判定)保留宽松解析。
	p.Leverage = parseFlex(raw["lever"])
	p.UnrealizedPnl = parseFlex(raw["upl"])
	p.Margin = parseFlex(raw["margin"])
	// [2026-10-11 F组①] 活仓关键字段缺失/为 0：告警不猜值 —— 0 表示「不可用」而非真值，
	// 调用方（liqPx=0 不得当强平价用、avgPx=0 不得算成本）应按不可用处理。
	if p.Size != 0 {
		for _, fs := range []struct {
			name string
			raw  json.RawMessage
		}{
			{"avgPx", raw["avgPx"]},
			{"liqPx", raw["liqPx"]},
			{"markPx", raw["markPx"]},
			{"mgnRatio", raw["mgnRatio"]},
		} {
			if v, _ := parseFlexStrict(fs.raw); v == 0 {
				logWarn("types", "[okx][F组①] Position %s 活仓 %s 缺失/为0，按不可用处理（不猜值）", p.Symbol, fs.name)
			}
		}
	}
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
	// [2026-10-11 F组①] accFillSz/avgPx(累计成交张数/成交均价)走严格解析:
	// 垃圾值报错拒收(归 0 = 有成交被当没成交/成本算错)。""/缺失(未成交常态) → 0。
	accFillSz, err := parseFlexStrict(raw["accFillSz"])
	if err != nil {
		return fmt.Errorf("OrderResult %s accFillSz: %w", o.OrderID, err)
	}
	o.AccFillSz = accFillSz
	avgPx, err := parseFlexStrict(raw["avgPx"])
	if err != nil {
		return fmt.Errorf("OrderResult %s avgPx: %w", o.OrderID, err)
	}
	o.AvgPx = avgPx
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
	// [2026-10-11 F组①] fillPx/fillSz(成交价/成交量)走严格解析: 垃圾值报错拒收,
	// 归 0 = 成交记录算错(PnL/手续费基数全错)。fee/ts 非风控字段保留宽松解析。
	fillPx, err := parseFlexStrict(raw["fillPx"])
	if err != nil {
		return fmt.Errorf("Fill %s fillPx: %w", f.TradeID, err)
	}
	f.Price = fillPx
	fillSz, err := parseFlexStrict(raw["fillSz"])
	if err != nil {
		return fmt.Errorf("Fill %s fillSz: %w", f.TradeID, err)
	}
	f.Size = fillSz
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
