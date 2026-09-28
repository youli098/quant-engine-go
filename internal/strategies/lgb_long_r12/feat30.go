// Package lgb_long_r12 — rel12 多头策略 (1h 标签折外模型 + 滚动分位门)
//
// 与 lgb_long 的差异:
//   1. 特征 30 维 = 34 维去掉 4 个毒特征 (ret576/ret1152/量比×2), 列序与
//      rel12 训练 (_train_lgb_pool_rel12.py, feats27 rel24 版 + mom3) 严格一致.
//   2. 开仓门 = 池化滚动分位: 当前分数 ≥ 过去 30 天全体主流币分数的 99 分位
//      (与回测 _grid_majors_exit.py --roll_q 同源; 当日样本不进当日阈值).
//   3. 出场: SL6/TP12 ATR$, 最长持有 120min (2h), 与训练标签的结算规则一致.
package lgb_long_r12

import (
	"quant-engine/internal/contract"
	lgb_long "quant-engine/internal/strategies/lgb_long"
)

// rel12From34 把 34 维引擎特征映射为 rel12 训练的 30 维输入.
// 映射表 (rel12 idx → Go 34 idx):
//
//	0-4   → 0-4    (ret 1,3,6,12,288)
//	5-7   → 7-9    (e20d, e50d, slope)        跳过 5,6 (ret576/1152 毒)
//	8-11  → 10-13  (z24, z96, rsi14, stoch)
//	12-14 → 14-16  (a14, a14/a56, bbw)        跳过 17,18 (量比×2 毒)
//	15-17 → 19-21  (up, dn, body)
//	18-23 → 22-27  (H1 六个)
//	24-26 → 28-30  (H4 三个)
//	27-29 → 31-33  (mom 三个)
func rel12From34(f34 *[34]float64) [30]float64 {
	var f [30]float64
	copy(f[0:5], f34[0:5])
	copy(f[5:8], f34[7:10])
	copy(f[8:12], f34[10:14])
	copy(f[12:15], f34[14:17])
	copy(f[15:18], f34[19:22])
	copy(f[18:24], f34[22:28])
	copy(f[24:27], f34[28:31])
	copy(f[27:30], f34[31:34])
	return f
}

// ExtractLGBRel12Features rel12 的 30 维特征 (复用已 parity 验证的 34 维提取).
func ExtractLGBRel12Features(c5m, c1H, c4H []contract.OHLC, nowMs int64, poolMom [3]float64) (feats [30]float64, ok bool) {
	f34, ok := lgb_long.ExtractLGBLongFeatures(c5m, c1H, c4H, nowMs, poolMom)
	if !ok {
		return feats, false
	}
	return rel12From34(&f34), true
}
