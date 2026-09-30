# 参数注册表 — quant-engine-go-v2-refactor

> 每个关键参数标注 **file:line** (2026-09-29 取自当前代码)。
> `scripts/deploy_check.py` 的 D 组检查会逐条比对本表关键常量与代码/配置, 改参数必须同步改这里。
> 注意 config.json 里的 `sl_atr_mult / tp_atr_mult / mr_max_hold_min / risk.*` 是旧 mr 策略参数, 与 lr_short (v2 flex) 无关, 不在本表。

## 0. 币池真源

| 项 | 值 | 位置 | 说明 |
|---|---|---|---|
| 币池真源 | **pack.CoinList() = model_pack_mtf7b.json `models` 币表 (419 币, 全量扫描+全量训练)** | `main.go:192` (`cfg.Symbols = pack.CoinList()`); `signal/lr_pack.go:118` (`CoinList()` = `models` 键), 字段 `signal/lr_pack.go:59` | LR 模式下无条件覆盖 config.json 的 symbols |
| `config.symbols` (117 币) | **遗留字段, 不参与判定** | `config.json` | 运行时被 `pack.CoinList()` 覆盖; deploy_check 只给 INFO |
| 阈值 per_coin 覆盖率 | 判 FAIL 线 **< 80%** | `scripts/deploy_check.py` A2 (`thresholds_go.json` per_coin; 缺失时退回 pack 自带 per-coin w/b 模型表) | 全局阈值兜底 `signal/ml_engine.go:294` (`getThreshold`) |
| `sym_pool_150.json` | 运行时不读 | 无 .go 引用 | deploy_check 降 INFO |

## 1. lr_short (LR 空头) — 当前实盘策略

| 参数 | 值 | 位置 | 说明 |
|---|---|---|---|
| 入场阈值 `short_p_long` | **0.30** | `model_pack_mtf7b.json` (thresholds.short_p_long, 单行文件); `models/model_pack_mtf7b.json:45`; `configs/config.flex.json:15` (`"thr": 0.3`); 注释 `signal/lr_pack.go:33` | p_long < 0.30 开空 |
| SL 公式 | **SL% = min(sl_atr × ATR14%, sl_cap_pct)** | `signal/lr_router.go:153-156` (`sl := lre.pack.Execution.SLAtr * atrPct`, cap 截断) | 训练端价格单位口径换算回 % |
| SL 倍数 `sl_atr` | **8** | `model_pack_mtf7b.json` (execution.sl_atr); `models/model_pack_mtf7b.json:49`; `configs/config.flex.json:17`; 结构体 `signal/lr_pack.go:38` | |
| 双涨空单门槛 `thr_up` **[S3]** | **0.15** | `configs/config.flex.json`; `lr_short/strategy.go` (`pickThr`) | **裁判=BTC30d 与 本币30d 双涨才收紧** conf≥0.85 (E28 OOS: 总利润+103% vs S1+74%, 2.74笔/天; E29: 日线采样保留~90%; 用户理论主张"每币有发言权"落地); 任一未知 fail-open; **须限价maker纪律**(每笔0.069%) |
| 每币30d趋势簿 | 日线35根 | `engine/coin_trend.go` | 启动灌簿(~2min)+每分钟2币轮询; trendFromDaily 已完成日线30天对比(因果) |
| 急跌段放宽门槛 `thr_strong` | **0.35** | `configs/config.flex.json` (`strategies.lr_short.thr_strong`); `lr_short/strategy.go` (`effThr`) | **[G1]** 池24h<-1% 急跌段 p<0.35 (conf>0.65, 动量延续), 其余 p<0.30; E21 因果回测 (0.80笔/天 +0.132%/笔 PF1.39 6/9段 最差-0.18%) |
| **[U2] 空头涨段闸** | 仅超高分 | `lr_short/strategy.go` `pickThr` | 涨段 p<0.15(conf>0.85) 才开 (U2 落地 2026-10-01, E22 7/9段+0.115%PF1.32); BTC30d = 已完成日线 vs 30日前 (因果) |
| **[G1] 多头三闸** | 0.90 + 共识 + 时段 | `engine/v2_bridge.go` `g1LongBlock` | ①rel12up≥**0.90**(flex thr) ②LR共识 p_up≥**0.6**[E34"必须赞成"] (同bar; 训练段+16→31%/测试+123→130%, 全指标无伤) ③北京21-23禁多 + **BTC30d涨段才开**(未知 fail-closed) |
| **[G1] BTC30d 因果趋势簿** | 30分钟节流 | `engine/btc_trend.go` | REST 1D×40 (GetCandles 丢未收盘bar=天然因果), trendFromDaily 单测覆盖 |
| regime 定义 | **全池 24h 收益中位 > 0** | `engine/v2_bridge.go` (`feedRegime`/`poolRegime`/`medianOf`) | trailing 24h 已收盘 5m bar, 无未来函数; 窗口敏感性 6/12/24/48h 结论稳 (plan_robust) |
| SL 上限 `sl_cap_pct` | **8** | `model_pack_mtf7b.json` (execution.sl_cap_pct); `models/model_pack_mtf7b.json:50`; `configs/config.flex.json:18`; `signal/lr_pack.go:39` | LEV10 强平距×0.8 |
| TP 公式 | **TP% = tp_atr × ATR14% (无上限)** | `signal/lr_router.go:157` (`tp := lre.pack.Execution.TPAtr * atrPct`) | |
| TP 倍数 `tp_atr` | **16** | `model_pack_mtf7b.json` (execution.tp_atr); `configs/config.flex.json:19`; `signal/lr_pack.go:40` | ⚠ `models/model_pack_mtf7b.json:51` 为 24 — 副本不一致, deploy_check B3 判 FAIL, 以 root pack (engine 实际加载) 为准 |
| HOLD `max_hold_min` | **360 min** | `model_pack_mtf7b.json` (execution.max_hold_min); `models/model_pack_mtf7b.json:52`; `configs/config.flex.json:20` (`hold_min`); 结构体 `internal/contract/types.go:21`, `signal/lr_pack.go:41` | = 48 × 5m bar (回测 `bt_filters2.py` HOLD_BARS=72) |
| 杠杆 `lev` | **10** | `model_pack_mtf7b.json` (execution.lev); `models/model_pack_mtf7b.json:53`; `configs/config.flex.json:4` (`account.leverage`) | |
| 成本 `cost_bp` | **21.32 bp/笔** | `model_pack_mtf7b.json` (execution.cost_bp); `models/model_pack_mtf7b.json:56`; `configs/config.flex.json:6`; 字段定义 `internal/config/config.go:31`, `signal/lr_pack.go:45` | 判赢口径用费后 PF |
| 仓位 `stake` / `max_pos` | 0.1 / 5 | `model_pack_mtf7b.json` (execution); `configs/config.flex.json:3,5` | 回测不模拟 max_pos (已知近似) |
| 同 bar SL/TP 双触发 | **先 SL (保守)** | 回测约定 `scripts/backtest/bt_filters2.py` (bar 内先查 high≥sl_px) | 实盘由单品种单笔出场链决定 |

## 2. 强平收窄 (杠杆定 SL)

| 项 | 值/公式 | 位置 |
|---|---|---|
| 强平距 | `liqDist = (1/lev − mmr) × 100` | `trade/executor.go:235` |
| 收窄触发 | 仅当 SL 会落到强平线外才收窄 | `trade/executor.go:211-247` (`clampSLToLiquidation`) |
| 收窄公式 | `SL = min(原SL, max(0.95 × liqDist, min(0.2, 0.9 × liqDist)))` | `trade/executor.go:264-272` (`clampSLTarget`), `safetyRatio = 0.95` @ :265, `minSL = min(0.2, liqDist*0.9)` @ :267 |
| 兜底 | `liqDist ≤ 0` 时 SL 压到 0.5% | `trade/executor.go:236-240` |
| 历史判据 | 20 档汇总: 无条件收窄 -447%, 只在越界时收窄 +976% → 判据是"是否越界", 不是一律打折; 0.95 触发阈值更保守版本已否决 (-523%) | `trade/executor.go:211-229` 注释 |

## 3. 多头策略 (lgb_long / lgb_long_r12, 非本表重点)

| pack | sl_atr | sl_cap_pct | tp_atr | max_hold_min | 位置 |
|---|---|---|---|---|---|
| `model_pack_mtf7b.json` | 8 | 8 | **16** | **360** | execution 段 (root 为准; models/ 副本 tp_atr=24 为遗留, deploy_check B3 已知 FAIL) |
| `model_pack_lgb_long.json` | 8 | 8 | 24 | 240 | execution 段 (root 与 models/ 副本一致) |
| `model_pack_lgb_long_rel12.json` | 6 | 8 | 12 | 120 | execution 段 |

## 4. 回测口径与近似

见 `scripts/backtest/README.md`: 21.32bp 成本、SL=min(8×ATR%,8)、TP=16×ATR%、HOLD=72bar、同 bar 先 SL;
已知近似 = 非复利、无 max_pos/冷却/点差、mmr 固定 0.5%。

## 维护规则

1. 任何参数改动 = 同步改 ①对应配置/代码 ②本表 ③`scripts/backtest/bt_filters2.py` 常量 ④跑 `scripts/deploy_check.py` 直到 D 组全 PASS。
2. root 与 models/ 下同名 model pack 的 execution 必须逐字段一致 (deploy_check B3), 不一致即 FAIL。
3. 新参数入表必须写清 file:line 与口径含义, 禁止只写数值。
