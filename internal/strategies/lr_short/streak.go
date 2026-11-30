package lr_short

import (
	"os"

	"quant-engine/internal/contract"
)

// noStreak1On 开关: env NO_STREAK1_ON, 默认开("0" 关闭)
var noStreak1On = os.Getenv("NO_STREAK1_ON") != "0"

// [2026-11-30 连涨1天禁空] —— 依据见 docs/parameters.md §1.15
//
// dailyStreakUTC 按 UTC 日(00:00)切分 5m 缓存, 返回"截至昨日"的连续上涨天数。
//
//	0 = 昨日跌/平      1 = 昨涨且前日不涨(坑)      2+ = 连涨
//
// 回测(1m 真实路径 / 3621 笔 / 231+184 币):
//   - 连涨 1 天做空每笔 +0.43%, 其余 +1.92% → 差 1.48pp
//   - 12 个日切点(UTC 0~22)全为正, 最强在 UTC 00:00(≈美股收盘后), 最弱 UTC 18:00(美股盘中)
//   - 半年分段 7/7 同向(差 +0.13 ~ +3.20pp)
//   - 禁它: 期末 +43.3%、每笔 +26.5%、PF 1.38→1.51、8 月每笔 −0.62%→0.00%
//
// ⚠ 必须用 UTC 切分。改用北京日(ts+8h)效应只剩 1/3(+1.48pp → +0.50pp)。
// 改这个函数前先读 docs/parameters.md §1.15 与 deploy_check 的 TestStreakUTCContract。
func dailyStreakUTC(c5m []contract.OHLC) (int, bool) {
	if len(c5m) < 288*3 { // 至少要 3 个完整 UTC 日
		return 0, false
	}
	type dayClose struct {
		day   int64
		close float64
	}
	var days []dayClose
	cur := int64(-1)
	for _, c := range c5m {
		d := c.Ts / 86400000 // UTC 日索引(毫秒/一天)
		if d != cur {
			days = append(days, dayClose{d, c.Close})
			cur = d
		} else if len(days) > 0 {
			days[len(days)-1].close = c.Close // 当日最后一根覆盖
		}
	}
	if len(days) < 3 {
		return 0, false
	}
	n := len(days)
	streak := 0
	// 从"昨日"(倒数第 2 天)往前数连续上涨天数; 倒数第 1 天是今日(未收盘, 不用)
	for i := n - 2; i >= 1; i-- {
		if days[i].close > days[i-1].close && days[i-1].close > 0 && days[i].close > 0 {
			streak++
		} else {
			break
		}
	}
	return streak, true
}

// streak1Blocked 连涨1天是否拒开(env NO_STREAK1_ON, 默认开; "0" 关闭)
func streak1Blocked(c5m []contract.OHLC) (bool, int) {
	if !noStreak1On {
		return false, 0
	}
	st, ok := dailyStreakUTC(c5m)
	if !ok {
		return false, 0 // 数据不足 fail-open(池内 419 币均有 >=30 天, 实际触发率 0)
	}
	return st == 1, st
}

// Streak1On 供 v2_bridge 启动日志打印开关状态(验收真值点)
func Streak1On() bool { return noStreak1On }
