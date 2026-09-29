# scripts/backtest — LR 空头过滤器回测

对齐 quant-engine-go-v2-refactor 实盘口径的多臂对照回测 + 统计严谨化工具。

## 文件

| 文件 | 作用 |
|---|---|
| `bt_build_cache.py` | 从 exp077_pool_npz 一次性构建 .npy mmap 缓存 (H/L/CL/ATR/PV/OK/timeline/syms + PV_lrshort) |
| `bt_filters2.py`   | 6 主臂 + 5 变体臂 + 2 强平敏感性臂的对照回测, 输出 `bt_filters2_report.txt` |
| `stats.py`         | 统计严谨化: bootstrap 置信区间 / Bonferroni / Benjamini-Hochberg / 两臂 permutation test |
| `tests/test_stats.py` | stats.py 的构造数据单测 (`python -m pytest scripts/backtest/tests`) |

## 数据源 (E:/quant-cache/exp077_pool_npz/)

- **sig_lrshort_full.npz — 实盘口径信号流 (被验证对象)**。PV_lrshort 由此对齐生成, 所有判赢结论只认这路信号。
- **sig_mtf7b.npz — 旧信号流, 禁止用作验证**。仅提供价格/ATR/OK/timeline/syms 底座 (bt_build_cache.py 只取这些数组);
  它的 PV 在报告里仅作对照列, 不作为验证口径 (旧流曾在调参窗上过拟合, 见 docs/preregistration.md 教训)。

## 回测口径 (与实盘参数严格对齐)

- 入场: `p_long < 0.30` (model_pack_mtf7b.json `thresholds.short_p_long`), 信号 bar 收盘价成交, 空单。
- 成本: **21.32bp**/笔 (包 `execution.cost_bp`, 费后 PF/净盈亏主口径); 另列 10bp 实测口径作参考。
- 止损: **SL% = min(8 × ATR14%, 8%)** (`sl_atr=8`, `sl_cap_pct=8`; signal/lr_router.go:153-156), 再经强平收窄
  `SL = min(SL, max(0.95×liqDist, min(0.2, 0.9×liqDist)))`, `liqDist = (1/lev − mmr) × 100`
  (trade/executor.go:230-272; 回测 lev=10, mmr=0.5%)。
- 止盈: **TP% = 12 × ATR14%**, 无上限 (`tp_atr=12`; signal/lr_router.go:157)。
- 超时: **HOLD = 48 × 5m = 240min** 硬平 (`max_hold_min=240`)。
- 同 bar SL/TP 双触发: **按先 SL** (保守口径)。

## 已知近似 (结论引用时必须带上)

1. **非复利**: 盈亏按每笔 % 名义直接累加, 不随权益放大/缩小仓位。
2. **无 max_pos / 冷却 / 点差**: 不模拟 `max_pos=5` 并发上限、亏损冷却、盘口点差与滑点; 成本 21.32bp 是这些摩擦的打包近似。
3. mmr 固定 0.5% (主流币 tier1 近似), 未按币种档位取值。
4. 时间用本地时区小时做时段切分 (昼 06-22 / 夜 22-06 / 禁空窗 23-06, CST)。

## 用法

```bash
# 1) 一次性构建缓存 (~1GB, 需 E:/quant-cache/exp077_pool_npz)
EXP077_NPZ_DIR=E:/quant-cache/exp077_pool_npz \
BT_CACHE=<缓存目录> python scripts/backtest/bt_build_cache.py

# 2) 回测 (多进程, 数十秒)
BT_CACHE=<缓存目录> BT_OUT=<报告目录> python scripts/backtest/bt_filters2.py

# 3) 统计
python -m pytest scripts/backtest/tests -q
```

环境变量 (均有默认值, 不设也能跑):

| 变量 | 默认 | 说明 |
|---|---|---|
| `EXP077_NPZ_DIR` | `E:/quant-cache/exp077_pool_npz` | npz 数据目录 |
| `BT_CACHE` | `<本目录>/btcache` | mmap 缓存目录 |
| `BT_OUT` | `<本目录>` | 回测报告输出目录 |

Python: `D:/python3.13.7/python.exe` (numpy 2.4.x)。数据完整性用 `scripts/check_data.py` 先行校验。
