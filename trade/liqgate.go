package trade

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"quant-engine/okx"
)

// ============================================================================
// [2026-11-09 流动性闸]
//
// 问题: 策略按 K 线出信号, 完全不知道这个币的盘口能不能装下这一单。
//   2026-11-09 实测: 12 个美股代币在影子账里 21 笔账面 +127.6U, 按 400 档实测滑点
//   算要付 258.3U → 净 −130.7U(占影子 16.3% 的利润, 实际 −16.7%)。
//   其中 ROK 首档买盘只有 $4, 而计划每笔名义 $1,243。
//
// 做法: 开仓前拉一次 400 档盘口, 算「吃满这一单」的 VWAP 滑点, 往返(=单边×2)
//   超过阈值(LIQ_MAX_SLIP_BP, 默认 50)就拒开; 放行时把挂单价从「第一档最优价」
//   改成「吃满价」——限额挂在第 N 档, 1~N-1 档价格更优会立即撮合, 成交额≈计划名义。
//
// 阈值依据: 策略每笔毛利 +0.683%(已扣手续费), 单笔盈亏平衡点 68.3bp;
//   50bp 留 18bp 净利。回测(POSX0.698/含逐币实测滑点): 笔数 −3.6% / 每笔 +0.551%
//   vs +0.512% / MDD −26.3% vs −26.8% / 总利润 +3.8%。
// ============================================================================

var (
	liqGateOn    atomic.Bool
	liqMaxSlip   atomic.Uint64 // math.Float64bits(往返滑点上限, bp) — [11-11 起语义=缩单线]
	liqMinNotion atomic.Uint64 // math.Float64bits(缩单绝对下限$, 低于它拒开; 默认 10=交易所最小单级)
	liqMinFill   atomic.Uint64 // math.Float64bits(缩单相对下限: 缩后 < 计划x此比例 即拒开; 0=关闭)
	// [11-17 分腿] 美股代币专用缩单相对下限; 0 = 回落 liqMinFill。
	liqMinFillStock atomic.Uint64
	liqSnapDir   atomic.Value  // string
)

// SetLiqGate [启动注入] 与 SetObserveOnly 同一模式: main 里读完 config 立刻设,
// 必须在 engine 启动扫描前调用。snapDir 为空走默认目录。
// [2026-11-11 缩单闸] maxSlipBP 语义变更: 不再是"过线拒开", 而是"单子往哪缩"的目标线;
//
//	超线 → 缩到线内最大量开小单; 缩完 < minNotional 才拒(默认 $10)。
func SetLiqGate(on bool, maxSlipBP float64, snapDir string, minNotional float64) {
	// 阈值 <=0 视为误配(会把每一单都缩到0), 直接关闸 —— 宁可不过滤, 不可全锁死。
	if maxSlipBP <= 0 {
		on = false
	}
	if minNotional <= 0 {
		minNotional = 10
	}
	liqGateOn.Store(on)
	liqMaxSlip.Store(math.Float64bits(maxSlipBP))
	liqMinNotion.Store(math.Float64bits(minNotional))
	if snapDir == "" {
		snapDir = "D:/text/liq_snapshots"
	}
	liqSnapDir.Store(snapDir)
}

// LiqGateEnabled 返回 (是否启用, 缩单线 bp)
func LiqGateEnabled() (bool, float64) {
	return liqGateOn.Load(), math.Float64frombits(liqMaxSlip.Load())
}

// LiqMinNotional 缩单绝对下限($): 缩到不足此值 = 拒开
func LiqMinNotional() float64 {
	return math.Float64frombits(liqMinNotion.Load())
}

// SetLiqMinFillPct [2026-11-11 缩单相对下限] pct = 缩后名义/计划名义 的下限比例。
//
//	0/缺省 = 关闭(旧行为); 负值按 0; >1 按 1。必须在扫描启动前调用(与 SetLiqGate 同时序)。
func SetLiqMinFillPct(pct float64) {
	if pct < 0 || math.IsNaN(pct) {
		pct = 0
	}
	if pct > 1 {
		pct = 1
	}
	liqMinFill.Store(math.Float64bits(pct))
}

// LiqMinFillPct 缩单相对下限比例(0 = 关闭)
func LiqMinFillPct() float64 {
	return math.Float64frombits(liqMinFill.Load())
}

// SetLiqMinFillPctStock [2026-11-17 分腿缩单下限] 美股代币专用缩单相对下限。
//
//	0/缺省 = 不启用(回落通用 LiqMinFillPct); 负值按 0; >1 按 1。与 SetLiqMinFillPct 同时序调用。
//	依据: 三张独立盘口快照 + 3年4床重放, 美股腿 5%→50% 总收益 -1.9%~+0.2%(噪音内),
//	每笔 +2.4~+7%, 近30天单笔 +24~+51%, MDD 不变; 而 CGNX 这类美股代币在 30bp 线内最多 $150。
func SetLiqMinFillPctStock(pct float64) {
	if pct < 0 || math.IsNaN(pct) {
		pct = 0
	}
	if pct > 1 {
		pct = 1
	}
	liqMinFillStock.Store(math.Float64bits(pct))
}

// LiqMinFillPctStock 美股代币专用缩单相对下限(0 = 未配置)
func LiqMinFillPctStock() float64 {
	return math.Float64frombits(liqMinFillStock.Load())
}

// LiqMinFillPctFor 按币类选择缩单相对下限 —— 引擎唯一取值口径。
//
//	美股代币: 专用值 >0 时用专用值, 否则回落通用值; 其余币种: 通用值。
//	默认全 0 时行为与 11-11 版逐字一致(向后兼容)。
func LiqMinFillPctFor(isStock bool) float64 {
	if isStock {
		if v := LiqMinFillPctStock(); v > 0 {
			return v
		}
	}
	return LiqMinFillPct()
}

// ShrinkAllowed 缩单是否可开 —— 引擎唯一裁决点(纯函数, 便于钉边界)。
//
//	shrinkUSD   线内能吃下的最大名义($)
//	plannedUSD  原计划名义($)
//	minNotional 绝对下限(交易所最小单级, 默认 $10)
//	minFillPct  相对下限比例(0 = 只查绝对下限)
//
// 2026-11-11 实盘 ROK 以 4% 计划量($52)占床 4h 只指望 $0.26, 由 minFillPct=0.05 拦下。
func ShrinkAllowed(shrinkUSD, plannedUSD, minNotional, minFillPct float64) bool {
	if shrinkUSD < minNotional {
		return false
	}
	if minFillPct <= 0 || plannedUSD <= 0 {
		return true
	}
	return shrinkUSD/plannedUSD >= minFillPct
}

// LiqLevel 单档盘口(Px=数值价格, PxStr=交易所原样价格串, Sz=张数)
type LiqLevel struct {
	Px    float64
	PxStr string
	Sz    float64
}

// RoundTripSlipBP 纯函数: 逐档吃满 notionalUSD 的往返滑点(bp) + 挂单价。
//
//	levels      按"最优价在前"排列的一侧盘口(买用 asks / 卖用 bids)
//	notionalUSD 计划名义(美元)
//	ctVal       1 张 = 多少个币(必须乘, 否则低价币滑点虚高 4~1000 倍)
//
// 返回 ok=false 表示 400 档全吃完仍不足名义(深度不够)。
// 往返 = 单边 × 2 —— 平仓按同一份深度保守估计。
func RoundTripSlipBP(levels []LiqLevel, notionalUSD, ctVal float64) (slipBP, fillPx float64, fillPxStr string, ok bool) {
	if len(levels) == 0 || notionalUSD <= 0 || ctVal <= 0 {
		return math.Inf(1), 0, "", false
	}
	best := levels[0].Px
	if best <= 0 {
		return math.Inf(1), 0, "", false
	}
	var usd, qty float64
	for _, lv := range levels {
		if lv.Px <= 0 || lv.Sz <= 0 {
			continue
		}
		coin := lv.Sz * ctVal
		usd += coin * lv.Px
		qty += coin
		if usd >= notionalUSD {
			fillPx, fillPxStr, ok = lv.Px, lv.PxStr, true
			break
		}
	}
	if !ok || qty <= 0 {
		return math.Inf(1), 0, "", false
	}
	vwap := usd / qty
	slipBP = math.Abs(vwap/best-1) * 1e4 * 2
	return slipBP, fillPx, fillPxStr, true
}

// ShrinkToSlipBP [2026-11-11 缩单闸] 纯函数: 往返滑点 ≤ maxSlipBP 的最大可开名义 + 该点挂单价。
//
// 语义: 逐档累加, 每加一档算一次 VWAP 往返滑点, 一旦 > maxSlipBP 就停在上一档 ——
// 返回"线内能吃下的最大美元额"。吃满 notionalUSD 都没超线 → 原额返回(=不缩)。
// 盘口深度吃完仍没超线 → 返回盘口全部可吃额(可能 < notionalUSD)。
// 空盘口/非法参数 → (0, +Inf, 0, "")。返回的 slipBP ≤ maxSlipBP(线内), fillPxStr = 停手档挂单价。
//
// [2026-11-11 回测依据] 3年信号流重放(4904笔): 缩单(线30bp/无相对下限) 每笔+0.338% PF1.46
// vs 现状固定50拒开 +0.271% PF1.32(3年拒掉4600个机会); 相对下限30/50/70 全部更差
// (总收益 -43%~-54%), 床位减半高竞争压测排序不变 → 只留交易所最小单做绝对下限。
func ShrinkToSlipBP(levels []LiqLevel, notionalUSD, ctVal, maxSlipBP float64) (shrinkUSD, slipBP, fillPx float64, fillPxStr string) {
	slipBP = math.Inf(1)
	if len(levels) == 0 || notionalUSD <= 0 || ctVal <= 0 {
		return 0, slipBP, 0, ""
	}
	best := levels[0].Px
	if best <= 0 {
		return 0, slipBP, 0, ""
	}
	var usd, qty float64
	lastUSD, lastPx, lastPxStr := 0.0, 0.0, ""
	for _, lv := range levels {
		if lv.Px <= 0 || lv.Sz <= 0 {
			continue
		}
		coin := lv.Sz * ctVal
		usd += coin * lv.Px
		qty += coin
		if qty <= 0 {
			continue
		}
		vwap := usd / qty
		s := math.Abs(vwap/best-1) * 1e4 * 2
		if s > maxSlipBP {
			break // 超线 → 停在上一档
		}
		lastUSD, lastPx, lastPxStr, slipBP = usd, lv.Px, lv.PxStr, s
		if usd >= notionalUSD {
			return notionalUSD, s, lv.Px, lv.PxStr // 吃满且线内 → 不缩
		}
	}
	if lastUSD <= 0 {
		return 0, math.Inf(1), 0, ""
	}
	return lastUSD, slipBP, lastPx, lastPxStr
}

// round2 快照用: 保留两位(不影响交易决策)
func round2(v float64) float64 { return math.Round(v*100) / 100 }

// LiqCheckResult 一次流动性检查的结果
type LiqCheckResult struct {
	SlipBP    float64 // 往返滑点 bp(ok=false 时是 +Inf)
	FillPx    float64 // 吃满价
	FillPxStr string  // 吃满价(交易所原样字符串, 直接挂单)
	BestPx    float64 // 最优价
	Notional  float64
	Bids      int
	Asks      int
	OK        bool
	Reason    string
	// [2026-11-11 缩单闸] ≤阈值滑点的最大可开名义 + 该点挂单价(与上面同一份盘口算出, 零额外请求)
	ShrinkUSD    float64
	ShrinkSlipBP float64
	ShrinkPx     float64
	ShrinkPxStr  string
	// [2026-11-12 可观测] 盘口厚度诊断(纯观测, 不参与任何决策):
	//   BookUSD      = 该方向 400 档累计可吃美元(整条盘口多厚)
	//   FillLevels   = 吃满计划名义需要吃到第几档(0=400 档也不够)
	//   ShrinkLevels = 线内(maxSlipBP)最多能吃到第几档
	BookUSD      float64
	FillLevels   int
	ShrinkLevels int
}

// LiqCheck 拉 400 档 + 算滑点。失败一律 fail-closed(与盘口拿不到就拒单的既有语义一致)。
func (e *Executor) LiqCheck(symbol string, isBuy bool, notionalUSD float64) LiqCheckResult {
	res := LiqCheckResult{Notional: notionalUSD, SlipBP: math.Inf(1)}
	// 模拟盘: 公开 books 返回的是实盘盘口, 与模拟盘撮合价不同源 → 老代码在模拟盘也不查盘口。
	// 这里同样绕过, 否则模拟盘会被真实盘口的薄档位误杀。
	if e.client != nil && e.client.IsDemo() {
		res.OK = true
		res.SlipBP = 0
		res.Reason = "模拟盘跳过流动性闸"
		return res
	}
	// [阶段1 攒数据] 每次闸决策落一行快照, 复用同一次 400 档请求, 零额外成本。
	defer func() {
		_, maxBP := LiqGateEnabled()
		slip := res.SlipBP
		if math.IsInf(slip, 0) || math.IsNaN(slip) {
			slip = -1 // json.Marshal 不支持 Inf
		}
		liqSnapshot(map[string]interface{}{
			"symbol": symbol, "buy": isBuy, "notional": round2(notionalUSD),
			"best": res.BestPx, "slipBP": round2(slip), "fillPx": res.FillPxStr,
			"ok": res.OK, "pass": res.OK && slip >= 0 && slip <= maxBP,
			"shrinkUSD": round2(res.ShrinkUSD), "shrinkSlipBP": round2(res.ShrinkSlipBP),
			"bookUSD": round2(res.BookUSD), "fillLevels": res.FillLevels, "shrinkLevels": res.ShrinkLevels,
			"bids": res.Bids, "asks": res.Asks, "reason": res.Reason,
		})
	}()
	ctVal := e.ctValOf(symbol)
	if ctVal <= 0 {
		res.Reason = "ctVal 缺失(无法把张数换成美元), 拒开"
		return res
	}
	type bookOut struct {
		bids, asks []okx.DepthLevel
		err        error
	}
	ch := make(chan bookOut, 1)
	go func() {
		b, a, err := e.client.GetDepthLevels(symbol, 400)
		ch <- bookOut{bids: b, asks: a, err: err}
	}()
	var got bookOut
	select {
	case got = <-ch:
	case <-time.After(4 * time.Second):
		res.Reason = "400 档盘口查询超时(4s), 拒开"
		return res
	}
	if got.err != nil {
		res.Reason = "400 档盘口获取失败: " + got.err.Error()
		return res
	}
	res.Bids, res.Asks = len(got.bids), len(got.asks)
	side := got.bids // 卖(做空)吃买盘
	if isBuy {
		side = got.asks
	}
	if len(side) == 0 {
		res.Reason = "该方向盘口为空, 拒开"
		return res
	}
	res.BestPx = side[0].Px
	levels := make([]LiqLevel, 0, len(side))
	for _, lv := range side {
		levels = append(levels, LiqLevel{Px: lv.Px, PxStr: lv.PxStr, Sz: lv.Sz})
	}
	slip, fpx, fps, ok := RoundTripSlipBP(levels, notionalUSD, ctVal)
	res.SlipBP, res.FillPx, res.FillPxStr = slip, fpx, fps
	// [2026-11-11 缩单闸] 同一份盘口再算 ≤阈值 的最大可开名义(缩单建议), 深度不足时也带出
	_, maxBP := LiqGateEnabled()
	su, ss, spx, spxs := ShrinkToSlipBP(levels, notionalUSD, ctVal, maxBP)
	res.ShrinkUSD, res.ShrinkSlipBP, res.ShrinkPx, res.ShrinkPxStr = su, ss, spx, spxs
	// [2026-11-12 可观测] 厚度诊断(纯观测, 不参与决策)
	res.BookUSD, res.FillLevels, res.ShrinkLevels = BookDepthStats(levels, notionalUSD, ctVal, maxBP)
	if !ok {
		res.Reason = fmt.Sprintf("400 档深度合计不足, 吃不满 $%.0f", notionalUSD)
		return res
	}
	res.OK = true
	return res
}

// liqSnapshot 盘口快照落盘(阶段1 攒数据用): 每次闸决策一行 jsonl, 复用同一次请求, 零额外成本。
func liqSnapshot(rec map[string]interface{}) {
	v, _ := liqSnapDir.Load().(string)
	if v == "" {
		return
	}
	if err := os.MkdirAll(v, 0o755); err != nil {
		return
	}
	rec["ts"] = time.Now().Format(time.RFC3339)
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	name := filepath.Join(v, time.Now().Format("20060102")+".jsonl")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// BookDepthStats [2026-11-12 可观测] 盘口厚度诊断(纯函数, 不参与任何决策)。
//
//	bookUSD      该方向全部档位累计可吃美元(整条盘口多厚)
//	fillLevels   吃满 notionalUSD 需要吃到第几档(0 = 全档吃完仍不够)
//	shrinkLevels 滑点线内(maxSlipBP)最多能吃到第几档(等于总档数 = 全线内)
//
// 用途: 区分「这一单太大」与「这条盘口根本没量」—— 前者可以缩, 后者缩了也只能开个零头。
func BookDepthStats(levels []LiqLevel, notionalUSD, ctVal, maxSlipBP float64) (bookUSD float64, fillLevels, shrinkLevels int) {
	if len(levels) == 0 || ctVal <= 0 {
		return 0, 0, 0
	}
	best := levels[0].Px
	var accUSD, accQty float64
	for i, lv := range levels {
		if lv.Px <= 0 || lv.Sz <= 0 {
			continue
		}
		coin := lv.Sz * ctVal
		accUSD += coin * lv.Px
		accQty += coin
		if accQty <= 0 || best <= 0 {
			continue
		}
		if fillLevels == 0 && notionalUSD > 0 && accUSD >= notionalUSD {
			fillLevels = i + 1
		}
		if shrinkLevels == 0 && math.Abs(accUSD/accQty/best-1)*1e4*2 > maxSlipBP {
			shrinkLevels = i
		}
	}
	if shrinkLevels == 0 {
		shrinkLevels = len(levels)
	}
	return accUSD, fillLevels, shrinkLevels
}
