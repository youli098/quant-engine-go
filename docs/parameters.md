# 参数注册表 — quant-engine-go-v2-refactor

> 每个关键参数标注 **file:line** (2026-10-01 复核当前代码; 并发重构中行号可能漂移, 以符号名/函数名为准)。
> `scripts/deploy_check.py` 的 D 组检查会逐条比对本表关键常量与代码/配置, 改参数必须同步改这里。
> 注意 config.json 里的 `sl_atr_mult / tp_atr_mult / mr_max_hold_min / risk.*` 是旧 mr 策略参数, 与 lr_short (v2 flex) 无关, 不在本表;
> 但 `mr_fee / max_positions / risk.SL_ABS_CAP / risk.MAX_RISK_PCT` 由 deploy_check D 组钉值 (见 §5 已知口径差异)。

## 0. 币池真源

| 项 | 值 | 位置 | 说明 |
|---|---|---|---|
| 币池真源 | **pack.CoinList() = model_pack_mtf7b.json `models` 币表 (419 币, 全量扫描+全量训练)** | `main.go:246` (`cfg.Symbols = pack.CoinList()`); `signal/lr_pack.go:118` (`CoinList()` = `models` 键), 字段 `signal/lr_pack.go:59` | LR 模式下无条件覆盖 config.json 的 symbols |
| `config.symbols` (117 币) | **遗留字段, 不参与判定** | `config.json` | 运行时被 `pack.CoinList()` 覆盖; deploy_check 只给 INFO |
| 阈值 per_coin 覆盖率 | 判 FAIL 线 **< 80%** | `scripts/deploy_check.py` A2 (`thresholds_go.json` per_coin; 缺失时退回 pack 自带 per-coin w/b 模型表) | 全局阈值兜底 `signal/ml_engine.go:294` (`getThreshold`) |
| `sym_pool_150.json` | 运行时不读 | 无 .go 引用 | deploy_check 降 INFO |

## 1. lr_short (LR 空头) — 当前实盘策略

| 参数 | 值 | 位置 | 说明 |
|---|---|---|---|
| 入场阈值 `short_p_long` | **0.30** | `model_pack_mtf7b.json` (thresholds.short_p_long, 单行文件); `models/model_pack_mtf7b.json` (thresholds.short_p_long); `configs/config.flex.json:15` (`"thr": 0.3`); 注释 `signal/lr_pack.go:33` | p_long < 0.30 开空 |
| SL 公式 | **SL% = min(sl_atr × ATR14%, sl_cap_pct)** | `signal/lr_router.go:154-157` (`sl := lre.pack.Execution.SLAtr * atrPct`, cap 截断) | 训练端价格单位口径换算回 % |
| SL 倍数 `sl_atr` | **8** | `model_pack_mtf7b.json` (execution.sl_atr); `models/model_pack_mtf7b.json` (execution.sl_atr); `configs/config.flex.json:19`; 结构体 `signal/lr_pack.go:38` | |
| 双涨空单门槛 `thr_up` **[S3]** | **0.15** | `configs/config.flex.json`; `lr_short/strategy.go` (`pickThr`) | **裁判=BTC30d 与 本币30d 双涨才收紧** conf>0.85 (E28 OOS: 总利润+103% vs S1+74%, 2.74笔/天; E29: 日线采样保留~90%; 用户理论主张"每币有发言权"落地); 任一未知 fail-open; **须限价maker纪律**(每笔0.069%) |
| **边界口径 (统一)** | **一律 conf>0.85 严格 > (不含边界)** | `internal/strategies/lr_short/strategy.go` `pickThr` 注释"[边界口径 统一]" | 决策 p<thr ⇔ conf>1−thr, p==thr 拒绝; 回测 conf≥0.85(含边界)与实盘差=浮点零测度。全文档统一写 conf>0.85, 禁止混写 conf≥0.85 |
| 每币30d趋势簿 | 日线35根 | `engine/coin_trend.go` | 启动灌簿(~2min)+每分钟2币轮询; trendFromDaily 已完成日线30天对比(因果) |
| 急跌段放宽门槛 `thr_strong` | **0.35** | `configs/config.flex.json` (`strategies.lr_short.thr_strong`); `lr_short/strategy.go` (`effThr`) | **[G1]** 池24h<-1% 急跌段 p<0.35 (conf>0.65, 动量延续), 其余 p<0.30; E21 因果回测 (0.80笔/天 +0.132%/笔 PF1.39 6/9段 最差-0.18%) |
| **[U2] 空头涨段闸** | 仅超高分 | `lr_short/strategy.go` `pickThr` | 涨段 p<0.15(conf>0.85) 才开 (U2 落地 2026-10-01, E22 7/9段+0.115%PF1.32); BTC30d = 已完成日线 vs 30日前 (因果) |
| **[G1] 多头三闸** | 0.90 + 共识 + 时段 | `engine/v2_bridge.go` `g1LongBlock` | ①rel12up≥**0.90**(flex thr) ②LR共识 p_up≥**0.6**[E34"必须赞成"] (同bar; 训练段+16→31%/测试+123→130%, 全指标无伤) ③北京21-23禁多 + **BTC30d涨段才开**(未知 fail-closed) |
| **[G1] BTC30d 因果趋势簿** | 30分钟节流 | `engine/btc_trend.go` | REST 1D×40 (GetCandles 丢未收盘bar=天然因果), trendFromDaily 单测覆盖 |
| regime 定义 | **全池 24h 收益中位 > 0** | `engine/v2_bridge.go` (`feedRegime`/`poolRegime`/`medianOf`) | trailing 24h 已收盘 5m bar, 无未来函数; 窗口敏感性 6/12/24/48h 结论稳 (plan_robust) |
| SL 上限 `sl_cap_pct` | **8** | `model_pack_mtf7b.json` (execution.sl_cap_pct); `models/model_pack_mtf7b.json` (execution.sl_cap_pct); `configs/config.flex.json:20`; `signal/lr_pack.go:39` | LEV10 强平距×0.8 |
| TP 公式 | **TP% = tp_atr × ATR14% (无上限)** | `signal/lr_router.go:159` (`tp := lre.pack.Execution.TPAtr * atrPct`) | |
| TP 倍数 `tp_atr` | **16** | `model_pack_mtf7b.json` (execution.tp_atr); `models/model_pack_mtf7b.json` (execution.tp_atr); `configs/config.flex.json:21`; `signal/lr_pack.go:40` | root 与 `models/` 副本一致 (deploy_check B3 PASS); exp179 预注册基线口径 (TP12 已否决) |
| HOLD `max_hold_min` | **360 min** | `model_pack_mtf7b.json` (execution.max_hold_min); `models/model_pack_mtf7b.json` (execution.max_hold_min); `configs/config.flex.json:22` (`hold_min`); 结构体 `internal/contract/types.go:21`, `signal/lr_pack.go:41` | = 72 × 5m bar (回测 `bt_filters2.py` HOLD_BARS=72) |
| 杠杆 `lev` | **10** | `model_pack_mtf7b.json` (execution.lev); `models/model_pack_mtf7b.json` (execution.lev); `configs/config.flex.json:4` (`account.leverage`) | |
| 成本 `cost_bp` | **21.32 bp/笔** | `model_pack_mtf7b.json` (execution.cost_bp); `models/model_pack_mtf7b.json` (execution.cost_bp); `configs/config.flex.json:6`; 字段定义 `internal/config/config.go:36`, `signal/lr_pack.go:45` | 判赢口径用费后 PF |
| 仓位 `stake` / `max_pos` | 0.1 / 5 | `model_pack_mtf7b.json` (execution); `configs/config.flex.json:3,5` | 回测不模拟 max_pos (已知近似) |
| 同 bar SL/TP 双触发 | **先 SL (保守)** | 回测约定 `scripts/backtest/bt_filters2.py` (bar 内先查 high≥sl_px) | 实盘由单品种单笔出场链决定 |

## 1.5 空单拦截闸与持仓超时口径 (2026-10-21 落地)

| 项 | 值/语义 | 位置 | 证据 |
|---|---|---|---|
| 拉盘禁空 `short_pump_mom24_pct` | **45.0** (%), 全天 24h 涨幅 > 45% 禁开空(只拦空; 严格大于, 恰等于放行; 无24h数据 fail-open) | `configs/config.flex.json` gates; 闸 `internal/risk/gate_basic.go` `shortPumpMom24Gate`; 接线 `internal/risk/gate.go` | 12窗两时代: C45 组合连乘 1176→4583; 单臂邻域 35/40/45/50 全胜基线(30 反噬); DOOD 10-21 三连损 -119U(mom24 +12/+76/+87%) |
| 空单时段禁开 `short_block_hours` | **"06:00-07:00"** (北京, [a,b) 含头不含尾; 只拦空; 坏串 fail-closed) | `configs/config.flex.json` gates; 闸 `internal/risk/gate_basic.go` `shortHourBlockGate` | 45天真账 06 时空单 24笔/33%胜率/-112.5U(全天最毒), 同时段多单 20笔/65%/+0.54U 无毒; 回测 B1 连乘 1176→3875; **B2 延到08点 646<1176 反噬, 严禁延长** |
| 持仓超时(策略声明值) | lr_long **180min** / lr_short 360min / funding_short 360min; 策略声明值权威(HoldFixed), 不吃 ATR分桶/HOLD_SCALE/MAX_HOLD_MIN env 碾压 | `signal/signal.go` `HoldMin`; `engine/v2_bridge.go` 接线; `trade/executor.go` `holdMaxMinFor` | 修复前 config.lr_long.hold_min=180 从未生效(X21判决出场几何没落地), 实盘一切多单 360min 才平 |
| 持仓超时(未声明, 含手动/恢复仓) | **多180min / 空360min**(2026-10-21 用户拍板同口径; HoldFixed 权威值; 重启导入即生效, 已过180的多单会在启动后立刻到点平) | `trade/executor.go` `recoveredHoldMinLong/Short` + 导入路径 `HoldFixed: true` | 修复前恢复仓走旧链(env 360)→手动多单 6h 才平(ISRG/FWDI/IREN 实证) |
| TP 价可挂单保证(10-21 IRYS事故) | 空单 TP 价钳到 ≥1% 入场价(99% TP); TP=999 保留"不挂止盈"标记但挂单层用极远TP占位(空=1%价/多=2×价)走双腿OCO; **单腿 trigger 路径废止**(OKX 拒 trigger+reduceOnly=51205 必败) | `trade/executor.go` `calcStopsRef` + `placeholderTP`; `okx/client.go` `PlaceTriggerOrder` 留档勿用 | IRYS ATR3.53%→TP=36×ATR=127%→TP价=0→trigger 51205×4→裸奔12s被看门狗强平(开仓58秒被平, -0.6U) |

## 2. 强平收窄 (杠杆定 SL)

| 项 | 值/公式 | 位置 |
|---|---|---|
| 强平距 | `liqDist = (1/lev − mmr) × 100` | `trade/executor.go:284` |
| 收窄触发 | 仅当 SL 会落到强平线外才收窄 | `trade/executor.go:260-296` (`clampSLToLiquidation`) |
| 收窄公式 | `SL = min(原SL, max(0.95 × liqDist, min(0.2, 0.9 × liqDist)))` | `trade/executor.go:319-335` (`clampSLTarget`), `safetyRatio = 0.95` @ :320, `minSL = min(0.2, liqDist*0.9)` @ :322 |
| 兜底 | `liqDist ≤ 0` 时 SL 压到 0.5% | `trade/executor.go:285-288` |
| 历史判据 | 20 档汇总: 无条件收窄 -447%, 只在越界时收窄 +976% → 判据是"是否越界", 不是一律打折; 0.95 触发阈值更保守版本已否决 (-523%) | `trade/executor.go:260-278` 注释 |

## 3. 多头策略 (lgb_long / lgb_long_r12, 非本表重点)

| pack | sl_atr | sl_cap_pct | tp_atr | max_hold_min | 位置 |
|---|---|---|---|---|---|
| `model_pack_mtf7b.json` | 8 | 8 | **16** | **360** | execution 段 (root 与 models/ 副本一致, deploy_check B3 PASS) |
| `model_pack_lgb_long.json` | 8 | 8 | 24 | 240 | execution 段 (root 与 models/ 副本一致) |
| `model_pack_lgb_long_rel12.json` | 8 | 8 | 24 | 240 | execution 段 |

## 4. 回测口径与近似

见 `scripts/backtest/README.md`: 21.32bp 成本、SL=min(8×ATR%,8)、TP=16×ATR%、HOLD=72bar、同 bar 先 SL;
已知近似 = 非复利、无 max_pos/冷却/点差、mmr 固定 0.5%。

## 5. 已知口径差异 (2026-10-01 盘点)

### 5.1 盈亏三口径 (同一笔交易三个数, 不可互换、不可对拍)

| # | 口径 | 字段 | 公式 | 出处/用途 |
|---|---|---|---|---|
| ① | 价格涨跌% | `trades.pnl_pct` / API 行 `pnl_pct` (旧字段) | (exit−entry)/entry×100×方向, **未乘杠杆、未扣费** | `trade/executor.go:539-540` (`pnl*100`); 回测 `bt_filters2.py` 的 SL/TP/HOLD 全部是此口径; 前端"收益率"列同口径 (JS 现算) |
| ② | 保证金收益率% = **真实 pnl_pct** | API 行 `pnl_pct_real` (2026-10-01 新增) | ① × 实际杠杆 (`trades.leverage`, 降档后实值), 未扣费 | 对占用保证金的真实回报率; 老行杠杆缺失时为 null |
| ③ | 美元盈亏 | `trades.pnl` / API `pnl`; `trade_pnl_pct` (**旧误名, 值是 USD**) | realizedUSD = ①% × 名义值 (size×entry×ctVal) | `trade/executor.go:402` `realizedUSD`; 对账 `UpdateTradeTruth` 后覆盖为 OKX 真账 (含真实费) |

API 兼容约定: 旧字段一律保留原值 (`pnl_pct` / `trade_pnl_pct` / `pnl`), 新口径另加新键
(`pnl_pct_real` / `trade_pnl_usdt`), 前端未切换前两套键并存。

### 5.2 杠杆口径 (intent vs 实值)

| 键 | 口径 | 出处 |
|---|---|---|
| `GetStatus.leverage` / `leverage_intent` | **intent** = 用户/配置设置值 (`Engine.SetLeverage` 写入) | `engine/engine_api.go` |
| 持仓 `lever` / `leverage_actual`, trades 行 `leverage` | **实值** = 开仓实际生效杠杆 (交易所限额降档后) | `okx.Position.Leverage`; `trade/executor.go:997` |

降档发生在 `trade/executor.go` `OpenPosition` (SetLeverage 超限时 lv 档位下调 + size 同步缩放)。

### 5.3 成本/费用口径

| 值 | 口径 | 出处 |
|---|---|---|
| `mr_fee = 0.0004` (4bp/边, 双边 8bp) | 实盘记账费率 (executor/signal 用) | `config.json`, `config/config.go:79` |
| `cost_bp = 21.32` bp/笔 | 回测**打包**成本 = 费率+点差+滑点近似, 须 ≥ 双边费率 8bp (deploy_check D 组断言一致) | `model_pack_mtf7b.json` execution; `configs/config.flex.json:6` |
| 10bp | 实测参考口径 (bt 报告双列) | `scripts/backtest/bt_filters2.py` COSTS |

`trades.fee` 列口径不纯: 未对账行 = mr_fee 费率估算 (0.0004); 对账真账回写行 (`UpdateTradeTruth`) = OKX 真实费 (USD 金额)。

### 5.4 对账报告路径 (不变)

`reports/reconcile_YYYYMMDD.txt` 保持不变 — `trade/reconcile.go:801` `WriteReconcileReport` (追加写);
手动 CLI `cmd/reconcile`、引擎 24h 自动对账 `engine/reconcile_hook.go` 共用同一路径。只读对账 + 只打告警, 不改账。

### 5.5 前端占位问题 (只记录不改, 2026-10-01)

- `handlers_api.go handleTrades` (`/api/account/trades`) 返回空占位 `{"data": []}`;
- `handlers_api.go handleContractInfo` (`/api/contract/info`) 返回空对象占位;
- `frontend/app_v49.js:227` `trade_pnl_pct: '0.00'` 占位初值, 且按百分比消费后端美元口径 (应改用 `trade_pnl_usdt` / `pnl_pct_real`);
- `/api/trades?limit=100` 的 limit 参数未被后端消费 (`handleTradeHistory` 固定 50);
- 持仓表 `cost_known` 为假时显示"成本未知"占位分支 (`frontend/index.html` 收益率列)。

## 维护规则

1. 任何参数改动 = 同步改 ①对应配置/代码 ②本表 ③`scripts/backtest/bt_filters2.py` 常量 ④跑 `scripts/deploy_check.py` 直到 D 组全 PASS。
2. root 与 models/ 下同名 model pack 的 execution 必须逐字段一致 (deploy_check B3), 不一致即 FAIL。
3. 新参数入表必须写清 file:line 与口径含义, 禁止只写数值。
4. deploy_check D 组同时钉住 `configs/config.flex.json` gates 整段、`risk.SL_ABS_CAP=6`、`risk.MAX_RISK_PCT=0.12`([10-13] 0.07→0.12 恢复满仓分配)、`max_positions=4`、`mr_fee=0.0004` 及 mr_fee↔cost_bp 一致性; B2 对 `models/model_hash.txt` 只读复核, 不回写。
