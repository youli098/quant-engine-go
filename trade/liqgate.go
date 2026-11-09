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
	liqGateOn  atomic.Bool
	liqMaxSlip atomic.Uint64 // math.Float64bits(往返滑点上限, bp)
	liqSnapDir atomic.Value  // string
)

// SetLiqGate [启动注入] 与 SetObserveOnly 同一模式: main 里读完 config 立刻设,
// 必须在 engine 启动扫描前调用。snapDir 为空走默认目录。
func SetLiqGate(on bool, maxSlipBP float64, snapDir string) {
	// 阈值 <=0 视为误配(会把每一单都判拒), 直接关闸 —— 宁可不过滤, 不可全锁死。
	if maxSlipBP <= 0 {
		on = false
	}
	liqGateOn.Store(on)
	liqMaxSlip.Store(math.Float64bits(maxSlipBP))
	if snapDir == "" {
		snapDir = "D:/text/liq_snapshots"
	}
	liqSnapDir.Store(snapDir)
}

// LiqGateEnabled 返回 (是否启用, 往返滑点上限 bp)
func LiqGateEnabled() (bool, float64) {
	return liqGateOn.Load(), math.Float64frombits(liqMaxSlip.Load())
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