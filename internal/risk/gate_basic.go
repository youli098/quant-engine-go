package risk

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"quant-engine/internal/contract"
)

type sessionGate struct {
	on        bool
	buy, sell string
}

// AsiaShanghai 交易时段门时区（UTC+8，与训练端 TRADE_HOURS 口径一致）。
var AsiaShanghai = time.FixedZone("CST", 8*3600)

// wallNowMs [P0-D1] 时间窗闸的墙钟源。生产恒 time.Now(); 仅单测注入假墙钟做边界探针(单测串行, 无并发)。
var wallNowMs = func() int64 { return time.Now().UnixMilli() }

// gateNowMs [P0-D1 时间窗右移修复] 时间窗判定时刻:
//
//	实盘(ctx.Backtest=false): 墙钟。ctx.NowMs 是最后【已收盘】5m bar 的开盘 ts, 慢 5-10 分钟,
//	  拿它判窗=窗口整体右移: 墙钟 23:00-23:04 夜窗/night_mom24 未生效(拉盘币照开空)、
//	  06:00-06:04 误拦、周末会话日归属同歪。
//	回测(ctx.Backtest=true, internal/sim 置位): ctx.NowMs(历史 bar 时刻), 可复现。
func gateNowMs(ctx contract.MarketCtx) int64 {
	if ctx.Backtest {
		return ctx.NowMs
	}
	return wallNowMs()
}

func (g sessionGate) Name() string  { return "session" }
func (g sessionGate) Enabled() bool { return g.on }
func (g sessionGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	win := g.sell
	if sig.Side == contract.SideBuy {
		win = g.buy
	}
	t := time.UnixMilli(gateNowMs(ctx)).In(AsiaShanghai) // [P0-D1] 实盘墙钟判窗; 回测 ctx.NowMs
	ok, parsed := inHours(win, t)
	if !parsed {
		return false, fmt.Sprintf("session 窗口串解析失败(禁开): %q", win) // [P1-D2] 坏串 fail-closed
	}
	if ok {
		return true, ""
	}
	return false, fmt.Sprintf("outside %s", win)
}

// inHours 判 t 是否落在 "H-H" 小时窗内 (支持跨午夜 a>b)。
//
//	parsed=false 表示窗口串非法 —— [P1-D2] 由调用方 fail-closed(禁开), 不再静默 fail-open。
func inHours(spec string, t time.Time) (bool, bool) {
	if spec == "" {
		return true, true
	}
	parts := strings.Split(spec, "-")
	if len(parts) != 2 {
		return false, false
	}
	a, e1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	b, e2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if e1 != nil || e2 != nil || a < 0 || a > 24 || b < 0 || b > 24 {
		return false, false
	}
	// [P2-5b inHours a==b fail-closed] a==b(如 "0-0")双义收敛: parseHHMMRange 早已把
	// a==b 判非法(P2-5), inHours 旧码却让 a==b 落进跨午夜分支 h>=a||h<b 恒真 = 全天
	// 放行(fail-open) —— 同一窗口串在两套解析器里一义非法一义全天, 坏配置静默放毒。
	// 统一 fail-closed: a==b → parsed=false, session 闸禁开 + ValidateWindowSpecs 红字。
	// 现役语义不变: '6-23'(a<b)、'0-24'(a<b 全天, 非 a==b)、'23-6'(跨午夜 a>b) 均不受影响。
	if a == b {
		return false, false
	}
	h := t.Hour()
	if a < b {
		return h >= a && h < b, true
	}
	return h >= a || h < b, true
}

type btcUpPauseShortGate struct {
	on  bool
	pct float64
}

func (g btcUpPauseShortGate) Name() string { return "btc_up_pause_short" }

// Enabled [P2-3 0=off 惯例] pct<=0 视为闸关(阈值未配/写 0) —— 与 shortTopProx/nightMom24 等
//
//	pct 型闸同一惯例。现役 btc_up_pause_pct=2.0 行为不变; 旧实现 on=true+pct=0 会拿 0% 阈值
//	把所有空单全拦(chg>=0 恒真), 是"缺键即全禁"的事故面。
func (g btcUpPauseShortGate) Enabled() bool { return g.on && g.pct > 0 }
func (g btcUpPauseShortGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if g.pct <= 0 {
		return true, "" // [P2-3] 0=off: 单独调 Allow 也放行(与 Enabled() 语义一致)
	}
	if sig.Side != contract.SideSell {
		return true, ""
	}
	if st.BtcDayOpen <= 0 || st.BtcPrice <= 0 {
		return true, "" // 无 BTC 则不拦 (fail-open 与现役一致; 有数据才拦)
	}
	chg := (st.BtcPrice/st.BtcDayOpen - 1) * 100
	if chg >= g.pct {
		return false, fmt.Sprintf("BTC day +%.2f%% >= %.1f%%", chg, g.pct)
	}
	return true, ""
}

// btcDayLongGate [A方案 2026-10-01] 多单只在 BTC 当日涨时开 (回测判赢格: rel12up 多单仅涨日赚钱)。
//
//	与 btcUpPauseShortGate 对称: 该门管空(BTC涨2%禁空), 本门管多(BTC跌日禁多)。
//	fail-open: 无 BTC 数据不拦 (与现役门一致)。
type btcDayLongGate struct{ on bool }

func (g btcDayLongGate) Name() string  { return "btc_day_long" }
func (g btcDayLongGate) Enabled() bool { return g.on }
func (g btcDayLongGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideBuy {
		return true, ""
	}
	if st.BtcDayOpen <= 0 || st.BtcPrice <= 0 {
		return true, ""
	}
	chg := (st.BtcPrice/st.BtcDayOpen - 1) * 100
	if chg < 0 {
		return false, fmt.Sprintf("BTC day %+.2f%% < 0", chg)
	}
	return true, ""
}

// maxLongPosGate [A方案 2026-10-01] 多单床位上限 (默认2): 保赚钱空单的床位, 防多单挤仓。
//
//	max<=0 = 不限。
type maxLongPosGate struct{ max int }

func (g maxLongPosGate) Name() string  { return "max_long_pos" }
func (g maxLongPosGate) Enabled() bool { return g.max > 0 }
func (g maxLongPosGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideBuy {
		return true, ""
	}
	if g.max <= 0 {
		return true, "" // max<=0 = 不限 (与 Enabled() 语义一致, 单独调 Allow 也放行)
	}
	if st.LongCount >= g.max {
		return false, fmt.Sprintf("多单床位满 %d/%d", st.LongCount, g.max)
	}
	return true, ""
}

// [P1-D3] 原 n/bars 是死字段(Allow 从不读), 已删。生效值 = trade/executor env
//
//	LOSS_STREAK_N(默认2)/CD_H(默认24h) 写入的 st.CdUntil / st.Held, 本闸只读这两个表。
type lossCooldownGate struct{ on bool }

func (g lossCooldownGate) Name() string  { return "loss_cooldown" }
func (g lossCooldownGate) Enabled() bool { return g.on }
func (g lossCooldownGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	// [P2-7 有意用 bar 时刻, 保守延长] 冷却比较基是 ctx.NowMs(最后【已收盘】5m bar 开盘 ts, 慢墙钟 5-10min),
	//   不走 gateNowMs(墙钟): bar 慢 → CdUntil > NowMs 更容易成立 → 冷却比设计值多延长那 5-10 分钟,
	//   属保守方向(多等一会再开), 故保持行为不变并在此钉死 —— 禁止"顺手"改墙钟(会把冷却悄悄缩短)。
	//   时间窗闸(P0-D1)用墙钟是为修窗口右移; 本闸无窗口右移问题, 语义不同勿照搬。
	if st.CdUntil[sig.Symbol] > ctx.NowMs {
		return false, "in cooldown"
	}
	if st.Held[sig.Symbol] {
		return false, "already held"
	}
	return true, ""
}

type chaseShortGate struct {
	on  bool
	pct float64
}

func (g chaseShortGate) Name() string  { return "chase_short" }
func (g chaseShortGate) Enabled() bool { return g.on && g.pct > 0 }
func (g chaseShortGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideSell {
		return true, ""
	}
	// [2026-10-04 落地] 原1h/4h>1.5%语义从未验证且六臂教训=小动量拦截有毒(pre6h>3%禁空-614%),
	//   换成回测验证语义: 前6h(72根5m)>20% 禁空。187天对账: 914→863笔(-5%) 连乘1362→4980(3.66x),
	//   拦的是极端拉升追空(SAND类pre6h+31~42%被轧空屠杀), 床位由正常币回填=量不掉。
	// [P2-4] 数据不足(<73根, 新上市币): 原fail-open会放走正在暴拉的新币做空
	//   (6h>20%追涨拦截对新币整体失明) —— 改fail-closed, 攒够6小时数据自然解锁。
	mom, ok := momPct(ctx.C5m, 72)
	if !ok {
		return false, "chase_short 数据不足(<73根5m) 禁空"
	}
	if mom > g.pct {
		return false, fmt.Sprintf("chase6h +%.2f%% > %.1f%%", mom, g.pct)
	}
	return true, ""
}

func momPct(cs []contract.OHLC, lag int) (float64, bool) {
	n := len(cs)
	if n < lag+1 {
		return 0, false
	}
	ref := cs[n-1-lag].Close
	cur := cs[n-1].Close
	if ref <= 0 || cur <= 0 {
		return 0, false
	}
	return (cur/ref - 1) * 100, true
}

// [2026-10-06 美盘开盘闸] spec="21:20-23:00"(北京, HH:MM-HH:MM) 该窗口多空全禁开新仓, ""=off。
// 真账依据: 近10天该窗口-20.34U逐日一致(白天+17.3/晚间+9.8的盈利全被它吃掉), 死法=美股现货开盘
// 买盘灌入代币对拉盘打损(SPCX/APP 21:37 同款, MFE≈0% 直线阵亡)。机器口径禁后仅让出~5%pnl
// (连乘-38%是复利路径假象, pnl 9.93→9.40), 滑点/拉盘机器不可建模→代价不对称, 禁。
type usOpenBlockGate struct{ spec string }

func (g usOpenBlockGate) Name() string  { return "us_open_block" }
func (g usOpenBlockGate) Enabled() bool { return g.spec != "" }

func (g usOpenBlockGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if g.spec == "" {
		return true, ""
	}
	t := time.UnixMilli(gateNowMs(ctx)).In(AsiaShanghai) // [P0-D1] 实盘墙钟判窗; 回测 ctx.NowMs
	m := t.Hour()*60 + t.Minute()
	// [10-07] 支持多时段: "HH:MM-HH:MM,HH:MM-HH:MM" (逗号分隔, 逐段判)
	//   第二段 02:00-03:00: 真账 02 时 -11.2U(美东下午) + 回测两时代非负(长时代+38%),
	//   01-04 整段两时代打架(长时代-76%)不许扩。
	for _, seg := range strings.Split(g.spec, ",") {
		a, b, ok := parseHHMMRange(seg)
		if !ok {
			return false, fmt.Sprintf("美盘开盘闸 窗口串解析失败(禁开): %q", seg) // [P1-D2] 坏串 fail-closed
		}
		if inWindow(a, b, m) {
			return false, fmt.Sprintf("美盘开盘闸 北京%d:%02d 落在%s禁开窗", t.Hour(), t.Minute(), seg)
		}
	}
	return true, ""
}

// parseHHMMRange 解析 "HH:MM-HH:MM" → (起分钟, 止分钟, ok)
func parseHHMMRange(s string) (int, int, bool) {
	parts := strings.Split(s, "-")
	if len(parts) != 2 {
		return 0, 0, false
	}
	cut := func(x string) (int, bool) {
		hh := strings.Split(strings.TrimSpace(x), ":")
		if len(hh) != 2 {
			return 0, false
		}
		h, e1 := strconv.Atoi(hh[0])
		mm, e2 := strconv.Atoi(hh[1])
		if e1 != nil || e2 != nil || h < 0 || h > 24 || mm < 0 || mm > 59 || (h == 24 && mm != 0) {
			return 0, false
		}
		return h*60 + mm, true
	}
	a, ok1 := cut(parts[0])
	b, ok2 := cut(parts[1])
	// [P2-5] a==b(如"00:00-00:00")旧语义=隐式全天禁, 反直觉 —— 判非法,
	// 由 ValidateWindowSpecs 启动红字+窗口闸fail-closed, 不再静默歪曲。
	if ok1 && ok2 && a == b {
		return 0, 0, false
	}
	return a, b, ok1 && ok2
}

// inWindow 分钟点 m 是否落在 [a,b) 窗内; a>b 表示跨午夜窗。
func inWindow(a, b, m int) bool {
	if a < b {
		return m >= a && m < b
	}
	return m >= a || m < b
}

// parseWindowSpec [P1-D2] 解析 "HH:MM-HH:MM[,HH:MM-HH:MM...]" 多时段串。
//
//	任一段解析失败(全角冒号/en-dash/25:00 等)→ ok=false, 调用方必须 fail-closed(禁开):
//	旧实现静默跳过坏段 = 整窗死亡 fail-open。
func parseWindowSpec(spec string) bool {
	if spec == "" {
		return false
	}
	for _, seg := range strings.Split(spec, ",") {
		if _, _, ok := parseHHMMRange(seg); !ok {
			return false
		}
	}
	return true
}

// ValidateWindowSpecs [P1-D2] 启动期校验 Config 全部窗口串可解析。
//
//	返回 map[键名]坏串; 非空 = 有窗口闸将 fail-closed(禁开), 调用方必须红字告警。
//	""=off 不校验。
func ValidateWindowSpecs(c Config) map[string]string {
	bad := map[string]string{}
	for _, kv := range [][2]string{
		{"gates.us_open_block", c.UsOpenBlock},
		{"gates.night_mom24_hours", c.NightMom24Hours},
		{"gates.us_open_stock_block", c.UsOpenStockBlock},
		// [P2-1] 美股币三窗新键补漏: 原列表只查 us_open_stock_block 旧键,
		//   summer/winter/weekend 坏串(全角冒号等)静默漏检 → 对应窗 fail-closed 但启动无红字。
		{"gates.us_open_stock_block_summer", c.UsOpenStockBlockSummer},
		{"gates.us_open_stock_block_winter", c.UsOpenStockBlockWinter},
		{"gates.us_open_stock_block_weekend", c.UsOpenStockBlockWeekend},
		{"gates.us_open_block_summer", c.UsOpenBlockSummer},
		{"gates.us_open_block_winter", c.UsOpenBlockWinter},
		{"gates.us_open_block_weekend", c.UsOpenBlockWeekend},
		{"gates.short_block_hours", c.ShortBlockHours},
	} {
		if kv[1] != "" && !parseWindowSpec(kv[1]) {
			bad[kv[0]] = kv[1]
		}
	}
	// session 的 "H-H" 小时窗
	for _, kv := range [][2]string{
		{"gates.session_buy", c.SessionBuy},
		{"gates.session_sell", c.SessionSell},
	} {
		if kv[1] == "" {
			continue
		}
		if _, parsed := inHours(kv[1], time.Time{}); !parsed {
			bad[kv[0]] = kv[1]
		}
	}
	return bad
}

// ValidateGateNums [贴顶禁空/日亏熔断 2026-10-12] 数值型闸配置校验(与 ValidateWindowSpecs 同族, 启动期红字)。
//
//	负值 = 配置笔误(负阈值语义未定义, 闸按 pct<=0 关闭处理): 返回 map[键名]坏值, 调用方红字告警。
//	0=off 是合法配置, 不报。
//	[P2-2 补全] 覆盖全部数值键(原只查 3 个 float 键): int 键(max_long_pos/loss_n/loss_bars/
//	short_dyn_cap/short_dyn_window)负值同样是笔误, 一并红字。
//	[P2-2 stock_panic 带拒一致性] lowPct>0 必须 lowPct<pct, 否则毒带下沿越过上沿 = 带拒语义自相矛盾:
//	红字告警 + stockPanicGate 按单点模式(>pct 禁)处理, 不让坏带拒静默放毒带。
func ValidateGateNums(c Config) map[string]string {
	bad := map[string]string{}
	for _, kv := range []struct {
		name string
		val  float64
	}{
		{"gates.btc_up_pause_pct", c.BtcUpPausePct},
		{"gates.vol_gate_k", c.VolGateK},
		{"gates.chase_short_pct", c.ChaseShortPct},
		{"gates.night_mom24_pct", c.NightMom24Pct},
		{"gates.stock_panic_breadth_pct", c.StockPanicBreadthPct},
		{"gates.stock_panic_breadth_low_pct", c.StockPanicBreadthLowPct},
		{"gates.short_top_prox_pct", c.ShortTopProxPct},
		{"gates.short_pump_mom24_pct", c.ShortPumpMom24Pct},
		{"gates.daily_loss_halt_pct", c.DailyLossHaltPct},
		{"gates.long_m5d_max_pct", c.LongM5dMaxPct},
		{"gates.long_atr_max_pct", c.LongAtrMaxPct},
		{"gates.long_m1d_band_lo", c.LongM1dLoPct},
		{"gates.long_m1d_band_hi", c.LongM1dHiPct},
		{"gates.long_m6h_max_pct", c.LongM6hMaxPct},
	} {
		if kv.val < 0 {
			bad[kv.name] = fmt.Sprintf("%g", kv.val)
		}
	}
	for _, kv := range []struct {
		name string
		val  int
	}{
		{"gates.max_long_pos", c.MaxLongPos},
		{"gates.loss_n", c.LossN},
		{"gates.loss_bars", c.LossBars},
		{"gates.short_dyn_cap", c.ShortDynCap},
		{"gates.short_dyn_window", c.ShortDynWindow},
	} {
		if kv.val < 0 {
			bad[kv.name] = fmt.Sprintf("%d", kv.val)
		}
	}
	// [P2-2] stock_panic 带拒一致性: lowPct>0 时必须 lowPct<pct (0=单点模式/闸关, 不在此查)
	if c.StockPanicBreadthLowPct > 0 && !(c.StockPanicBreadthLowPct < c.StockPanicBreadthPct) {
		bad["gates.stock_panic_breadth_low_pct(带拒一致性)"] = fmt.Sprintf(
			"low_pct=%g >= pct=%g (带拒需 low_pct < pct), 闸内已按单点模式处理",
			c.StockPanicBreadthLowPct, c.StockPanicBreadthPct)
	}
	return bad
}

// nightMom24Gate [10-07] 夜段拉盘币禁空: 北京 23:00-06:00 内, 本币 24h 涨幅 > pct → 禁开空。
//
//	证据(981笔夜单两时代): 拦mom24>5%后 夜段 2-9月 -128.5%→+44.6%, 最近 +24.2%; 昨晚4笔大亏拦3笔。
//	白天同画像反而是赚钱单(+321%), 故只夜段生效。fail-open: 无24h数据不拦。
type nightMom24Gate struct {
	hours string
	pct   float64
}

func (g nightMom24Gate) Name() string  { return "night_mom24" }
func (g nightMom24Gate) Enabled() bool { return g.pct > 0 && g.hours != "" }
func (g nightMom24Gate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideSell || g.pct <= 0 {
		return true, ""
	}
	t := time.UnixMilli(gateNowMs(ctx)).In(AsiaShanghai) // [P0-D1] 实盘墙钟判窗; 回测 ctx.NowMs
	m := t.Hour()*60 + t.Minute()
	in := false
	for _, seg := range strings.Split(g.hours, ",") {
		a, b, ok := parseHHMMRange(seg)
		if !ok {
			return false, fmt.Sprintf("night_mom24 窗口串解析失败(禁开): %q", seg) // [P1-D2] 坏串 fail-closed
		}
		if inWindow(a, b, m) {
			in = true
		}
	}
	if !in {
		return true, ""
	}
	if st == nil || st.SymChg24h == nil {
		return true, ""
	}
	chg, ok := st.SymChg24h[sig.Symbol]
	if !ok {
		return true, ""
	}
	if chg > g.pct {
		return false, fmt.Sprintf("night_mom24 夜段24h涨%.2f%%>%.1f%%禁空", chg, g.pct)
	}
	return true, ""
}

// shortTopProxGate [贴顶禁空 2026-10-12] 距 24h 最高价 < pct 的币禁开空(只拦空, 做多零影响)。
//
//	语义: dist=(high24-px)/px(小数); dist < pct → 禁开空(该候选跳过); dist >= pct 放行(恰等于放行)。
//	px 贴着 24h 高点开空 = 在最强阻力位左侧挨轧(SAND 类追空屠杀的贴顶变种), 让 1% 缓冲再开。
//	fail-open: SymTopDist24h nil / 缺币 = 无数据放行(与 night_mom24 的 SymChg24h 同语义),
//	数据由 v2_bridge topDist24hSnapshot 在 SymChg24h 同一供给路径灌入(cache5m 滚动24h最高价 vs 现价)。
//	[10-01 S3 铁律] 本闸是该拦截语义的唯一裁判层, v2_bridge/策略层禁止再加第二道拦截。
type shortTopProxGate struct{ pct float64 }

func (g shortTopProxGate) Name() string  { return "short_top_prox" }
func (g shortTopProxGate) Enabled() bool { return g.pct > 0 }
func (g shortTopProxGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideSell || g.pct <= 0 {
		return true, ""
	}
	if st == nil || st.SymTopDist24h == nil {
		return true, "" // 缺数据 fail-open
	}
	dist, ok := st.SymTopDist24h[sig.Symbol]
	if !ok {
		return true, "" // 该币无24h高点数据 fail-open
	}
	if dist < g.pct { // 含 dist<0(现价破24h新高, 贴顶极限态) → 禁
		return false, fmt.Sprintf("[贴顶禁空] %s dist=%.2f%% < %.2f%% — 贴24h高点不开空", sig.Symbol, dist*100, g.pct*100)
	}
	return true, ""
}

// shortPumpMom24Gate [拉盘禁空 2026-10-21] 全天: 本币 24h 涨幅 > pct(%) → 禁开空(只拦空, 做多零影响)。
//
//	证据(12窗两时代+真实返佣/标准费双口径, 生产对齐几何SL12/TP36+地板+穿仓1.5x):
//	组合"mom24>45%禁空 + 空单06-07点禁开" 连乘 1176→4583(40/45档打平取45保守档);
//	单臂阈值邻域 35/40/45/50 全胜基线(30 档反噬=拦过头, 35-50 是安全带)。
//	实账画像: DOOD 2026-10-21 三连空损 -119.2U(mom24 +12%/+76%/+87%), 12h暴涨+115%币做空被轧。
//	fail-open: SymChg24h nil / 缺币 = 无数据放行(与 night_mom24 同语义)。
//	[10-01 S3 铁律] 本闸是"拉盘币禁空"语义的唯一裁判层, v2_bridge/策略层禁止再加第二道拦截。
type shortPumpMom24Gate struct{ pct float64 }

func (g shortPumpMom24Gate) Name() string  { return "short_pump_mom24" }
func (g shortPumpMom24Gate) Enabled() bool { return g.pct > 0 }
func (g shortPumpMom24Gate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideSell || g.pct <= 0 {
		return true, ""
	}
	if st == nil || st.SymChg24h == nil {
		return true, "" // 无数据 fail-open
	}
	chg, ok := st.SymChg24h[sig.Symbol]
	if !ok {
		return true, "" // 该币无24h数据 fail-open
	}
	if chg > g.pct { // 严格大于(回测口径 mom*100 > thr); 恰等于放行
		return false, fmt.Sprintf("[拉盘禁空] %s 24h涨%.2f%%>%.0f%% — 拉盘币禁开空", sig.Symbol, chg, g.pct)
	}
	return true, ""
}

// shortHourBlockGate [空单时段禁开 2026-10-21] spec="HH:MM-HH:MM[,..]" 该窗口禁开空(只拦空, 做多零影响)。
//
//	证据(45天真账781笔方向切分): 06时空单 24笔/33%胜率/-112.5U = 全天最毒时段;
//	同期06时多单 20笔/65%/+0.54U 无毒 → 只拦空, 不许波及多单。
//	12窗回测 B1(06-07禁空)连乘1176→3875(3.3x, 仅砍3%单量); B2(延到08点)646<1176 反噬 ——
//	毒只在6点档(夜闸21:20-06:00放行后信号集中开闸), 严禁延长到7点后。
//	[10-01 S3 铁律] 本闸是"空单时段禁开"语义的唯一裁判层。
type shortHourBlockGate struct{ spec string }

func (g shortHourBlockGate) Name() string  { return "short_block_hours" }
func (g shortHourBlockGate) Enabled() bool { return g.spec != "" }
func (g shortHourBlockGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if sig.Side != contract.SideSell || g.spec == "" {
		return true, ""
	}
	t := time.UnixMilli(gateNowMs(ctx)).In(AsiaShanghai) // [P0-D1] 实盘墙钟判窗; 回测 ctx.NowMs
	m := t.Hour()*60 + t.Minute()
	for _, seg := range strings.Split(g.spec, ",") {
		a, b, ok := parseHHMMRange(seg)
		if !ok {
			return false, fmt.Sprintf("short_block_hours 窗口串解析失败(禁开): %q", seg) // [P1-D2] 坏串 fail-closed
		}
		if inWindow(a, b, m) {
			return false, fmt.Sprintf("[空单时段禁开] 北京%d:%02d 落在%s禁开窗", t.Hour(), t.Minute(), seg)
		}
	}
	return true, ""
}

// longStockBlockGate [多单禁美股 2026-10-12] 美股代币禁开多(只拦多; 空单/加密币零影响)。
//
//	证据(3年283笔美股币多单 每笔-0.86% 合计-242%; 同期加密多单4564笔 每笔+0.43% 合计+1973%):
//	美股代币做多侧是毒药 — 美股现货开盘买盘灌入拉盘打损的多单版死法, 直接禁。
//	做空侧美股币是利润主力(每笔+0.66%), 本闸绝不碰空单。
//	清单复用 stockTokenSet(与 us_open_stock_block / stock_panic_breadth 同一集合, 禁止复制清单)。
//	裸名 = sym split('-')[0] (兼容 "NVDA-USDT-SWAP" 全名与裸名输入)。
//	[10-01 S3 铁律] 本闸是"美股币禁多"语义的唯一裁判层, v2_bridge/策略层禁止再加第二道拦截。
//	[X28 豁免 2026-10-22] lr_long 腿豁免: 旧-242%判决是1012模型的尸检; LR带制腿(0.65-0.90, 0.90上限剔狂热)
//	真窗口径 +27.1bp/笔 两时代同向(+215.5/+721.1), 2.5x穿仓仍+17.7bp — 仅豁免 lr_long, 其余多头照禁。
type longStockBlockGate struct{ on bool }

func (g longStockBlockGate) Name() string  { return "long_stock_block" }
func (g longStockBlockGate) Enabled() bool { return g.on }
func (g longStockBlockGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if !g.on || sig.Side != contract.SideBuy {
		return true, "" // 空单零影响
	}
	if sig.Strategy == "lr_long" {
		return true, "" // [X28 豁免] LR兼职做多腿(判决证据见类型注释), 其余多头照禁
	}
	sym := strings.Split(sig.Symbol, "-")[0]
	if !stockTokenSet[sym] {
		return true, "" // 加密币/清单外币零影响
	}
	return false, fmt.Sprintf("[多单禁美股] %s — 美股代币不开多", sym)
}

// longCrashGate [10-22 山寨阴跌闸] 只拦多单(SideBuy), 空单零影响。
//
//	事故画像: 10-22 多单 10 笔 -76.59U(胜率30%), 其中 IOST×2/GRVT×2 四笔合计 -98.83U。
//	  GRVT 09:14 开多时本币 6h -13.31% 而 BTC 6h 仅 -0.09%; 09:32 那笔 -15.43% / BTC -0.55%
//	  = 大盘横盘、纯山寨自己阴跌(买一次套一次)。IOST 06:13 是 +8.63% 追高, 归 longMomGate 管。
//	回测(5908 笔, 真实成本往返 -10bp, ATR_MIN 0.3, lr_long 现役几何 SL16/8% TP24 H36):
//	  基线 +197.2%/5908 笔(每笔 +3.34bp) → 本币跌>5% 且 |BTC6h|<1% 留 5182 笔 **+332.1%(+68%)**,
//	  拦下 726 笔均笔 **-18.6bp**; 两时代同向(早 +5.3 / 晚 +10.7bp)。
//	对照组(两条件必须成对, 缺一不成立):
//	  · 只按本币跌拦(不看 BTC): 拦单均笔 +21.3~+74.4bp = 砍的全是赚钱单(3年"跌后抄底" +74.4bp/笔);
//	  · 只按 BTC 横盘拦: 拦单均笔 -10.3bp 但单量从 5908 掉到 2366(丢 60%)。
//	空单侧镜像**已证伪(勿再试)**: "本币涨 + |BTC6h| 稳 → 禁空" 全部档 -15%~-33%, 两时代同向变差
//	  (拦单均笔 +231.7bp 正是空单的饭)。机制: BTC 横盘时山寨"自己涨"=抽拉(空它收回归),
//	  "自己跌"=阴跌(买它被套) —— 多空在 BTC 横盘下是不对称的, 绝不能镜像套用。
//	未知语义: C5m 不足 73 根 或 Btc6hOK=false → fail-open(不拦), 避免预热期把多单全灭。
//
// ===== [10-22 招二形态闸] longRegimeGate: 市场形态识别 + 单币日累计亏损禁开(只作用于 lr_long) =====
//
// 问题: 同一套"单币日累计禁开"规则在两种市场形态下结果相反 ——
//
//	趋势市(早段)同币止损后重开还能吃趋势 = 规则有害(-22%);
//	震荡市(晚段)同币在同一位置被反复抽打 = 规则有用(+209%)。
//	固定规则只能适配其中一种, 所以必须先识别形态, 再决定是否启用。
//
// 形态指标: BTC 日线 Kaufman 趋势效率比 ER(3日) = |C_t - C_{t-3}| / Σ|日间变动|
//
//	高 = 单边趋势(价格走得直); 低 = 来回震荡(走了很多路但净位移≈0)。
//	ER(1日) 数学恒等=1、ER(2日)≈0.99 —— 3 日是能用的最短窗口, 滞后 3 天是指标下限而非调参选择。
//	实测今天(10-22): BTC 连涨3天(81136→84502)后一天跌回81898, ER=0.003 = 典型来回抽形态。
//
// 回测(多单 lr_long, 3675 笔, 真实成本-10bp, ATR_MIN 0.3, 06-23窗, 禁美股):
//
//	固定off(现役) +785.0% / +21.36bp;  固定on +633.9% / +20.38bp
//	ER3<=0.35 + 日限4%  = +892.2% / +25.10bp  (早段 +23.24->+26.32, 晚段 +10.59->+18.15, 两时代同向)
//	阈值邻域 2%~6% 全在 +862~+904 (平线, 非尖刺); ER 阈值邻域 0.28~0.42 全 +835~+901 (单峰)。
//	空单侧反证: 固定off +2223.8 最好, 任何切换版 -12% 以上 → 故本闸只作用于 lr_long。
//
// 语义: 震荡市(ctx.BtcER3 <= erThr) 且 本币当日累计亏损 >= 权益的 lossPct% → 该币当日禁开多。
// fail-open: BtcER3OK=false / Equity<=0 / SymDayLossU 缺币 一律放行(与全仓惯例一致)。
type longRegimeGate struct {
	on      bool
	erThr   float64 // 形态阈值: ER <= 此值判为震荡市(回测 0.35)
	lossPct float64 // 单币日累计亏损占权益%的上限(回测 4.0)
}

func (g longRegimeGate) Name() string  { return "long_regime" }
func (g longRegimeGate) Enabled() bool { return g.on }

func (g longRegimeGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if !g.on || sig.Side != contract.SideBuy {
		return true, ""
	}
	if sig.Strategy != "lr_long" { // 只作用于 lr_long 腿; 空单侧回测已证伪
		return true, ""
	}
	if g.erThr <= 0 || g.lossPct <= 0 { // 参数缺失=视为未配置
		return true, ""
	}
	if !ctx.BtcER3OK { // 未知 fail-open
		return true, ""
	}
	if ctx.BtcER3 > g.erThr { // 趋势市: 不启用(趋势市里同币重开是赚钱的)
		return true, ""
	}
	if st == nil || st.Equity <= 0 || st.SymDayLossU == nil {
		return true, ""
	}
	loss, ok := st.SymDayLossU[sig.Symbol]
	if !ok || loss <= 0 {
		return true, ""
	}
	pct := loss / st.Equity * 100.0
	if pct >= g.lossPct {
		return false, fmt.Sprintf("long_regime 震荡市(ER(3日)=%.3f<=%.2f)且本币当日已亏$%.2f(%.1f%%权益)>=%.1f%% 禁多",
			ctx.BtcER3, g.erThr, loss, pct, g.lossPct)
	}
	return true, ""
}

type longCrashGate struct {
	on         bool
	crashPct   float64 // 本币 6h 跌幅阈值(百分点), 回测最优 5.0
	btcCalmPct float64 // |BTC 6h| 上限(百分点), 回测最优 1.0
}

func (g longCrashGate) Name() string  { return "long_crash" }
func (g longCrashGate) Enabled() bool { return g.on }

func (g longCrashGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if !g.on || sig.Side != contract.SideBuy {
		return true, "" // 空单零影响
	}
	if g.crashPct <= 0 || g.btcCalmPct <= 0 {
		return true, "" // 参数缺失 = 实质 off
	}
	m, ok := momPct(ctx.C5m, 72)
	if !ok {
		return true, "" // 本币数据不足: fail-open
	}
	if m >= -g.crashPct {
		return true, "" // 未跌够(严格小于才拦, 与回测 `M6 < -X` 一致)
	}
	if !ctx.Btc6hOK {
		return true, "" // BTC 未知: fail-open
	}
	if math.Abs(ctx.Btc6hPct) >= g.btcCalmPct {
		return true, "" // BTC 不横盘(严格小于才拦, 与回测 `|BTC6| < Y` 一致)
	}
	return false, fmt.Sprintf("long_crash 本币6h跌%.2f%%(>%.0f%%)且BTC6h仅%+.2f%%(|.|<%.0f%%) 山寨阴跌禁多",
		m, g.crashPct, ctx.Btc6hPct, g.btcCalmPct)
}

// longMomGate [做多追高四闸 2026-10-22] 只拦多单(SideBuy), 空单零影响。
//
//	事故: IOST-USDT-SWAP 2026-10-22 06:13:50 开多 0.00145001 → 06:30:58 止损 0.00133386, -8.12%/-36.32U。
//	      该币 21 分钟内两根 5m K 各 -6.07%/-6.16%(量 724K/1052K vs 常态 300-400K), 同期 BTC 横盘 84600±0.1%
//	      = 单币抛压瀑布。入场画像: m6h +8.5% / m1d +37.6% / m3d +98.8% / m5d +87.1% / 距24h高 -18.7% / ATR14 3.15%。
//	回测(事件层 6587 笔, 2024-10~2026-10, 真实费率 taker 5bp 双边 = 往返 -10bp, 生产几何 SL=min(16ATR,8%)地板2%
//	      TP=max(24ATR,4%) 180min 穿仓1.5x, 禁美股, 06-23窗):
//	      基线 +0.6bp/笔 合计 +38%(晚段 -1.0) → 四闸 +10.5bp/笔 合计 +592%(早 +9.5 / 晚 +13.4) 两时代同向;
//	      删单 14.5%(候选 8.83→7.55 笔/天) / 10%(4仓2配额实际开仓); 邻域全平坦(m6h 2/3/4/5/8% = +4.0/+3.3/+3.6/+2.9/+3.3)。
//	      逐闸被删单均笔: m5d>100% -123.7bp | atr>4% -246.5bp | m1d[5,15) -62.4bp | m6h>3% -31.7bp。
//	fail-open: 数据不足(预热/新币) 该子闸不拦 —— 与回测 NaN→保留 同口径; cache_5m 保证 1600 根, m5d(1441根)可用。
//	[10-01 S3 铁律] 本闸是"做多追高"语义的唯一裁判层, 策略层/v2_bridge 禁止再加第二道拦截。
type longMomGate struct {
	on     bool
	m5dMax float64 // 5日(1440根)涨幅 > 该% → 禁多; 0=off
	atrMax float64 // ATR14% > 该值 → 禁多; 0=off
	m1dLo  float64 // 24h(288根)涨幅落在 [lo,hi) → 禁多; lo<=0 或 hi<=lo = off
	m1dHi  float64
	m6hMax float64 // 6h(72根)涨幅 > 该% → 禁多; 0=off
}

func (g longMomGate) Name() string { return "long_mom" }
func (g longMomGate) Enabled() bool {
	return g.on && (g.m5dMax > 0 || g.atrMax > 0 || (g.m1dLo > 0 && g.m1dHi > g.m1dLo) || g.m6hMax > 0)
}
func (g longMomGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if !g.on || sig.Side != contract.SideBuy {
		return true, "" // 空单零影响
	}
	if g.m5dMax > 0 {
		if m, ok := momPct(ctx.C5m, 1440); ok && m > g.m5dMax {
			return false, fmt.Sprintf("long_mom 5日涨%.1f%%>%.0f%%禁多", m, g.m5dMax)
		}
	}
	if g.atrMax > 0 {
		if a, ok := atrPct(ctx.C5m, 14); ok && a > g.atrMax {
			return false, fmt.Sprintf("long_mom ATR14 %.2f%%>%.1f%%禁多", a, g.atrMax)
		}
	}
	if g.m1dLo > 0 && g.m1dHi > g.m1dLo {
		if m, ok := momPct(ctx.C5m, 288); ok && m >= g.m1dLo && m < g.m1dHi {
			return false, fmt.Sprintf("long_mom 24h涨%.2f%%在[%.1f,%.1f)禁多", m, g.m1dLo, g.m1dHi)
		}
	}
	if g.m6hMax > 0 {
		if m, ok := momPct(ctx.C5m, 72); ok && m > g.m6hMax {
			return false, fmt.Sprintf("long_mom 6h涨%.2f%%>%.1f%%禁多", m, g.m6hMax)
		}
	}
	return true, ""
}

// [振幅闸 2026-10-23] 入场 bar 振幅 (High-Low)/Close < ampMinPct% 时禁开(多空都拦)。
//
//	依据(三段验证, 1885 笔, 2025-01~2026-10, 现役配置 thr=0.30 + 生产闸 + SL12/TP36 + 穿仓1.5x):
//	  ① 两时代同向: 2025 段每笔 -2.2bp → +24.7bp(PF 0.99→1.07); 2026 段 +165.3bp → +192.6bp(PF 1.92→1.95)
//	     两段改善幅度均 +27bp, 非同向巧合
//	  ② 邻域平滑: 全期每笔 +86.6→+90.4→+94.9→+101.4→+112.0→+113.8→+117.3
//	     (阈值 0/0.4/0.5/0.7/0.9/1.2/1.5%), 单调无悬崖
//	  ③ 单变量隔离: 只加此闸, 其余参数一律不动
//	  代价: 2026 段单量 -28%(999→715), 总收益 -17%(+1651%→+1377%);
//	     换来 2025 段(基线 PF 0.99 濒临爆仓区)由 -19.7% 转 +163.5%
//	  最窄档画像: 振幅<0.73% 每笔 +62.4bp, 第二档(0.73~1.20%) +247.4bp —— 差 4 倍
//
// 语义: 只读 ctx.C5m 末根(已收盘, getCandlesPage 已丢 confirm=="0" 的未收盘 bar)。
// 数据不足或非法 → fail-open(不拦), 避免预热期误杀。
type ampGate struct {
	on     bool
	minPct float64
}

func (g ampGate) Name() string { return "amp_min" }

func (g ampGate) Enabled() bool { return g.on && g.minPct > 0 }

func (g ampGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if !g.on || g.minPct <= 0 {
		return true, ""
	}
	if a, ok := lastBarAmpPct(ctx.C5m); ok && a < g.minPct {
		return false, fmt.Sprintf("amp_min 入场bar振幅%.3f%%<%.2f%%禁开", a, g.minPct)
	}
	return true, ""
}

// lastBarAmpPct 最后一根【已收盘】5m bar 的振幅(百分比) = (High-Low)/Close*100。
//
//	与回测脚本 run_liquidity_proxy.py 的 amp 完全同口径(同一根 bar 的 H/L/C)。
//	数据不足 / Close<=0 / High<Low → false, 调用方 fail-open。
func lastBarAmpPct(cs []contract.OHLC) (float64, bool) {
	if len(cs) == 0 {
		return 0, false
	}
	b := cs[len(cs)-1]
	if b.Close <= 0 || b.High < b.Low {
		return 0, false
	}
	return (b.High - b.Low) / b.Close * 100, true
}

// atrPct Wilder ATR14(百分比) = ATR14 / 收盘价 × 100, 与训练/回测 ATR.npy(全历史 Wilder) 同口径。
//
//	递推式 ATR[i] = (ATR[i-1]*(n-1) + TR[i]) / n, 种子 = 前 n 根 TR 简单均值。
//	从尾部只回溯 400 根(28 个半衰期, 初值误差 ~1e-8), 避免每轮 O(1600) 全序列扫描。
//	数据不足(< n+2 根) 返回 false → 调用方 fail-open。
func atrPct(cs []contract.OHLC, n int) (float64, bool) {
	if n <= 0 || len(cs) < n+2 {
		return 0, false
	}
	start := len(cs) - 400
	if start < 1 {
		start = 1
	}
	atr := 0.0
	cnt := 0
	for i := start; i < len(cs); i++ {
		prev := cs[i-1].Close
		hi, lo := cs[i].High, cs[i].Low
		if hi < lo || prev <= 0 {
			continue
		}
		tr := math.Max(hi-lo, math.Max(math.Abs(hi-prev), math.Abs(lo-prev)))
		if cnt < n {
			atr += tr
			cnt++
			if cnt == n {
				atr /= float64(n)
			}
		} else {
			atr = (atr*float64(n-1) + tr) / float64(n)
		}
	}
	last := cs[len(cs)-1].Close
	if cnt < n || last <= 0 {
		return 0, false
	}
	return atr / last * 100, true
}

// dailyLossHaltGate [日亏熔断 2026-10-12] 当日(CST自然日)已实现亏损 <= -pct%×当前权益 → 熔断:
// 多空全禁开新仓至次日0点(CST)。与 daily_loss_alert_u 的"仅告警"不同, 本闸可执行(真的拒单)。
//
//	状态双保险: ①HaltDay==今日(engine 触发时写入并落盘 risk_state.json, 重启后同日仍熔断)
//	            ②活体越线(DayPnl <= -pct%×Equity, 含等于) — 任一成立即拦。
//	次日自动失效: 换日后 HaltDay≠今日, 且 DayPnl 按新自然日重新累计 → 恢复开仓。
//	触发瞬间的醒目 log 与状态转移在 engine.checkDailyLossHalt(纯函数门不做 IO); 拦截点只此一处。
type dailyLossHaltGate struct{ pct float64 }

func (g dailyLossHaltGate) Name() string  { return "daily_loss_halt" }
func (g dailyLossHaltGate) Enabled() bool { return g.pct > 0 }
func (g dailyLossHaltGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if g.pct <= 0 {
		return true, ""
	}
	if st == nil {
		return true, ""
	}
	today := time.UnixMilli(gateNowMs(ctx)).In(AsiaShanghai).Format("2006-01-02") // CST 自然日
	if st.HaltDay != "" && st.HaltDay == today {
		return false, fmt.Sprintf("[日亏熔断] 当日已实现%.2fU(权益%.2f的%.1f%%) — 停止开新仓至次日0点", st.DayPnl, st.Equity, g.pct)
	}
	if DailyLossHaltBreached(st.DayPnl, st.Equity, g.pct) {
		return false, fmt.Sprintf("[日亏熔断] 当日已实现%.2fU(权益%.2f的%.1f%%) — 停止开新仓至次日0点", st.DayPnl, st.Equity, g.pct)
	}
	return true, ""
}

// DailyLossHaltBreached 当日已实现亏损是否触及熔断线: dayPnl <= -pct%×equity (含等于, -10.0% 即熔)。
// 纯函数 —— 闸(dailyLossHaltGate)与 engine 触发判定(checkDailyLossHalt)共用同一口径, 防两处算式漂移。
// equity<=0(未同步权益)或 pct<=0(闸关)一律 false(不触发)。
func DailyLossHaltBreached(dayPnl, equity, pct float64) bool {
	return pct > 0 && equity > 0 && dayPnl <= -pct/100.0*equity
}

// stockTokenBlockGate [10-07] 美股代币时段闸: 指定时段内禁开美股代币(多空全禁)。
//
//	证据(真账21-23: 32笔, 80%出血在美股类-19.3U; 机器两时代留非美股单+5.4%/+7.1%)。
//	机制: 美股开盘买盘灌入山寨拉盘打损(SPCX/APP 21:37 死法)。清单含未上市股票代币(SPCX等)。
//
// stockTokenBlockGate [10-07→2026-10-11 美股放开] 美股币时段闸(只管美股币, 加密不受影响)。
//
//	三窗自动: 夏令/冬令按 usDST 切换(美股21:30开→夏21:20收工 / 22:30开→冬22:20收工),
//	周末=美股休市窗(21:20-23:00可放)。会话日: 0点后属昨晚(周五夜=工作日规则)。
//	新键(summer/winter/weekend) 优先; 未配时回退旧键 hours(全年单窗, 兼容旧行为)。
//	[P2-5 回退语义落地] "未配"=【选中窗】为空(逐窗回退): 如只配 summer → 冬令日/周末日回落 hours;
//	现役配置三窗全配, 回退永不触发, 行为不变。坏串一律 fail-closed。
type stockTokenBlockGate struct {
	hours          string // 旧键: 全年单窗
	summer, winter string // 夏/冬令禁开窗 (DST 自动)
	weekend        string // 周末窗 (美股休市)
}

var stockTokenSet = map[string]bool{
	"ARM":     true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"BB":      true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"BE":      true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"BOT":     true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"BSP":     true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"CBRS":    true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"CRWV":    true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"HOOD":    true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"INFQ":    true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"LITE":    true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"NG":      true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"PENG":    true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"QNT":     true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"SHAZ":    true, // [10-09行为审计补漏] 美股作息(时段比>1.8+周末衰减<0.62)
	"AUT":     true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"BRKB":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"CH":      true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"DP":      true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"DRAM":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"GPRO":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"INTW":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"KO":      true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"KORU":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"LM":      true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"MUU":     true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"MVLL":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"OKTA":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"ONDS":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"OUST":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"PL":      true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"POPMART": true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"RP":      true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"SHEIN":   true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"SNXX":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"STRC":    true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"TER":     true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"TESTA":   true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"TZ":      true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"XIAOMI":  true, // [10-09官方x清单补全] OKX统一代币化股票(x前缀)官方名单
	"AAOI":    true, "AAPL": true, "ADBE": true, "AEHR": true, "ALAB": true, "AMAT": true, "AMD": true, "AMZN": true,
	"APLD": true, "APP": true, "ASML": true, "ASTS": true, "AVGO": true, "AXTI": true, "BMNR": true,
	"BX": true, "CGNX": true, "CIEN": true, "COHR": true, "COIN": true, "COST": true, "CRCL": true, "CRDO": true,
	"CRM": true, "CRWD": true, "CSCO": true, "DELL": true, "DKNG": true, "FLNC": true,
	"GEV": true, "GLW": true, "GME": true, "GOOGL": true, "HIMS": true, "HPE": true, "HYUNDAI": true, "IBM": true,
	"INTC": true, "IREN": true, "ISRG": true, "JNJ": true, "KIOXIA": true, "KLAC": true, "LLY": true, "LRCX": true,
	"LUNR": true, "META": true, "MRVL": true, "MSFT": true, "MSTR": true, "MU": true, "NBIS": true,
	"NFLX": true, "NOK": true, "NOW": true, "NVDA": true, "ON": true, "ORCL": true, "OSCR": true, "PLTR": true,
	"POET": true, "QCOM": true, "RDDT": true, "RDW": true, "RIVN": true, "RKLB": true, "ROK": true,
	"SAMSUNG": true, "SHLD": true, "SIMO": true, "SKHY": true, "SKHYNIX": true, "SMCI": true, "SNDK": true,
	"SNOW": true, "SOFTBANK": true, "SONY": true, "SPCX": true, "TSEM": true, "TSLA": true, "TSM": true,
	"TTMI": true, "TTWO": true, "TWLO": true, "UNH": true, "USAR": true, "VRT": true, "WDC": true,
	"WEN": true, "ZM": true, "ANTHROPIC": true, "OPENAI": true, "MINIMAX": true, "ZHIPU": true,
	"KR200": true, "EWJ": true, "EWT": true, "EWY": true, "EWZ": true, "IWM": true, "QQQ": true, "SPY": true,
	"XBI": true, "XLE": true, "SMH": true, "TMF": true, "TQQQ": true, "SOXL": true, "SOXS": true,
	"SQQQ": true, "UVXY": true, "USO": true, "URNM": true, "XAU": true, "XAG": true, "XPT": true, "XPD": true,
	"XCU": true, "FWDI": true,
	// [10-17官方x清单补漏] OKX统一代币化股票x家族补漏(xFLY=Firefly Aerospace 等):
	// 这批 x 现货 2026-10-12~15 才上线, 10-09 双轨建清单时官方轨无现货可查、行为轨活跃比<1.8 漏判(FLY 周末衰减0.30实为美股形态)。
	// FLY 周末 12:38 被开空实证漏网后果(周末窗 00:00-24:00 本应全禁)。swap 上市 2026-07~09, 池内 FLY/RAM 直接可交易。
	"AMC": true, "FLY": true, "IONQ": true, "LYTE": true, "PURR": true,
	"RAM": true, "SHOP": true, "SPCH": true, "TSLL": true,
	// [2026-11-05 官方轨对账补齐] OKX instruments instCategory=3 实际 227 个,
	// 原清单只有 175 条且含 8 个加密币误判, 池内命中: 漏 CXMT/NET/RIOT, 误禁 BSB/F/SLX。
	// 本条由 API 快照一次性补齐(74 个), 并移除 category=1 的 BILL/BSB/CVX/F/MEGA/RE/SLX/UB。
	// 商品代币(XAU/XAG/XCU/XPD/XPT/NG, category=4)保守保留: 其休市时段与美股同族, 误禁成本仅少做单。
	"ABBV": true, "ACN": true, "ADI": true, "AMGN": true, "BAC": true, "BIDU": true, "BWET": true, "CEG": true,
	"CRML": true, "CSOPSAMSUNG2L": true, "CSOPSKHYNIX2L": true, "CVNA": true, "CXMT": true, "CYPH": true, "DDOG": true, "FLEX": true,
	"GE": true, "GIGADEV": true, "GILD": true, "GS": true, "GTLB": true, "HANMI": true, "HUT": true, "IBKR": true,
	"JP225": true, "JPM": true, "KSTR": true, "LGELECTRONICS": true, "MARA": true, "MCD": true, "MELI": true, "MOONSHOT": true,
	"MP": true, "MPWR": true, "MRK": true, "MRNA": true, "MSTU": true, "MURATA": true, "NAVER": true, "NET": true,
	"NKE": true, "NVDL": true, "NVO": true, "OKLO": true, "OURA": true, "OXY": true, "PANW": true, "PDD": true,
	"PEP": true, "PFE": true, "PYPL": true, "RIOT": true, "RUM": true, "SECZ": true, "SKDD": true, "SKUU": true,
	"SMR": true, "SOFI": true, "TEAM": true, "TEM": true, "TLT": true, "TWST": true, "TXN": true, "UMC": true,
	"UNITREE": true, "US100": true, "US500": true, "V": true, "VICR": true, "VST": true, "WMT": true, "WUXIBIO": true,
	"XOM": true, "ZHONGJI": true,
}

func (g stockTokenBlockGate) Name() string { return "us_open_stock_block" }
func (g stockTokenBlockGate) Enabled() bool {
	return g.hours != "" || g.summer != "" || g.winter != "" || g.weekend != ""
}
func (g stockTokenBlockGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	base := strings.TrimSuffix(sig.Symbol, "-USDT-SWAP")
	if !stockTokenSet[base] {
		return true, "" // 加密币不进本闸
	}
	nowMs := gateNowMs(ctx) // [P0-D1] 实盘墙钟判窗; 回测 ctx.NowMs
	t := time.UnixMilli(nowMs).In(AsiaShanghai)
	m := t.Hour()*60 + t.Minute()
	spec, tag := g.hours, "全年"
	if g.summer != "" || g.winter != "" || g.weekend != "" {
		sd := sessionDay(t) // [P2-6] 会话日归属统一走共享 helper(原 hour<7 与 usOpenDst 的 hour<6 分裂)
		spec, tag = g.winter, "冬令"
		if sd.Weekday() == time.Saturday || sd.Weekday() == time.Sunday {
			spec, tag = g.weekend, "周末"
		} else if usDST(nowMs) {
			spec, tag = g.summer, "夏令"
		}
		if spec == "" {
			// [P2-5 逐窗回退] 选中窗空(如只配夏令) → 回落旧键 hours(全年单窗, 兼容旧行为);
			//   hours 也空 = 该窗 off(放行)。旧实现在此直接放行 = 注释承诺的回退没落地。
			spec, tag = g.hours, "全年回退"
		}
	}
	if spec == "" {
		return true, ""
	}
	for _, seg := range strings.Split(spec, ",") {
		a, b, ok := parseHHMMRange(seg)
		if !ok {
			return false, "us_open_stock_block " + tag + " 窗口串解析失败(禁开): " + seg // [P1-D2] 坏串 fail-closed
		}
		if inWindow(a, b, m) {
			return false, "us_open_stock_block " + tag + " 美股代币" + base + " 落在" + seg + "禁开窗"
		}
	}
	return true, ""
}

// stockPanicGate [灾难闸 2026-10-11] 美股币板块普涨禁空。
// [2026-10-19 重判改带拒] 原单点 >pct 全禁: 重判表(gate-audit-1019, run_ab4同款几何, 两档阈值)发现
//
//	60-70%带两臂皆负(真毒带), 70-80%/80%+两臂皆正被误拦 → 改为只禁 (lowPct, pct] 带, 两头放行。
//	带拒臂 vs 无闸/旧70%/0.85: +164/+178 (胜全部) ; 量保留88-89%(砍掉的全是亏钱单)。
//	lowPct<=0 = 旧单点模式(>pct 禁), 向后兼容。
//
// 只管美股币空单 — 加密/多单零影响。广度未知 fail-open(空头侧惯例, 同 BTC30d 未知)。
type stockPanicGate struct{ pct, lowPct float64 }

func (g stockPanicGate) Name() string  { return "stock_panic_breadth" }
func (g stockPanicGate) Enabled() bool { return g.pct > 0 }
func (g stockPanicGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	if g.pct <= 0 || sig.Side != contract.SideSell {
		return true, ""
	}
	base := strings.TrimSuffix(sig.Symbol, "-USDT-SWAP")
	if !stockTokenSet[base] {
		return true, ""
	}
	if !ctx.StockBreadthOK {
		return true, "" // 空头侧未知 fail-open
	}
	b := ctx.StockBreadth24h
	// [P2-2 带拒一致性] 带拒生效前提: lowPct>0 且 lowPct<pct。lowPct>=pct(下沿越过上沿)=配置自相矛盾,
	//   启动已红字(ValidateGateNums), 此处按旧单点模式(>pct 禁)兜底 —— 不让坏带拒把 (pct,100%] 之外的
	//   毒带静默放行。现役 0.6/0.7 合法带拒, 行为不变。
	band := g.lowPct > 0 && g.lowPct < g.pct
	if band {
		if b > g.lowPct && b <= g.pct {
			return false, fmt.Sprintf("灾难闸 美股板块24h上涨占比%.0f%% 落入毒带(%.0f%%,%.0f%%] 禁空",
				b*100, g.lowPct*100, g.pct*100)
		}
		return true, ""
	}
	if b > g.pct {
		return false, fmt.Sprintf("灾难闸 美股板块24h上涨占比%.0f%%>%.0f%% 禁空",
			b*100, g.pct*100)
	}
	return true, ""
}

// IsStockToken 合约(裸名或-USDT-SWAP全名)是否美股代币 — 与闸同源集合, 供引擎侧广度统计用。
func IsStockToken(sym string) bool {
	return stockTokenSet[strings.TrimSuffix(sym, "-USDT-SWAP")]
}

// usOpenDstGate [10-08] 冬夏令自动切换的晚间闸: 按交易时刻自动判断美国是否夏令时,
//
//	夏令用 summer 窗(美股21:30开→21:20收工), 冬令用 winter 窗(美股22:30开→22:20收工)。
//	DST规则(2007+): 3月第二个周日07:00UTC起 ~ 11月第一个周日06:00UTC止。
type usOpenDstGate struct {
	summer  string
	winter  string
	weekend string // [10-09] 周六/周日窗(固定, 不随美东时钟): "23:00-06:00"
}

// usDST 判定时刻是否处在美国夏令时(直接按UTC锚点, 不依赖系统时区)
func usDST(ms int64) bool {
	t := time.UnixMilli(ms).UTC()
	y := t.Year()
	// 3月第二个周日 07:00 UTC
	d := time.Date(y, time.March, 8, 7, 0, 0, 0, time.UTC)
	start := d.AddDate(0, 0, (7-int(d.Weekday()))%7) // 8日所在周日起点=第二个周日
	// 11月第一个周日 06:00 UTC
	d2 := time.Date(y, time.November, 1, 6, 0, 0, 0, time.UTC)
	end := d2.AddDate(0, 0, (7-int(d2.Weekday()))%7)
	return !t.Before(start) && t.Before(end)
}

// sessionDay [P2-6 会话日归属统一] 交易会话日 = 07:00 前属昨晚(周五夜=工作日规则)。
//
//	历史分裂: stockTokenBlockGate 用 hour<7, usOpenDstGate 用 hour<6 —— 两语义唯一分歧区是
//	周六 06:00-06:59(<7 归周五=工作日窗 / <6 归周六=周末窗; 其余钟点两语义同窗)。
//	统一取 <7 = 保守方向: 歧义小时一律按【工作日窗】判(美股币窗 20:00/21:00-07:00 收工更晚、拦得更久;
//	usOpenDst 工作日窗 21:20 起也早于周末窗 23:00 起), 且与"美股币 07:00 开门"的会话日注释同源。
//	[行为不变钉子] 现役配置下两闸在分歧区结果不变(周六06:30 双闸回归测试钉死:
//	美股币闸两种语义都拦(工作日窗 20:00-07:00 / 周末窗 00:00-24:00 都含 06:30),
//	usOpenDst 两种语义都不拦(21:20-06:00 / 23:00-06:00 都不含 06:30) —— 差异只在拦截理由的 tag 文案)。
//	若未来配置让两语义在分歧区产生拦截差异, 以本 helper(hour<7, 工作日窗)为准, 禁止再各自取阈值。
func sessionDay(t time.Time) time.Time {
	if t.Hour() < 7 {
		return t.AddDate(0, 0, -1)
	}
	return t
}

func (g usOpenDstGate) Name() string { return "us_open_block_dst" }

// Enabled [P2-4] weekend 也算开闸键: 旧实现只看 summer/winter, 只配周末窗时整闸被静默跳过
//
//	(周末窗死亡 fail-open)。现役三窗全配, 行为不变。
func (g usOpenDstGate) Enabled() bool { return g.summer != "" || g.winter != "" || g.weekend != "" }
func (g usOpenDstGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	nowMs := gateNowMs(ctx) // [P0-D1] 实盘墙钟判窗; 回测 ctx.NowMs
	t := time.UnixMilli(nowMs).In(AsiaShanghai)
	m := t.Hour()*60 + t.Minute()
	// 会话日: 0点后属昨晚(窗跨午夜); 周六/周日用周末窗(美股休市, 无开盘冲击)
	// [P2-6] 归属阈值统一走 sessionDay(原 hour<6, 与 stockTokenBlockGate 的 hour<7 分裂已并轨)
	sd := sessionDay(t)
	spec := g.winter
	tag := "冬令"
	if sd.Weekday() == time.Saturday || sd.Weekday() == time.Sunday {
		spec = g.weekend
		tag = "周末"
	} else if usDST(nowMs) {
		spec = g.summer
		tag = "夏令"
	}
	if spec == "" {
		return true, ""
	}
	for _, seg := range strings.Split(spec, ",") {
		a, b, ok := parseHHMMRange(seg)
		if !ok {
			return false, "us_open_block_dst " + tag + " 窗口串解析失败(禁开): " + seg // [P1-D2] 坏串 fail-closed
		}
		if inWindow(a, b, m) {
			return false, "us_open_block_dst " + tag + " 北京" + fmt.Sprintf("%d:%02d", t.Hour(), t.Minute()) + " 落在" + seg + "禁开窗"
		}
	}
	return true, ""
}

type volGateKGate struct{ k float64 }

func (g volGateKGate) Name() string  { return "vol_gate_k" }
func (g volGateKGate) Enabled() bool { return g.k > 0 }
func (g volGateKGate) Allow(sig *contract.Signal, st *PortfolioState, ctx contract.MarketCtx) (bool, string) {
	// BTC 1h 振幅 / ATR% > K → 整轮停开 (与实盘 btcVolRatio 同义)
	if st == nil || st.BtcVolRatio <= 0 {
		return true, ""
	}
	if st.BtcVolRatio > g.k {
		return false, "vol spike"
	}
	return true, ""
}
