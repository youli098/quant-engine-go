package trade

// [2026-11-20] 开仓「盘口偏离」闸的两个纯函数 —— 抽出来便于单测直测生产实现
// (项目惯例: spreadTooWide / calcStopsRef 同款, 禁止测试里另写一份公式)。

// maxDevRefPx 选择偏离闸的基准价。
//
//	refPx  = 信号生成时所用「最后已收盘 5m Close」(signal.Signal.RefPx, v2_bridge 注入)
//	livePx = 下单那一刻的实时价(currentPrice)
//
// 为什么必须用 refPx: 实时价与盘口永远几乎相等, 拿它当基准 devPct≈0, 这道闸从上线
// 起就没触发过(等于没装)。refPx 才是"信号算在哪根 K 线上、本该成交在哪"。
//
// refPx<=0 表示该信号没带基准(旧路径 / LGB 等非 v2 策略 / 降级) → 回退 livePx,
// 行为与改造前逐位一致。
// mode=="live" 是运行期回退开关(env MAX_DEV_REF=live), 不改代码即可恢复旧口径。
func maxDevRefPx(refPx, livePx float64, mode string) float64 {
	if mode == "live" || refPx <= 0 {
		return livePx
	}
	return refPx
}

// devFromRefPx 计算「不利方向」的偏离百分比(正数 = 这笔吃亏了)。
//
//	做多: 卖一 ask 高于基准 → 买贵了;
//	做空: 买一 bid 低于基准 → 卖便宜了。
//
// 有利方向返回负数 —— 调用方按 devPct > 阈值 判拒单, 所以好价永远不会被误伤。
// refPx<=0 时返回 0(调用方本就要求 refPx>0, 这里是双保险)。
func devFromRefPx(side string, bid, ask, refPx float64) float64 {
	if refPx <= 0 {
		return 0
	}
	if side == "buy" {
		return (ask/refPx - 1) * 100
	}
	return (1 - bid/refPx) * 100
}
