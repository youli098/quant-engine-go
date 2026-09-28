package signal

// [2026-09-13] 扫描摘要统计 —— 让"为什么没信号"一眼可见。
//
// 背景: 引擎只在**信号通过时**打 [信号] 日志, 没有候选时全程静默。
// 于是"信号少"这个现象在日志上与"主循环卡死"/"全被闸门拦掉"/"ML没被调用"
// 完全无法区分, 09/13 排查花了近半小时。
//
// 这里在每次 ML 推理后累计 (最大值, 次数), 引擎每 5 分钟取一次并打印:
//   [扫描摘要] 近N次推理 最大lp=0.47 最大sp=0.52 超阈值候选=3
// 判读:
//   - 次数=0        -> 主循环没在评估 (跳过了/卡住了)
//   - 有次数但lp很低 -> 管线正常, 模型就是够不着阈值 (最健康的一种"没信号")
//   - 有超阈值候选但没 [信号] -> 被下游闸门(时段/veto/门控)拦了
import (
	"math"
	"sync/atomic"
)

var (
	_sstN  atomic.Int64
	_sstL  atomic.Uint64 // float64 bits of max long prob
	_sstS  atomic.Uint64 // float64 bits of max short prob
	_sstHi atomic.Int64  // 本次窗口内 过阈值(lp>=longThr 或 sp>=shortThr) 的次数(粗看是否够到阈值)
	// [2026-09-14] 过阈值的判定门槛改为可设置, 由引擎在加载 thresholds_go.json 后注入。
	//   旧实现写死 0.50: 与"实际决策阈值"脱节(今天把 short 从 0.50 提到 0.51 后,
	//   摘要仍按 0.50 统计并打印"阈值long=0.51/short=0.50", 让人误以为改动没生效)。
	_sstThrL atomic.Uint64
	_sstThrS atomic.Uint64
)

// SetScanThresholds 注入实际决策阈值(来自 thresholds_go.json 或 v2桥), 影响 [_sstHi] 的统计口径。
//
// 阈值语义:
//   thr >  0  : 固定分数阈值, RecordScanProb 按 lp>=lt / sp>=st 计「过阈值」
//   thr == 0  : 未注入, 回落 0.50 (旧行为, 保证不注入也能工作)
//   thr <  0  : 滚动分位门哨兵 (如 lgb_long_r12 的 Threshold()=-1),
//               该侧不参与「过阈值」计数 —— 否则会被强转成 0.50/0.00
//               造出「假过阈值」统计 (2026-09-25 事故同类)。
//
// 禁止对 thr<0 再做 <=0 → 0.50 强转: 那是另一套决策口径, 不是分数。
func SetScanThresholds(longThr, shortThr float64) {
	if longThr == 0 {
		longThr = 0.50
	}
	if shortThr == 0 {
		shortThr = 0.50
	}
	_sstThrL.Store(math.Float64bits(longThr))
	_sstThrS.Store(math.Float64bits(shortThr))
}

// GetScanThresholds 返回当前统计所用的阈值(供日志打印, 保证"统计口径"与"决策口径"一致可见)
func GetScanThresholds() (longThr, shortThr float64) {
	return math.Float64frombits(_sstThrL.Load()), math.Float64frombits(_sstThrS.Load())
}

// RecordScanProb 每次 ML 推理后调用（只统计, 不产生日志）
// 「过阈值」只对 thr>0 的固定阈值侧计数; thr<0 (滚动门) 的侧跳过比较,
// 避免用错误口径把每一次推理都算成过线。
func RecordScanProb(lp, sp float64) {
	_sstN.Add(1)
	lt, st := GetScanThresholds()
	hit := false
	if lt > 0 && lp >= lt {
		hit = true
	}
	if st > 0 && sp >= st {
		hit = true
	}
	if hit {
		_sstHi.Add(1)
	}
	for {
		old := _sstL.Load()
		if lp <= math.Float64frombits(old) {
			break
		}
		if _sstL.CompareAndSwap(old, math.Float64bits(lp)) {
			break
		}
	}
	for {
		old := _sstS.Load()
		if sp <= math.Float64frombits(old) {
			break
		}
		if _sstS.CompareAndSwap(old, math.Float64bits(sp)) {
			break
		}
	}
}

// TakeScanStats 取走并重置本窗口统计
func TakeScanStats() (n int, maxL, maxS float64, hi int) {
	n = int(_sstN.Swap(0))
	hi = int(_sstHi.Swap(0))
	maxL = math.Float64frombits(_sstL.Swap(0))
	maxS = math.Float64frombits(_sstS.Swap(0))
	return
}
