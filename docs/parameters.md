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
| 入场阈值 `short_p_long` | **0.30** | `model_pack_mtf7b.json` (thresholds.short_p_long, 单行文件); `models/model_pack_mtf7b.json` (thresholds.short_p_long); `configs/config.flex.json:15` (`"thr": 0.3`); 注释 `signal/lr_pack.go:33` | p_long **≤** 0.30 开空 (含边界, 见下方边界口径) |
| SL 公式 | **SL% = min(sl_atr × ATR14%, sl_cap_pct)** | `signal/lr_router.go:154-157` (`sl := lre.pack.Execution.SLAtr * atrPct`, cap 截断) | 训练端价格单位口径换算回 % |
| SL 倍数 `sl_atr` | **12** | `model_pack_mtf7b.json` (execution.sl_atr); `models/model_pack_mtf7b.json` (execution.sl_atr); `configs/config.flex.json` (lr_short/funding/lgb_long_r12 exec.sl_atr=12); 结构体 `signal/lr_pack.go:38` | **[P1-H 2026-10-21] 历史判决口径 8 已被 2026-10-07 终审(SL12/TP36)取代**; lr_long X21 另用 16 (见 §1.6) |
| 双涨空单门槛 `thr_up` **[S3]** | **0.30** | `configs/config.flex.json` (`strategies.lr_short.thr_up`); `lr_short/strategy.go` (`pickThr`); 注释 `internal/config/config.go` (ThrUp) | **[P1-H 2026-10-21 口径刷新] 现役 0.30 = 与基准同(E55 四臂裁决/终审取消涨段收紧), 旧"0.15=conf>0.85"口径作废**; 双涨仅禁急跌放宽(双涨段不走 thr_strong=0.35); thr_up=0 → 双涨全禁(T4); thr_up>thr 会被 New 钳到 thr+logWarn; 裁判=BTC30d 与 本币30d 双涨 (E28 OOS: 总利润+103% vs S1+74%; E29: 日线采样保留~90%); 任一未知 fail-open |
| **边界口径 (统一)** | **出线 ⇔ p ≤ thr 含边界 ⇔ conf ≥ 1−thr 含边界** | `internal/strategies/lr_short/strategy.go` `pickThr`/`Evaluate` 注释"[边界口径 统一 P2-10]" | **p==thr 出线**(与过线计数 sp≥1−thr 同口径, 10-10 统一, 消 p==thr 计过线却永不出线的缝隙); 旧"严格>不含边界 / conf>0.85"表述是 thr_up=0.15 时代口径, **已作废, 禁止再引用** |
| 每币30d趋势簿 | 日线35根 | `engine/coin_trend.go` | 启动灌簿(~2min)+每分钟2币轮询; trendFromDaily 已完成日线30天对比(因果) |
| 急跌段放宽门槛 `thr_strong` | **0.35** | `configs/config.flex.json` (`strategies.lr_short.thr_strong`); `lr_short/strategy.go` (`effThr`) | **[G1]** 池24h<-1% 急跌段 p≤0.35 (含边界, conf≥0.65, 动量延续), 其余 p≤0.30; **双涨段不放宽**(走 thr_up=0.30); E21 因果回测 (0.80笔/天 +0.132%/笔 PF1.39 6/9段 最差-0.18%) |
| **[U2] 空头涨段闸** | 双涨(非仅超高分) | `lr_short/strategy.go` `pickThr` | **[P1-H 2026-10-21 口径刷新] 现役 thr_up=0.30=与基准同(E55 终审取消涨段收紧), 涨段不再要求超高分**; 双涨(BTC30d涨 且 本币30d涨)唯一效果=禁急跌放宽; 旧口径"涨段 p<0.15(conf>0.85) 才开(U2 落地 2026-10-01, E22 7/9段+0.115%PF1.32)"已被 E55 取代; BTC30d = 已完成日线 vs 30日前 (因果) |
| **[G1] 多头三闸** | 0.90 + 共识 + 时段 | `engine/v2_bridge.go` `g1LongBlock` | ①rel12up≥**0.90**(flex thr) ②LR共识 p_up≥**0.6**[E34"必须赞成"] (同bar; 训练段+16→31%/测试+123→130%, 全指标无伤) ③北京21-23禁多 + **BTC30d涨段才开**(未知 fail-closed) |
| **[G1] BTC30d 因果趋势簿** | 30分钟节流 | `engine/btc_trend.go` | REST 1D×40 (GetCandles 丢未收盘bar=天然因果), trendFromDaily 单测覆盖 |
| regime 定义 | **全池 24h 收益中位 > 0** | `engine/v2_bridge.go` (`feedRegime`/`poolRegime`/`medianOf`) | trailing 24h 已收盘 5m bar, 无未来函数; 窗口敏感性 6/12/24/48h 结论稳 (plan_robust) |
| SL 上限 `sl_cap_pct` | **14**（lr_short；2026-12-02 曾试 20 后回滚：**老包 1m 扫描 14% 是峰值 $113,428**，20% 只 $105,440（−7%）；20% 仅 MDD 好 5.8pp、最低权益 $407→$459。旧 11-21 依据=3年 2408 笔 12→14） | 生产真源 `configs/config.flex.json` (`strategies.lr_short.exec.sl_cap_pct=14`)；`model_pack_A_1024.json` execution 同步 14（仅供自述，不参与几何） | **回测依据（3年 2408笔，含生产两道限仓）**: 每笔 +0.531→+0.609%、PF 1.56→1.69、胜率 83.4→84.0%、总MDD −51.0→−42.7%、2026段MDD −51.0→−36.9%。**风控闸在 CAP14 下首次咬合**（1354笔/56% 均缩至计划 95.6%）已建模，每笔收益未被吃掉。caveat: 近30天 −0.014pp=噪音；单笔最大亏损 −12.6%→−14.6%；单边行情（如 PROS 11-20 涨 16.6%）CAP 放宽救不回只会多亏。**注：本表 `sl_atr`/`tp_atr` 两行仍是 10-07 历史口径（12/36），现行真值 16/72** |
| TP 公式 | **TP% = tp_atr × ATR14% (无上限)** | `signal/lr_router.go:159` (`tp := lre.pack.Execution.TPAtr * atrPct`) | |
| TP 倍数 `tp_atr` | **36** | `model_pack_mtf7b.json` (execution.tp_atr); `models/model_pack_mtf7b.json` (execution.tp_atr); `configs/config.flex.json` (lr_short/funding/lgb_long_r12 exec.tp_atr=36); `signal/lr_pack.go:40` | **[P1-H 2026-10-21] 历史判决口径 16(exp179 预注册)已被 2026-10-07 终审取代(SL12/TP36 宽出场三工具验证)**; lr_long X21 用 24 (见 §1.6); root 与 `models/` 副本一致 (deploy_check B3 PASS) |
| HOLD `max_hold_min` | **360 min** | `model_pack_mtf7b.json` (execution.max_hold_min); `models/model_pack_mtf7b.json` (execution.max_hold_min); `configs/config.flex.json:22` (`hold_min`); 结构体 `internal/contract/types.go:21`, `signal/lr_pack.go:41` | = 72 × 5m bar (回测 `bt_filters2.py` HOLD_BARS=72) |
| 杠杆 `lev` | **固定 4x — `LEVER_FIX` 默认 4 (2026-12-06 用户拍板)**；旧动态 4~15x 保留在代码里，`LEVER_FIX=0` 回滚 | `engine/engine_size.go` `calcDynamicLeverage`: `LEVER_FIX>0` 直接返回该档（只夹合约自身上限与 15 硬顶）；`=0` 走旧 `lever := 4.0 + 11.0*conviction` × 余额/持仓/ATR 三因子。**止损放不下的降档不在这一层** —— 由 `trade/executor.go` `openLeverageCap(SL%/mmr)` 执行层封顶（例 SL 25% → 3x，4x 强平距 23% 装不下） | **依据**: 线上 `margin=min(权益×0.5×SF, 权益/4×0.95)×刹车` 与回测「实盘同构」`SIZE_LEVER=4` 完全同构（12-04 1m/5seeds: 期末 $71,082 / 最低权益 $441 / MDD −33.85% / 每笔 +0.920%）；固定前第 5 单起落 3x、第 6 单起 2x，名义比回测小 11~50%。**杠杆同时是仓位因子**（名义=保证金×杠杆），所以固定 4x 是加仓口径不是显示修正；pack `lev=10` 仍只用于回测/旧链 |
| 成本 `cost_bp` | **21.32 bp/笔** | `model_pack_mtf7b.json` (execution.cost_bp); `models/model_pack_mtf7b.json` (execution.cost_bp); `configs/config.flex.json:6`; 字段定义 `internal/config/config.go:36`, `signal/lr_pack.go:45` | 判赢口径用费后 PF |
| 仓位 `stake` / `max_pos` | 0.1 / 5 | `model_pack_mtf7b.json` (execution); `configs/config.flex.json:3,5` | **`stake` 是死键(§7: 仅透传/日志)**, 实际仓位口径=权益×0.5×强度×余额因子(封顶权益/槽数×0.95); 回测不模拟 max_pos (已知近似) |
| 同 bar SL/TP 双触发 | **先 SL (保守)** | 回测约定 `scripts/backtest/bt_filters2.py` (bar 内先查 high≥sl_px) | 实盘由单品种单笔出场链决定 |

## 1.5 空单拦截闸与持仓超时口径 (2026-10-21 落地)

| 项 | 值/语义 | 位置 | 证据 |
|---|---|---|---|
| 拉盘禁空 `short_pump_mom24_pct` | **45.0** (%), 全天 24h 涨幅 > 45% 禁开空(只拦空; 严格大于, 恰等于放行; 无24h数据 fail-open) | `configs/config.flex.json` gates; 闸 `internal/risk/gate_basic.go` `shortPumpMom24Gate`; 接线 `internal/risk/gate.go` | **[11-07 改回 45]** p分层+闸45 组合五关验证: 闸45 是 p分层的必要搭档(单用 p分层 2025 段 MDD -49.9 顶红线, 加闸45 压回 -34.1; 26 段 MDD -33→-30 反超现役; 近30天 每笔+0.693/MDD-16.6 双优; 组合 4014 笔/+0.822%/PF1.97/WR85.6/亏赢3.02)。历史: 12窗两时代 C45 连乘 1176→4583; 单臂邻域 35/40/45/50 全胜基线(30 反噬); DOOD 10-21 三连损 -119U; 11-02 曾上调 80(单变量口径: 阈值单调收益+MTM回撤-13.9→-12.0), 与 p分层组合后不可对读, 已改回 |
| 空单时段禁开 `short_block_hours` | **""（空 = 关闭；10-23 解禁）** (语义 [a,b) 含头不含尾; 只拦空; 坏串 fail-closed) | `configs/config.flex.json` gates; 闸 `internal/risk/gate_basic.go` `shortHourBlockGate` | 10-23 C门槛(0.27)回测: 放开 6 点档 全期 +19% / MDD 改善 27%; 10-24 包A 0.36 三臂复测: 砍 06:00-06:15 每笔 -8.3bp 且 MDD -23.1→-32.4, 06-07 全禁 每笔 -16.8bp, 移到 08:00 每笔 -12.2bp → **维持解禁**; 旧 0.30 口径「6 点档 -112U」结论作废 |
| 空单入场门槛 `thr` | **0.36**（thr_strong 0.35 / thr_up 0.34；12-02 曾试 0.32 当日回滚，待 11 月 1m 验证再定）| `configs/config.flex.json` strategies.lr_short; `internal/strategies/lr_short/strategy.go` pickThr/effThr | **2026-12-02 0.36→0.32 双窗口证据**：①11 月真实数据(新 PV, 419币/10892根) 155笔→141笔(−9%)，每笔 +0.800%→**+1.280%**、胜率 62.6%→**70.2%**、PF 1.47→**2.01**、MDD −22.7%→**−13.5%**、期末 $785→**$1052(+34%)**；②3 年窗口 1617→1260 笔(−22%)，每笔 +1.612%→+1.642%、胜率 70.4%→**84.4%**、MDD −38.6%→**−30.8%**、撞SL 10.8%→**8.3%**，唯一变差的是期末 $183,728→$101,648(靠 357 笔低质量单堆复利)；③实盘 155 笔按 p 分档: p<0.30 的 12 笔 **+2.82%/笔/零止损/**剔最好一笔仍+2.12%，而 0.34~0.36 那 84 笔(54%) **−149.4U** = 全部亏损来源。**结论: 模型分档单调有效, 0.36 门槛太松** |
| 持仓超时(策略声明值) | lr_long **180min** / **lr_short 1080min(18h, 2026-12-02 1m双窗口验证)** / funding_short 360min; 策略声明值权威(HoldFixed), 不吃 ATR分桶/HOLD_SCALE/MAX_HOLD_MIN env 碾压 | `signal/signal.go` `HoldMin`; `engine/v2_bridge.go` 接线; `trade/executor.go` `holdMaxMinFor`; config `configs/config.flex.json` `strategies.lr_short.exec.hold_min` | 修复前 config.lr_long.hold_min=180 从未生效(X21判决出场几何没落地), 实盘一切多单 360min 才平。**2026-11-28 lr_short 600→720**: 1m 逐笔 8 档密扫(`armcmp6_hold.py`, 2926 笔, 全成本/4床/动态仓位/刹车), 每笔/剔尾后每笔/PF/胜率 **四项随持有时长单调上升**; 720 vs 600 = 期末 $99,805→**$125,843(+26%)** / 每笔 +0.92→**+1.08%** / MDD −31.97→**−29.83%** / 中途最低权益 328→**$429(全表最高)** / 剔尾后每笔 0.84→**1.00**(不是彩票)。依据: 赢家到 10% 浮盈的时刻 P25=162/P50=275/P90=509 分钟, 600min 等于在他们刚起跑时掐掉。⚠️两条边界: ①梯度在数据上限(1200min)仍未走平 → 720 是"框内安全解"不是全局最优, 真要再往上必须先把 1m 窗口从 1200 根拉到 2400 根; ②盘中浮亏尾部同步加深(P95 最大浮亏 21.3%→23.8%, MAE≥14% 占比 11.0%→12.1%), 事件粒度 MDD 看不见这一层。**2026-12-02 lr_short 720→1260**: 1m 逐笔(1812 信号/2000 根窗口/EOD=0/5 种子, 全对齐生产闸门), 期末 $105,734→**$173,920(+64.5%)** / 最低权益 207.2→**325.3(+57%)** / MDD −32.1→**−30.5%** / 每笔 +1.288→**+1.818%**; 月度重置(37 月) 正收益月 28/36→**31/36**、最差月 −33.5%→**−14.5%**、逐月赢 22/36。机制: 超时砍单 869(63%)→563、TRAIL 332→430。代价: 亏单均 −6.70%→**−8.12%**(单笔更痛)。风险不恶化: 深套>10% 27.4%→28.0%、全程水下 5.6%→6.0%。⚠️网格上限 1800min 仍单调 → 1260 是"框内安全解"不是全局最优。**【2026-12-02 当日回滚】** 上线后补跑 11 月真实数据(新 PV 覆盖 11-01~12-02, 419 币 10892 根): 全程 155 笔 hold720 每笔 **+0.800%**/期末 $785(+81%)/MDD −22.7%/撞SL 11.6% vs hold1260 138 笔 每笔 **+0.351%**/期末 $611(+41%)/MDD −28.1%/撞SL 19.6% —— **六项指标全输**; 实盘同期窗口(11-19~12-02) 差距更大: 720 期末 **+52%** vs 1260 **−10%**。子窗口方向相反(11-01~16 1260 赢 +0.43pp, 11-16~28 1260 输 1.23pp)=噪音特征。3 年 1812 信号的优势不成立于当前政权 → 回滚 720 |
| 持仓超时(未声明, 含手动/恢复仓) | **多180min / 空1080min**(2026-10-21 用户拍板同口径; 2026-12-02 曾改 1260 后回滚 720, 再用 1m 双窗口扫描定为 **1080**(3年 720→1080 期末 $103,515→$110,874/每笔 +1.25→+1.56%/胜率 64.1→66.0%/最低权益 212→276; 11月 $250→$302; 600→720→1080 单调上升); HoldFixed 权威值; 重启导入即生效, 已过180的多单会在启动后立刻到点平) | `trade/executor.go` `recoveredHoldMinLong/Short` + 导入路径 `HoldFixed: true` | 修复前恢复仓走旧链(env 360)→手动多单 6h 才平(ISRG/FWDI/IREN 实证)。**常量必须与 `configs/config.flex.json` 的 `lr_short.exec.hold_min` 同步维护**(门闩测试 `TestRecoveredHoldMin_常量与生产对齐`), 否则重启会把在途仓静默降回旧时长 |
| **超时亏损续期** `defaultLossExtX` | **0（2026-11-05 关闭）** → 原 2.0 时：到 hold_max 时浮盈 <**+3%** 则续到 (1+2)×hold_max; lr_short 360min → **上限 1080min(18h)**。期间回到 +3% 落袋、到上限强制平; SL/TP/TRAIL/防裸奔照常。**只对 `pos.LossExtend=true`(仅 lr_short 信号)生效**, extreme_dip_long(780min)/funding_short/恢复仓/手动仓一律不续期。env `LOSS_EXT_X` 可覆盖(0=关) | `trade/executor.go` `defaultLossExtX` / `shouldExtendLossFor` / 超时分支; 资格接线 `engine/v2_bridge.go`(须在 sell 覆盖前取 `cs.Strategy=="lr_short"`)、`signal/signal.go` `LossExtend`、影子落盘 `trade/shadow.go` | 2026-11-03 三窗口回测: 关 3403笔 +0.630% PF1.87 胜率87.0% MDD-47.1% → X=2 3237笔 **+0.710% PF1.96 胜率92.6% MDD-41.6%**(近30天 +0.408→+0.492)。配对 t=3.4(312笔+0.804pp), 第二套逐bar独立实现(基线逐笔偏差 0.000000) t=4.0(339笔+0.726pp); 13季度9正、前后段同向。9/12/18/24h 是平台(每笔+0.691~+0.710=噪音), **X≥4(30h) MDD 崩到 -51.8%**。**2026-11-05 关闭**：上述证据是 TP_ATR=999 口径；按生产几何(TP=max(72×ATR,4%)+blend 模型+拉盘闸80%+日亏熔断30%+深度感知仓位+真实滑点)重跑，开 2746笔/+0.578%/胜率90.3%/MDD-19.3%/2026全年+749% vs 关 2804笔/+0.576%/胜率87.7%/MDD-16.6%/+761% → **关闭全项更优，唯胜率 -2.6pp（多笔小亏换少笔大亏）**；附带 [超时延长] 刷屏分支不再触发 |
| TP 价可挂单保证(10-21 IRYS事故) | 空单 TP 价钳到 ≥1% 入场价(99% TP); TP=999 保留"不挂止盈"标记但挂单层用极远TP占位(空=1%价/多=2×价)走双腿OCO; **单腿 trigger 路径废止**(OKX 拒 trigger+reduceOnly=51205 必败) | `trade/executor.go` `calcStopsRef` + `placeholderTP`; `okx/client.go` `PlaceTriggerOrder` 留档勿用 | IRYS ATR3.53%→TP=36×ATR=127%→TP价=0→trigger 51205×4→裸奔12s被看门狗强平(开仓58秒被平, -0.6U) |

## 1.6 lr_long X21 出场几何 (2026-10-22 X21 终测落地; [P1-H 2026-10-21] 入档)

| 参数 | 值 | 位置 | 说明 |
|---|---|---|---|
| SL 倍数 `sl_atr` | **16** | `configs/config.flex.json` (`strategies.lr_long.exec.sl_atr`); 缺省回填真源 `internal/strategies/lr_long/strategy.go` `x21SLAtr` | SL=min(16×ATR, 8%) 地板 2% (反弹落袋型, 与空侧 12/36 相反) |
| SL 上限 `sl_cap_pct` | **8** | 同上 (`x21SLCapPct`) | |
| TP 倍数 `tp_atr` | **24** | 同上 (`x21TPAtr`) | TP=24×ATR 地板 4% |
| 持仓超时 `hold_min` | **180 min** | 同上 (`x21MaxHoldMin`) | X21 扫参定案 |
| 带制开多 | 0.65 ≤ p < 0.90 | `internal/strategies/lr_long/strategy.go` `bandOK` (下含上不含) | 746 天 4 仓组合终测 X21=+1651.7% vs 现役 +703.3%; 两时代双正; 0.60 带出局 |
| **缺省回填 [P2-9]** | exec 缺失/零值 → 上表 16/8/24/180 + logWarn | `internal/strategies/lr_long/strategy.go` `backfillExec` | 防 config 漏键把 TPAtr=0 传下去 = TP 价=入场价(一开仓即"止盈"); 零值=漏键不是"关闭" |

## 1.7 多单追高四闸 `long_mom_*` (2026-10-22 落地; 只拦多, 空单零影响)

事故画像: IOST-USDT-SWAP 2026-10-22 06:13:50 开多 0.00145001 → 06:30:58 止损 0.00133386, **-8.12% / -36.32U (含费)**。
两根 5m K 各 -6.07%/-6.16%(量 724K/1052K vs 常态 300-400K), 同期 BTC 横盘 84600±0.1% → 单币抛压瀑布, 非大盘拖累; 止损执行无缺陷(触发 0.0013335 → 成交 0.00133386, 滑点 0.03%)。
入场时刻: m6h **+8.5%** / m1d +37.6% / m3d +98.8% / m5d +87.1% / 距24h高 -18.7% / ATR14 3.15%。

| 键 | 值 | 单位/语义 | 被删单画像 |
|---|---|---|---|
| `long_mom_on` | true | bool 总开关 | — |
| `long_m5d_max_pct` | **100.0** | 百分点; 5日(1440根5m)涨幅 > 值 → 禁多 | 230 笔, 均笔 -123.7bp, WR 41% |
| `long_atr_max_pct` | **4.0** | 百分点; ATR14% > 值 → 禁多 | 93 笔, 均笔 **-246.5bp**, WR 31% (最毒) |
| `long_m1d_band_lo` / `_hi` | **5.0 / 15.0** | 百分点; 24h 涨幅落在 **[lo,hi)** → 禁多 | 251 笔, 均笔 -37.5bp, WR 43% (24h涨8.9%但6h已-2.9%的低波币) |
| `long_m6h_max_pct` | **3.0** | 百分点; 6h(72根5m)涨幅 > 值 → 禁多 | 313 笔, 均笔 -31.7bp; **四闸中唯一能拦 IOST 这笔** |

回测口径 = 事件层 6587 笔(2024-10~2026-10, 禁美股, 06-23 窗, 生产几何 SL=min(16ATR,8%)地板2% / TP=max(24ATR,4%) / 180min / 穿仓1.5x, **真实费率 taker 5bp 双边 = 往返 -10bp**):
基线 **+0.6bp/笔 +38%**(晚段 -1.0 已翻负) → 四闸 **+10.5bp/笔 +592%**(早 +9.5 / 晚 +13.4, 两时代同向);
删单 **14.5%**(候选 8.83→7.55 笔/天) / **10%**(4 仓 + 多单配额 2 的实际开仓); 邻域全平坦(m6h 2/3/4/5/8% = +4.0/+3.3/+3.6/+2.9/+3.3; atr% 3/3.5/4/5/6 = +3.1/+3.3/+4.1/+2.0/+1.5; m5d 80/100/120/150% = +4.0/+5.1/+3.1/+0.6; m1d 禁带 [5,15)/[5,20)/[8,15)/[10,20) = +4.4/+4.0/+3.6/+3.1)。

| 项 | 位置 | 说明 |
|---|---|---|
| 闸实现(唯一裁判层) | `internal/risk/gate_basic.go` `longMomGate` | 只拦 `SideBuy`; 严格 `>`(等于阈值放行) 与 `m1d >= lo && m1d < hi`; 各子闸 0=off |
| ATR 口径 | 同上 `atrPct` | Wilder ATR14 = ATR/Close×100, 与训练/回测 `ATR.npy` 同源; 从尾部 400 根递推(误差 ~1e-8) |
| 数据不足 | 同闸 | **fail-open**(不拦) —— 与回测 `NaN → 保留` 同口径; cache_5m 1600 根 ≥ m5d 所需 1441 根 |
| 接线 | `internal/risk/gate.go` `NewPipeline` | 排在 `longStockBlockGate` 之后; 禁在 v2_bridge/策略层再加第二道 |
| 双结构体同键 | `internal/config/config.go` `Gates` ↔ `risk.Config` | `dualdecode_test` 逐字段钉死 |
| 验收 | — | `go test -p 1 ./internal/... ./engine/...` 全绿; `deploy_check` PASS=152(+8钉); 重启后日志 `[v2桥][gate] long_mom 闸 5分钟拦 N 个` |

## 1.8 空单 SL 放宽 + 多单重开冷却 (2026-10-22 落地, commit 4cc7020)

### 1.8.1 空单 SL 12ATR/8% -> **16ATR/12%**

真源 = `configs/config.flex.json` `strategies.lr_short.exec`(v2 包 `exec` 优先, `model_pack_mtf7b.json` 的 execution 只在 `exec<=0` 时 fallback)。
生效链路: `v2_bridge.go:754` `sl = ex.SLAtr*atrPct` -> 地板 2% -> cap 12% = `max(min(16×ATR%, 12%), 2.0%)`。

回测(真实成本往返+10bp, 12窗, 生产几何 TP=36ATR/地板4%/72根):

| 臂 | n | WR | 每笔bp | 盈亏比 | SL命中 | 夏窗 | 春窗 |
|---|---|---|---|---|---|---|---|
| SL12/8%(旧) | 808 | 65% | +100.5 | 0.81 | **14%** | +94.0 | +119.9 |
| **SL16/12%(新)** | 788 | 68% | **+177.5** | **1.06** | **3%** | +163.1 | +220.1 |
| SL20/12% | 787 | 68% | +183.7 | 1.10 | 2% | +165.1 | +238.9 |

实盘依据: 10-15~10-22 亏损单 31 笔扫损检验(OKX K线逐笔回放) —— 止损后 4h 内回到入场价 **52%**(空单 **60%** / 多单仅 17%)。
即空单止损大量是"被扫"; 放宽 SL 后被扫率 14%->3%, 盈亏比首次 >1。
(注: 8 笔巨亏全部 `liqPenalty=0` `type=2` 的止损, ATR 1.44~3.67%, 非强平; "保证金多=强平远"成立但亏损来源是止损不是强平。)

### 1.8.2 多单亏损重开冷却 15min -> **4h**

真源 `trade/executor.go` `setCooldownByPnlLocked`, 新增 `side` 参数: **仅 `side=="buy"` 且亏损** 走 `envFloat("LONG_REENTRY_CD_H", 4)` 小时; 空单仍 15min, 盈利仍 3min。
连亏 2 笔的 `LOSS_STREAK_CD_H`(6h) 不受影响, 取 max。

回测(真实成本, lr_long 现役几何 SL16/8% TP24 H36):

| 同币重开间隔 | n | **WR** | 合计bp |
|---|---|---|---|
| **30分-2h (上次止损)** | 33 | **6%** | **-322.5** |
| **30分-2h (上次盈利)** | 24 | **8%** | **-240.9** |
| 2-4h (上次盈利) | 305 | 45% | +147.7 |
| >8h | 2222 | 50-51% | -97.7 |

加冷却(禁全部重开): 无限制 **-477.3** -> 2h -56.8 -> **4h +72.2** -> 8h -9.5 -> 24h +242.9。取 4h(邻域非悬崖且最短有效)。
实盘依据: GRVT 10-22 09:13 止损 -16.59 后 10:47 重开(间隔 1.5h)再亏 **-33.14**, 4h 冷却可拦。

### 1.8.3 两条已证伪(勿再试)

| 候选 | 结果 |
|---|---|
| 空单同币冷却 | 止损后 4-8h 重开每笔 **+544bp**(WR76%) 是最好档; 加冷却 30分/2h/4h/8h/24h = 0/-10.6/-10.6/-15.9/-27.8% 全部伤利润 |
| 多单趋势闸(本币 6h/24h 跌超阈值禁多) | 6h 跌<-3/-5/-8/-10/-12% 与 24h 跌<-10/-15/-20/-25% **全部变差**(基线 +197.2% -> -24.8%~-412.7%)。跌时开多正是做多利润源 |

## 1.9 多单「山寨阴跌」闸 `long_crash_*` (2026-10-22 落地; 只拦多, 空单零影响)

### 事故画像
10-22 多单 10 笔 **-76.59U**(胜率 30%), 其中 IOST×2 / GRVT×2 四笔合计 **-98.83U**。
GRVT 09:14 开多时本币 6h **-13.31%** 而 BTC 6h 仅 **-0.09%**; 09:32 那笔 -15.43% / BTC -0.55%
→ **大盘横盘、纯山寨自己阴跌**(买一次套一次)。IOST 06:13 是 +8.63% 追高, 归 `long_mom_*` 四闸管。

### 键与语义

| 键 | 值 | 语义 |
|---|---|---|
| `long_crash_on` | true | 总开关 |
| `long_crash_pct` | **5.0** | 百分点; 本币 6h 涨跌 **< -5.0** → 进入候选 |
| `long_btc_calm_pct` | **1.0** | 百分点; **\|BTC 6h\| < 1.0** → 判为横盘 |

**两个条件必须同时成立才拦**; 都是**严格小于**(等号放行), 与回测 `M6 < -X && abs(BTC6) < Y` 一致。
未知一律 **fail-open**: `C5m` 不足 73 根 / `Btc6hOK=false` / 参数为 0 → 放行。

### 回测依据

口径: 5908 笔(lr_long 现役几何 SL16/8% TP24 H36, ATR_MIN 0.3, 06-23 窗, 禁美股, 真实成本往返 -10bp)。

| 臂 | 拦笔数 | **拦单每笔** | 留笔数 | **留合计** |
|---|---|---|---|---|
| 基线 | — | +3.34bp | 5908 | +197.2% |
| 跌>3% + BTC<1% | 1368(23%) | -7.5bp | 4540 | +299.8% |
| **跌>5% + BTC<1%** | **726(12%)** | **-18.6bp** | **5182** | **+332.1%** |
| 跌>8% + BTC<1% | 305(5%) | -34.6bp | 5603 | +302.7% |
| 跌>10% + BTC<1% | 180(3%) | -13.5bp | 5728 | +221.6% |

两时代同向(选定的 5% 档: 早 +5.3 / 晚 +10.7bp)。

### 对照组(为什么必须两个条件成对)

| 只用一个条件 | 结果 |
|---|---|
| **只按本币 6h 跌** | 拦单每笔 **+21.3 ~ +74.4bp** = 砍的全是赚钱单(3年"跌后抄底" +74.4bp/笔) |
| **只按 BTC 横盘** | 拦单每笔 -10.3bp(拦对了), 但单量 5908 → **2366**(丢 60%) |
| **两者相乘** | 既拦对(-18.6bp)又保量(5182 笔) |

### 空单镜像**已证伪(勿再试)**

"本币 6h 涨 + \|BTC6h\| 稳 → 禁空": 全部档 **-15% ~ -33%**, 两时代同向变差
(拦单每笔 **+231.7bp** 正是空单的饭)。

机制: **BTC 横盘时山寨"自己涨"= 抽拉**(空它能收回归), **"自己跌"= 阴跌**(买它被套)
—— 多空在 BTC 横盘下**不对称**, 绝不能镜像套用。

### 实现位置

| 项 | 位置 |
|---|---|
| 闸实现(唯一裁判层) | `internal/risk/gate_basic.go` `longCrashGate` |
| Pipeline 注册 | `internal/risk/gate.go`(排在 `longStockBlockGate` / `longMomGate` 之后) |
| 本币 6h 口径 | 复用 `momPct(ctx.C5m, 72)`(与 `long_mom` 四闸同一函数) |
| BTC 6h 计算 | `engine/btc_trend.go` `btc6hFrom5m`(纯函数) + `refreshBtc6h`(1 分钟节流, 单请求) |
| 簿 → 桥 → ctx | `Engine.btc6h btc6hBook` → `V2Bridge.SetBtc6h` → `MarketCtx.Btc6hPct/Btc6hOK` |
| 主循环接线 | `engine/engine_core.go` `e.refreshBtc6h()` |
| 测试 | `internal/risk/gate_longcrash_test.go`(13 例) + `engine/g1_gates_test.go::TestBtc6hFrom5m` |
| deploy_check | 10 钉(config 3 + 代码 4 + 接线 3)+ FLEX_GATES 白名单 |

## 1.10 招二形态闸 `long_regime_*` (2026-10-22 落地; 只拦 lr_long 多单)

### 1.10.1 为什么需要它

同一套"单币日累计禁开"规则，在两种市场形态下结果**相反**：

| 市场形态 | 同币止损后重开 | 「日累计禁开」规则 |
|---|---|---|
| **趋势市** | 还能吃到趋势 → **赚钱** | **有害 -22%** |
| **震荡市** | 在同一位置被反复抽打 → **亏钱** | **有用 +209%** |

**任何固定规则只能适配其中一种**。所以必须先识别形态，再决定是否启用。

### 1.10.2 形态指标：BTC 日线 Kaufman 趋势效率比

$$ER(n) = \frac{|C_t - C_{t-n}|}{\sum_{i=1}^{n}|C_i - C_{i-1}|}$$

- **ER 高** = 单边趋势（价格走得直）
- **ER 低** = 来回震荡（走了很多路但净位移 ≈ 0）
- **ER(1日) 数学恒等 = 1.000、ER(2日) ≈ 0.990** —— 这两个窗口没有信息量，**3 日是能用的最短窗口**，滞后 3 天是指标下限，不是调参选择

实测 2026-10-22：BTC 连涨 3 天（81136→84502）后一天跌回 81898，**ER(3日) = 0.003** = 典型来回抽形态。

**因果铁律**：T 日的规则只由 **T−1 日收盘时已完成的 ER** 决定。所以 10-22 当天用的是 10-21 的 ER=1.000（趋势市）→ 不启用；10-23 起才会用 10-22 的 ER=0.003 启用。

### 1.10.3 规则

> **仅在震荡市（`ctx.BtcER3 ≤ 0.35`）且本币当日累计亏损 ≥ 权益 4% 时，禁开该币多单**（只 `lr_long` 腿）。

### 1.10.4 回测（多单 3675 笔，真实成本 −10bp，ATR_MIN 0.3，06–23 窗，禁美股）

| 配置 | 笔数 | 每笔 | 总利润 | 早段 | 晚段 |
|---|---|---|---|---|---|
| 固定 off（现役） | 3675 | +21.36bp | +785.0% | +23.24 | +10.59 |
| 固定 on（无条件） | 3110 | +20.38bp | +633.9% | +18.06 | +32.84 |
| **ER3≤0.35 + 日限4%** | 3555 | **+25.10bp** | **+892.2%** | **+26.32** | **+18.15** |

- **两时代同向**：早 +13.3%、晚 +71.4%
- **单量只降 3.3%**（3675→3555）
- **日限阈值邻域 2%~6% 全在 +862~+904**（平线，非尖刺）
- **ER 阈值邻域 0.28~0.42 全在 +835~+901**（单峰，两端回落）

### 1.10.5 空单侧反证（为什么只作用于 lr_long）

| 配置 | 笔数 | 每笔 | 总利润 |
|---|---|---|---|
| **固定 off（现役）** | 2411 | **+0.92** | **+2223.8** |
| 固定 on | 1951 | +0.81 | +1577.7 |
| 切换 ER3≤0.30 | 2282 | +0.86 | +1963.7 |
| 切换 ER3≤0.35 | 2267 | +0.86 | +1953.7 |

**空单不加规则最好，任何切换版 -12% 以上。** 原因：空单"止损后重开"每笔 +544bp、胜率 76%，是空单最好的一档单。

### 1.10.6 配置键

| 键 | 默认 | 说明 |
|---|---|---|
| `long_regime_on` | `true` | 总开关 |
| `long_er_thr` | `0.35` | ER ≤ 此值判为震荡市 |
| `long_day_loss_pct` | `4.0` | 单币日累计亏损占权益 % 上限 |

### 1.10.7 数据链路

```
engine/btc_trend.go  btcERFromDaily(ds,3)     纯函数, 无 IO
                     refreshBtcTrend()         同一次日线拉取顺带算, 不增 API 请求
                     → V2Bridge.SetBtcER3()    → ctx.BtcER3 / ctx.BtcER3OK
trade/executor.go    noteCoinDayLossLocked()   平仓时累负(盈利不清零), CST 自然日重置
                     CoinDayLossU()            getter
                     → Engine.portfolioStateForGates() → PortfolioState.SymDayLossU
internal/risk/gate_basic.go  longRegimeGate    读 ctx.BtcER3 + st.SymDayLossU/st.Equity
```

### 1.10.8 未知全部 fail-open

`BtcER3OK=false`（预热/拉取失败）、`Equity<=0`、`SymDayLossU` 缺该币、参数为 0 → **一律放行**，保持现役行为。

全平盘（`path=0`，ER 数学上 0/0 未定义）同样返回 `ok=false` → fail-open。

---

## 1.11 流动性闸 `liq_gate_on` / `liq_max_slip_bp` (2026-11-09 落地)

### 1.11.1 问题

策略只按 K 线出信号，不知道盘口能不能装下这一单。2026-11-09 实测：
12 个代币化美股在影子账里 21 笔账面 **+127.6U**，按 400 档实采滑点算要付 **258.3U** → 净 **−130.7U**
（占影子总利润 16.3%，实际贡献 −16.7%）。其中 ROK 首档买盘只有 **$4**，而计划每笔名义 $1,243。

第二个问题：原下单挂「第一档最优价」，实测首档只能吃下计划的 **3%**（$2~$99）——
闸按满额判、执行按第一档做，两件事对不上。

### 1.11.2 键与语义

| 键 | 值 | 位置 | 含义 |
|---|---|---|---|
| `liq_gate_on` | `true` | config.json (顶层) | 开仓前拉 400 档盘口算「吃满名义」的往返滑点 |
| `liq_max_slip_bp` | `30` | config.json (顶层) | **[11-11 起=缩单线]** 超线不再拒开，缩到线内最大量开小单（11-09~11-11 旧语义=拒开线 50，已废） |
| `liq_min_notional` | `10` | config.json (顶层) | **[11-11 新增]** 缩单绝对下限 $，缩到不足此值才拒开。0/缺省=10 |
| `liq_min_fill_pct` | `0.05` | config.json (顶层) | **[11-11 晚新增]** 缩单相对下限：缩后名义/计划名义 < 5% 即拒开（见 §1.11.10）。0=关闭 |
| `liq_min_fill_pct_stock` | `0.5` | config.json (顶层) | **[11-17 新增]** 美股代币专用缩单相对下限（覆盖上一行）：美股缩后 < 计划 50% 即拒开，加密仍 5%。0=回落通用值。依据：三张盘口快照×3年4床重放，总收益 −1.9%~+0.2%（噪音内）、每笔 +2.4~+7%、近30天单笔 +24~+51%、MDD 不变 |
| `liq_snap_dir` | `D:/text/liq_snapshots` | config.json (顶层) | 每次闸决策落一行 jsonl（阶段1 攒数据），空=用该默认值 |

代码默认值（`config.Load` 内嵌）：`LiqGateOn=true` / `LiqMaxSlipBP=50` / `LiqMinNotional=10` / `LiqMinFillPct=0.05`，config.json 缺键不影响。

### 1.11.3 阈值为什么是 50

- 策略每笔毛利 **+0.683%**（V6 口径，已扣手续费）→ **单笔盈亏平衡点 68.3bp**
- 50bp 留 **18bp** 净利（26% 余量）
- 闸算的 VWAP 天然**乐观**（单时点快照、不含自己订单的冲击与排队），实盘成交只会更差 ⇒ 阈值必须低于盈亏平衡点，不能贴着 68 设
- 80bp 版总利润更高但**单笔已负期望**，靠多数便宜单摊平，不符合「每单别亏」的尺子

### 1.11.4 回测依据（V6 口径 + 逐币实测滑点，静态按币剔除近似）

| 口径 | 笔数 | 笔/天 | 每笔 | PF | 胜率 | 亏/赢 | MDD | 2026段MDD | 近30天每笔 |
|---|---|---|---|---|---|---|---|---|---|
| base（生产全宇宙） | 4887 | 4.32 | +0.512% | 1.70 | 87.0% | 3.96 | −26.8% | −36.0% | +0.393% |
| have（剔 30 个无深度数据币） | 4758 | 4.21 | +0.512% | 1.70 | 87.0% | 3.94 | −28.3% | −36.0% | +0.402% |
| **le50（本次采用）** | **4580** | **4.05** | **+0.552%** | **1.75** | **88.8%** | **4.55** | **−27.7%** | **−33.5%** | **+0.485%** |
| le60 | 4627 | 4.09 | +0.552% | 1.75 | 88.8% | 4.54 | −28.3% | −36.0% | +0.485% |
| le80 | 4651 | 4.11 | +0.553% | 1.76 | 88.9% | 4.54 | −28.3% | −36.0% | +0.474% |
| le30 | 4302 | 3.80 | +0.567% | 1.76 | 89.1% | 4.68 | −27.7% | −34.0% | +0.537% |

单调结构：每笔在 le30 见顶（+0.567%）后平缓回落，总利润在 le80 见顶（2572）后回落 le100（2548）——
**40~80bp 是一个平台**，没有尖刺。50bp 在平台上，且是唯一同时改善「2026段MDD」与「近30天」的档。

### 1.11.5 实现

| 位置 | 内容 |
|---|---|
| `okx/client.go` `GetDepthLevels` | 400 档价格+张数（`GetOrderBook` 只返 size、丢价格，**不能复用**，见 audit_fix_test:921） |
| `trade/liqgate.go` `RoundTripSlipBP` | 纯函数：逐档吃满 → VWAP → 往返 = 单边×2；400 档不足 = 拒 |
| `trade/liqgate.go` `LiqCheck` | 4s 超时、fail-closed、账本快照落盘；ctVal 缺失即拒 |
| `engine/engine_scan.go` | 闸插在**所有既有闸之后、观察/实盘分叉之前** ⇒ observe_only 下同样生效并出日志 |
| `trade/executor.go` `OpenOptions` | 放行时把「吃满价」带进 OpenPosition，覆盖 IOC 窗挂价（`pxStr`） |
| `trade/liqgate.go` `SetLiqGate` | main 启动注入（与 SetObserveOnly 同一时序），启动打状态行 |

`ctVal` 必须参与美元额计算：ONE=100 / DOGE=1000 / BTC=0.01 / 美股代币=1。
漏乘会让低价币滑点虚高 4~1000 倍（实测 ONE 195bp→12bp）。

### 1.11.6 验收与日志

启动行：`[流动性闸] 启用: 缩单线=30bp(超线缩单不拒开) 缩单下限=$10 盘口=400档 挂单价=吃满价 快照=...`（11-11 前旧版为 `往返滑点上限=50bp`）
运行行（11-11 起）：`[流动性闸] XXX 往返127bp > 30bp 缩单 名义≈$1243→$430(开35%) 挂... 缩后往返29bp` / `[流动性闸] XXX 往返12bp ≤30bp 放行 ...` / `[流动性闸] XXX 拒开: ... (缩单后 $6.20 < 下限 $10)`

### 1.11.7 不动的部分

策略 / 阈值 / 模型 / 床位 / OCO / SL / TP / TRAIL / 影子记账 / 120 秒撤单 / 部分成交处理 / 订单类型（仍 **limit**，不用市价：薄盘口市价会吃穿，限价自带最差价保护）。

### 1.11.8 已知近似与未做

1. 回测把闸建成「按币静态剔除」，实盘是**按当次盘口动态判**——静态口径偏保守（同一币好时段本可放行）。
2. 挂吃满价后若盘口瞬间塌，可能部分成交；**先看真实数据**，多了再谈 FOK/成交率校验（FOK 已否决，不为没验证的问题写防御）。
3. 成交额告警（`24h成交额 < 名义×3600`）本轮**未接线**：需额外全市场 tickers 请求，且硬拦回测 −11.5%，留待阶段2。
4. 快照只落盘不参与决策，两周后用于定「VWAP 乐观偏差」与「部分成交率」。

### 1.11.9 缩单闸升级（2026-11-11 落地，超线缩单替代拒开）

**语义变更**：`liq_max_slip_bp` 从"拒开线"改为"缩单线"。超线时不再整单放弃，而是把单子缩到
线内能吃下的最大量开小单；缩完 < `liq_min_notional`（$10，交易所最小单级）才拒。
~~**不设相对下限。**~~ **【11-11 晚已推翻】相对下限 = 5%，见 §1.11.10 —— 本节 0/30/50/70 的扫描档位跨度过大，
30% 起连 2025 老本行一起砍，把"下限有害"的结论污染了。**

规则一句话：**单量 = min(计划, 盘口 30bp 差价内能吃的量)，低于 $10 不做。**

回测依据（exp_liqfloor_1111.py，3 年信号流重放 × 逐币滑点曲线随单子大小 × 4 床竞争 × 两时代；
基线口径 = PV_blend_1028b + grid_1028 + POSX 0.698 + THR 0.36；成本 = 实测滑点 + 费率/粒度 12.4bp）：

| 方案 | 笔数 | 每笔 | PF | 3年总 | MDD |
|---|---|---|---|---|---|
| 零成本理想（锚点） | 4,906 | +0.683% | 1.97 | +2,907% | −26.4% |
| 只扣成本、不设闸 | 4,814 | +0.151% | 1.18 | +732% | −49.4% |
| 现状：固定 50 拒开 | 2,874 | +0.271% | 1.32 | +2,214% | −33.4% |
| **缩到 30bp · 无下限（本次采用）** | 4,904 | +0.338% | 1.46 | **+4,918%** | −31.9% |
| 缩到 25bp · 无下限 | 4,904 | +0.367% | 1.50 | +4,405% | −31.8% |
| 缩到 30 · 下限 30% | 3,297 | +0.299% | 1.36 | +2,814% | −31.9% |
| 缩到 30 · 下限 50% | 2,843 | +0.288% | 1.34 | +2,275% | −31.9% |

- 线 25/30/32 为平台（每笔 +0.367/+0.338/+0.325、总 +4405/+4918/+5176——每笔与总收益方向相反，差幅在单日盘口快照 ±30% 噪音内）→ 取 30 居中。
- **相对下限全输**：0/30/50/70 扫描中下限越高总收益越惨（−43%~−54%）；床位减半（MAXPOS=2）高竞争压测排序不变（+3482% vs +2135% vs +1616%）→ "鸡肋单占床"的损失 < 拒掉正期望小单的损失。
- 2025/2026 两段全部同向为正，非单段彩票。
- 残余不确定：滑点曲线是单日多档快照（同币不同时点深度可摆 200 倍），30 是"平台中心"不是精确解；实盘配对数据（slip_pair 预测 vs 实际）攒 30 笔后再校。

实现：`trade/liqgate.go` `ShrinkToSlipBP`（纯函数，逐档累加、破线即停）+ `LiqCheck` 同一份盘口带出缩单建议（零额外请求）+ `engine/engine_scan.go` 三分支（放行 / 缩单 / 拒开）。影子与实盘同口径：缩后的张数同时进影子占床与真实下单。

### 1.11.10 缩单相对下限 5%（2026-11-11 晚间修订，推翻上节的"不设相对下限"）

**触发**：实盘影子 ROK 以 **$52 名义 / $13.02 保证金（计划量的 3.9%）占住 1/4 床位 4 小时**，
期望收益 $0.26、TP 全中 $11.6，期间每一轮扫描都报 `[满仓] 1个候选未开仓`（INIT/DATA/FLY/OSCR/EWZ 全被挡）。
用户当场质疑"下限呢"。复核发现上节判决的**档位跨度太大**：0 → 30 → 50 → 70，最小非零档就是 30%。

**根因**：30% 这一档连 2025 年老本行一起砍（1195 → 1161 笔），70% 砍到 1024 笔，
所以"下限越高越惨"的结论被 2025 段污染。4%~20% 这段从未测过。

**补测**（`D:/text/lab_liq/run_liqfloor2_1111.py`，口径与上节完全一致，只差 `FLOOR_REL`）：

| 下限 | 笔数 | 每笔 | PF | 3年总 | MDD | 资金利用率 | 2025笔 | 2026笔 | 近30天每笔 | 近30天PF |
|---|---|---|---|---|---|---|---|---|---|---|
| 0%（旧） | 4904 | +0.338% | 1.46 | +4918% | −31.9% | 57.0% | 1195 | 2929 | +0.171% | 1.26 |
| **5%（本次采用）** | 4468 | **+0.360%** | **1.48** | **+4910%** | −31.9% | **62.9%** | 1194 | 2494 | **+0.310%** | **1.55** |
| 10% | 4128 | +0.347% | 1.45 | +4060% | −31.9% | 68.5% | 1194 | 2154 | +0.342% | 1.61 |
| 15% | 3860 | +0.318% | 1.40 | +3602% | −31.9% | 73.1% | — | — | — | — |
| 20% | 3599 | +0.310% | 1.38 | +3426% | −31.9% | 77.7% | 1183 | 1636 | — | — |
| 25% | 3373 | +0.305% | 1.37 | +3160% | −31.9% | 82.1% | — | — | — | — |
| 30% | 3297 | +0.299% | 1.36 | +2814% | −31.9% | 84.9% | 1161 | 1356 | — | — |

**5% 是唯一全期总收益不掉的档**（4918 → 4910，−0.17% 噪音级），同时：
每笔 +6.5%、PF +0.02、资金利用率 57→63%、2026 段每笔 +12.4%（0.394→0.443）。
**近 30 天全面更优**：每笔 +0.171% → +0.310%（+81.3%）、PF 1.26 → 1.55、
段收益 +44.7% → +71.1%、回撤 −22.3% → −18.3%，代价是笔数 359 → 266（−25.9%）。

- 2025 段几乎不动（1195 → 1194 笔）→ 砍掉的全是 2026 年新上的流动性死盘，不伤老本行。
- 实盘对应：ROK 吃满 209bp、线内只能吃计划 3.9% → 拒开；ON 49% → 照旧缩单。
- 0 = 关闭相对下限（恢复旧行为），负值按 0、>1 按 1。

实现：`trade/liqgate.go` 新增 `ShrinkAllowed(shrinkUSD, plannedUSD, minNotional, minFillPct)` 作为唯一裁决点
（纯函数，含绝对下限优先、`plannedUSD<=0` 不除零）+ `SetLiqMinFillPct` / `LiqMinFillPct` 原子存取；
`engine/engine_scan.go` 缩单分支改调该函数，拒开日志区分"绝对太小 / 比例太鸡肋"两种原因。
启动行新增 `相对下限=计划x5.0%` 字段。

## 1.12 Broker 返佣归因 `broker_tag` (2026-11-10 落地)

OKX 经纪商（Broker）返佣**只认订单请求里的 `tag = Broker Code`**：请求不带 tag 的成交不进经纪商统计，
后台返佣恒为 0。依据：《Broker 返佣统计与接口处理列表》（OKX Broker 文档）。

| 键 | 值 | 位置 | 说明 |
|---|---|---|---|
| `broker_tag` | `4ecf4cd80607BCDE` | config.json (顶层) | Broker Code；空=不注入。只允许 1–32 位字母数字，非法值启动时被忽略并打 WARN |

注入点（`okx/client.go` 的 `tagBody`，共 4 处）：
- `POST /api/v5/trade/order`（`placeOrderTif` 与 `PlaceOrderPostOnlyWithID` 两条路径）
- `POST /api/v5/trade/order-algo`（TP/SL OCO 保护单）
- `POST /api/v5/trade/close-position`（市价全平）

不注入：撤单 / 划转 / 改杠杆 / 加保证金 —— 这些不影响返佣归因。

**不影响成交**：tag 只是归因标签，加错/加漏交易所都不报错，所以"代码改了"不等于"后台有记录"，
验收必须用真实小单看经纪商后台是否出现该订单（本地日志行：`[Broker] Broker Code 已注入: tag=...`）。

**clOrdId 不掺 Broker Code**：OKX clOrdId 限制 1–32 位字母数字，现有 `newClOrdID()` 是纯数字单调键，
掺入 code 会挤掉位宽并可能触发 51000 参数错误（2026-10-22 已因此 4/4 开仓全灭）。归因靠 tag 已足够。

## 2. 强平收窄 (杠杆定 SL)

| 项 | 值/公式 | 位置 |
|---|---|---|
| 强平距 | `liqDist = (1/lev − mmr) × 100` | `trade/executor.go:284` |
| 收窄触发 | 仅当 SL 会落到强平线外才收窄 | `trade/executor.go:260-296` (`clampSLToLiquidation`) |
| 收窄公式 | `SL = min(原SL, max(0.95 × liqDist, min(0.2, 0.9 × liqDist)))` | `trade/executor.go:319-335` (`clampSLTarget`), `safetyRatio = 0.95` @ :320, `minSL = min(0.2, liqDist*0.9)` @ :322 |
| 兜底 | `liqDist ≤ 0` 时 SL 压到 0.5% | `trade/executor.go:285-288` |
| 历史判据 | 20 档汇总: 无条件收窄 -447%, 只在越界时收窄 +976% → 判据是"是否越界", 不是一律打折; 0.95 触发阈值更保守版本已否决 (-523%) | `trade/executor.go:260-278` 注释 |

## 3. model pack execution 段真值表 (2026-10-21 刷到实际值)

| pack | sl_atr | sl_cap_pct | tp_atr | max_hold_min | 位置 |
|---|---|---|---|---|---|
| `model_pack_mtf7b.json` | **12** | 8 | **36** | **360** | execution 段 (root 与 models/ 副本一致, deploy_check B3 PASS) |
| `model_pack_lgb_long.json` | 8 | 8 | 24 | 240 | execution 段 (root 与 models/ 副本一致) |
| `model_pack_lgb_long_rel12.json` | **12** | 8 | **36** | **240** | execution 段 (root 与 models/ 副本一致) |

> **[P1-H 2026-10-21 刷表]** 旧表 mtf7b=8/8/16/360、rel12=8/8/24/240 是 exp179/旧多头判决时代值, **已作废**;
> 现值 = pack `execution` 段实际内容(空侧 2026-10-07 终审 SL12/TP36; rel12 多头回测最优同 12/36)。
> 策略级覆盖(`configs/config.flex.json` `strategies.*.exec`, 优先于 pack): lr_short/funding_short=12/8/36/360,
> lgb_long=12/8/36/240, lgb_long_r12=12/8/36/240, **lr_long X21=16/8/24/180(见 §1.6)**。

### 3.1 陈旧项说明 (2026-10-21 入档 — 只记录, 不改 pack 文件; deploy_check B2 hash 钉)

1. **champion_note 内文 tp16/TP12 是过时口径, 以字段值 12/36 为准**:
   `model_pack_mtf7b.json` `champion_note` 内文写的 "tp16/TP12" 是 exp179(2026-09-21)与
   2026-10-05 终审改判时代的**过时口径叙述**; 现行几何以 `execution` 字段值为准 =
   **sl_atr=12 / tp_atr=36**(2026-10-07 终审)。按铁律不改 pack 文件本身
   (deploy_check B2 对 `models/model_hash.txt` hash 钉, 改 pack 即 FAIL), 仅在此钉死读法:
   **任何消费方不得从 champion_note 内文取 SL/TP 数字, 只认 `execution` 字段**。

2. **lgb_long 的 flex exec(12/8/36/240) 与 `model_pack_lgb_long.json`(8/8/24/240) 镜像断裂**:
   `configs/config.flex.json` `strategies.lgb_long.exec` = sl_atr 12 / sl_cap 8 / tp_atr 36 / hold_min 240,
   而其引用的 `model_pack_lgb_long.json` `execution` = 8/8/24/240 —— 策略级覆盖与 pack 镜像
   **不一致(镜像断裂)**。该策略 `enabled:false`(1012 腿死刑, 见 §7 相关判决), 当前不生效,
   故不追溯改值; **启用前必须先对齐两侧**(以回测定案值为准), 否则文档/回测/实盘三方口径
   对不上。deploy_check C1/B3 只校验字段存在性与 root↔models/ 副本一致性, 不校验
   flex↔pack 一致性, 此断裂靠本条入档盯。

## 4. 回测口径与近似

见 `scripts/backtest/README.md`: 21.32bp 成本、HOLD=72bar、同 bar 先 SL;
已知近似 = 非复利、无 max_pos/冷却/点差、mmr 固定 0.5%。
**[P1-H 2026-10-21] SL/TP 口径注意**: `bt_filters2.py` 现常量 `SL_ATR=8/TP_ATR=16` 是 **exp179 历史预注册口径(脚本未随终审更新, 不是生产几何)**;
生产/终审几何 = SL=min(12×ATR%,8)、TP=36×ATR%(lr_short/funding/lgb 相关腿), lr_long X21 = SL=min(16×ATR%,8)、TP=24×ATR%、180min(§1.6)。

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
| `mr_fee = 0.0005` (5bp/边, 双边 10bp) | 实盘记账费率 (executor/signal 用); **[11-07 修正]** 对齐 OKX 真实 taker 0.05%/边与回测真实支出口径 10bp 往返, 旧值 0.0004(8bp 往返)是旧估 | `config.json`, `config/config.go:79` |
| `cost_bp = 21.32` bp/笔 | 回测**打包**成本 = 费率+点差+滑点近似, 须 ≥ 双边费率 10bp (deploy_check D 组断言一致) | `model_pack_mtf7b.json` execution; `configs/config.flex.json:6` |
| 10bp | 实测参考口径 (bt 报告双列) | `scripts/backtest/bt_filters2.py` COSTS |

`trades.fee` 列口径不纯: 未对账行 = mr_fee 费率估算 (0.0005); 对账真账回写行 (`UpdateTradeTruth`) = OKX 真实费 (USD 金额)。

### 5.4 对账报告路径 (不变)

`reports/reconcile_YYYYMMDD.txt` 保持不变 — `trade/reconcile.go:801` `WriteReconcileReport` (追加写);
手动 CLI `cmd/reconcile`、引擎 24h 自动对账 `engine/reconcile_hook.go` 共用同一路径。只读对账 + 只打告警, 不改账。

### 5.5 前端占位问题 (只记录不改, 2026-10-01)

- `handlers_api.go handleTrades` (`/api/account/trades`) 返回空占位 `{"data": []}`;
- `handlers_api.go handleContractInfo` (`/api/contract/info`) 返回空对象占位;
- `frontend/app_v49.js:227` `trade_pnl_pct: '0.00'` 占位初值, 且按百分比消费后端美元口径 (应改用 `trade_pnl_usdt` / `pnl_pct_real`);
- `/api/trades?limit=100` 的 limit 参数未被后端消费 (`handleTradeHistory` 固定 50);
- 持仓表 `cost_known` 为假时显示"成本未知"占位分支 (`frontend/index.html` 收益率列)。

## 6. 参数单位表 (2026-10-21 新增 — 每键单位, 单位坑逐个标注)

> **头号坑: `_PCT` 后缀单位不统一** —— 有的键是**小数**(0.12 = 12%), 有的是**百分点**(30 = 30%)。
> 下表逐键标死单位; 改值/写文档前先看单位列, 禁止按后缀望文生义。键名一律不动, 值不动。

### 6.1 `configs/config.flex.json` `gates.*` (= risk.Config / config.Gates 同键)

| 键 | 现役值 | 单位 | 坑/说明 |
|---|---|---|---|
| `side_lock` `conflict_drop` `session` `btc_up_pause_short_on` `loss_cooldown_on` `chase_short_on` `btc_day_long_on` `long_stock_block` `short_dyn_on` | bool | 开关 | false=闸关(跳过放行) |
| `session_buy` / `session_sell` | "6-23" / "0-24" | **小时窗 "H-H"** | 整点小时(不是 HH:MM); 跨午夜 a>b; ""=off; 坏串 fail-closed |
| `btc_up_pause_pct` | 2.0 | **百分点** | BTC 日涨 +2% 禁空; **0=off**(P2-3: 旧版 0 会把空单全拦) |
| `loss_n` | 2 | 笔数 | **死键**(§7) |
| `loss_bars` | 288 | 根数(5m) | **死键**(§7) |
| `vol_gate_k` | 0 | 倍数(比率) | BTC 1h 振幅/ATR% > K 停开; 0=off |
| `chase_short_pct` | 20.0 | **百分点** | 前 6h(72 根 5m)涨幅 > 20% 禁空 |
| `max_long_pos` | 2 | 个(多单床位) | 0=不限 |
| `us_open_block` `_summer` `_winter` `_weekend` | 窗口串 | **HH:MM-HH:MM[,..] 北京** | [a,b) 含头不含尾, 可跨午夜; ""=off; 坏串 fail-closed。**[12-03 现役：`us_open_block=""` —— 21:00-23:00 禁开已撤]** 依据(1m/老包3621/5seeds/HOLD1080/s1开/全对齐生产): 禁21-23 期末158,536/最低权益422.9/MDD−27.0% → 撤闸 期末199,814/最低权益446.2/MDD−27.0%(期末+26%/最低权益+5.5%/MDD持平); 拆开单禁21点−15%、单禁22点−5%。**[12-01 旧依据已失效]** 当时按 5m 逐小时(21时−0.221%/22时−0.300%/3年−0.5%噪声内)上闸; HOLD 720→1080 后 21-22 点开的单持仓跨夜吃到隔夜段, 闸由噪声变明显负贡献。**[11-07 `_summer`/`_winter`/`_weekend` 三键空 = 加密侧宵禁解除]** 美股代币由 `us_open_stock_block` 全天关死(12-06 起关闭, 见下行); `night_mom24` 3% 夜拉闸保留 |
| `us_open_stock_block` `_summer` `_winter` `_weekend` | 窗口串 | 同上 | 同上。**[12-06 现役：四键全 `"00:00-24:00"` = 美股代币全天关死]** 依据: ①股票腿实盘 43 笔 −53.15U(每笔 −0.28%) vs 加密 158 笔 −203.26U(−0.32%) = 无超额; ②纳斯达克 23/5 隔夜盘 2026-12-07 北京 10:00 上线, 10:00-17:00 由死盘变活盘、模型无该时段样本, 且每日 09:00-10:00 暂停窗落在原放行区; ③美股代币信号量大(近三天 200+), 与加密抢保证金(余额仅够 ~4 仓)。回滚=三键改回 `"20:00-07:00"`(备份 `configs/config.flex.json.bak_before_stockoff_1206`) |
| `night_mom24_hours` | "23:00-06:00" | 窗口串 | 同上 |
| `night_mom24_pct` | 3.0 | **百分点** | 24h 涨 3% 夜段禁空; 0=off |
| `stock_panic_breadth_pct` | 0.7 | **小数(0.7=70%)** | ★ 名字带 _PCT 却是小数; 板块上涨占比上沿; 0=off |
| `stock_panic_breadth_low_pct` | 0.6 | **小数** | ★ 同上; 毒带下沿; 0=旧单点模式; **必须 < pct**(违者红字+按单点处理) |
| `short_top_prox_pct` | 0.01 | **小数(0.01=1%)** | ★ 名字带 _PCT 却是小数(距 24h 高点距离); 0=off |
| `short_pump_mom24_pct` | 45.0 | **百分点** | 24h 涨 45% 禁空; 0=off ([11-07 改回 45]: p分层+闸45 组合, 修复 p分层 25段MDD; 11-02 曾上调 80, 组合口径下已回退) |
| `short_block_hours` | `""`（关） | 窗口串 | `""`=off |
| `daily_loss_halt_pct` | 30.0 | **百分点** | 当日亏 ≤ -30%×权益 熔断; 0=off |
| `short_dyn_cap` | 2 | 个(空单并发) | 0=off |
| `short_dyn_window` | 10 | 笔数(滚动窗) | 0=off |

### 6.2 `strategies.*` / `account.*` (config.flex.json) 与 pack `execution`

| 键 | 现役值 | 单位 | 坑/说明 |
|---|---|---|---|
| `thr` / `thr_hi` / `thr_up` / `thr_strong` | 0.30 / 0.90 / 0.30 / 0.35 | **小数(概率 p_long)** | 出线含边界 p≤thr; `thr_hi` 上限不含 |
| `funding_short.thr` | 0.001 | **小数(费率)** | 0.001 = 0.1%/8h, 含边界 rate≥thr |
| `funding_short.enabled` | **false（2026-11-03 关闭）** | bool | 关闭理由: ①单腿回撤 −56.1%（98天/504笔）②共享床位时每笔仅 +0.015%（lr_short 同期 +0.69%）③实盘 7 笔 −2.8U，1 笔 −52.56U 吃掉 6 笔盈利。代价: 单量 −7%（≈1.25 笔/天）。**注意回测信号量比实盘高 7 倍**（实盘 1.25 笔/天 vs 回测 8.6），床位挤占影响以实盘为准 |
| `exec.sl_atr` (pack `sl_atr`) | 12 (lr_long=16) | **ATR 倍** | SL=sl_atr×ATR14% |
| `exec.sl_cap_pct` (pack `sl_cap_pct`) | 8 | **百分点** | SL 上限 8%(价格 %) |
| `exec.tp_atr` (pack `tp_atr`) | 36 (lr_long=24) | **ATR 倍** | TP=tp_atr×ATR14% |
| `exec.hold_min` (pack `max_hold_min`) | 360 (lr_long=180, lgb=240) | **分钟** | 360min = 72×5m |
| `account.stake_pct` / `exec.stake_pct` | 0.1 | 小数 | **死键**(§7) |
| `account.leverage` / pack `lev` | 10 | 倍 | **仅回测/旧链**; 实盘动态 4~15x(§1) |
| `account.cost_bp` | 21.32 | **bp/笔** | 回测打包成本(费率+点差+滑点) |
| `account.max_pos` / pack `max_pos` | 4 / 5 | 个(仓位) | 回测不模拟 max_pos |
| `account.min_margin` / `min_notional` | 0.1 / 5.0 | **美元** | 保证金/名义下限 |

### 6.3 `config.json` `risk.*` (启动注入 env; 旧链/全局) — MAX_RISK_PCT 坑在此

| 键 | 现役值 | 单位 | 坑/说明 |
|---|---|---|---|
| `MAX_RISK_PCT` | 0.12 | **小数(0.12=12%)** | ★ 最大坑: 名字带 _PCT 却是小数; 单笔最坏亏损(含 RISK_SLIP_K 穿仓) ≤ 0.12×权益(`engine/engine_size.go` perTradeRiskGate) |
| `SL_ABS_CAP` | 6.0 | **百分点** | SL 绝对上限 6%(价格 %; 回测脚本可设 12 还原旧行为) |
| `ATR_MIN` | 0.05 | **百分点** | ATR%<0.05 不开仓(E37-C3 冻结币禁开) |
| `ATR_MIN_STOCK` | 0（未配=用 ATR_MIN） | **百分点** | [2026-11-12] 美股代币专用 ATR% 地板；生产配 **0.20**（美股允许窗=美东盘后，波动仅为加密1/3；0.20 每笔不掉、再降就烂：0.10 每笔 -11%/近30天 -34%） |
| `MaxCorrelation`（代码常量，`engine/portfolio_risk.go:34`） | **0.85** | 相关系数 | [2026-11-12] 组合风控：与同方向持仓 4H-最近200根 log 收益 Pearson `|corr|>阈值` 拒开。0.70→0.85：3 年回放 0.70 被拒 147 候选/65% 同 bar 被顶替/每笔 -0.001pp/MDD 0.0pp=近乎空转；0.85 只拦真重复暴露（如两只三倍半导体 ETF） |
| `CORR_STRONG_P`（env，代码默认 0.32，`engine/portfolio_risk.go`） | **0.32** | **p 空间** | [2026-11-23 相关闸强信号豁免] LR 强空(p≤此值, conf=1-p≥0.68)不因相关性拒单；**只豁免相关闸, VaR 缩放照常**。判定唯一出处 `trade.StrongLRShort`。回测 exp_corrsplit_1123(3年生产口径): 被拦42笔均+1.54%/胜率95%=好单被冤杀, 但按关联仓盈利放行不赚(床位置换), 仅强信号放行(m4)救回单+2.58%/100%胜且总账不劣(7926 vs 硬拒7904) |
| `MIN_DEV_ATR` | 1.0 | **ATR 倍** | 旧链偏离门槛 |
| `MAX_DEV_PCT` | 0.5 | **百分点** | |
| `VETO_H4_MOM_PCT` | 1.0 | **百分点** | |
| `SHORT_COIN_MOM` | -15.0 | **百分点** | |
| `SHORT_REGIME_PCT` | -1.5 | **百分点** | |
| `LONG_GATE_R24` | 999 | **百分点** | 999=off |
| `LONG_GATE_DD` | 3 | **百分点**(距 30 根高点回撤 %) | |
| `LONG_GATE_BARS` | 18 | **根数(4H)** | |
| `TRADE_HOURS` `_BUY` `_SELL` | "6-23" / "6-23" / "0-24" | **小时窗 "H-H"** | 旧链时段 |
| `ALLOW_SHORT` | true | 开关 | |
| `HOLD_SCALE` | 0.75 | **倍数** | 半死键(§7) |
| `TP_ATR` | 1 | **倍数** | v2 链死键(§7) |
| `VOL_GATE_K` | 2.5 | **倍数** | 与 gates.vol_gate_k 同义(env 通道) |

## 7. 死键/半死键清单 (2026-10-21 盘点 — 改配置前先查这里)

| 键 | 位置 | 状态 | 实际生效口径 |
|---|---|---|---|
| `margin_per_pos_pct` (0.5) | `config.json`; `engine/engine_types.go:41` | **死键**([P1-5 已弃用], 仅兼容保留, 代码不读) | 实际 sizing: `targetPerPos = 总权益 × 0.5`(硬编码, `engine/engine_scan.go` 2026-10-01 拍板)×强度×余额因子, 再被"权益/槽数×0.95"封顶 ≈ 19% 权益/仓 |
| `account.stake_pct` / `exec.stake_pct` (0.1) | `configs/config.flex.json`; `internal/contract/types.go` ExecParams.StakePct | **死键**(仅透传/日志, 全工程无消费方) | 同上行(0.5 硬编码口径)。注意 `engine/engine_scan.go:340`/`engine_size.go:394` 注释仍写"权益×10%"= 旧口径, 以代码 0.5 为准 |
| `gates.loss_n` / `gates.loss_bars` | `configs/config.flex.json`; `internal/risk/gate.go` | **死键**(闸不读; [P1-D3] 仅文档) | 冷却生效值 = `trade/executor` env `LOSS_STREAK_N`(默认2)/`CD_H`(默认24h) 写入 st.CdUntil/st.Held |
| `risk.TP_ATR` (env, 1) | `config.json` risk 段; 读点 `signal/multi_strategy.go:554` | **v2 链死键**(仅旧链 mr/multi_strategy 读) | v2 链 TP = `exec.tp_atr`×ATR14% (`signal/lr_router.go:159`) |
| `risk.HOLD_SCALE` (0.75) | `config.json` risk 段; `trade/executor.go` holdMaxMinFor | **半死键**: 策略声明值(HoldFixed=true, lr_long/lr_short/funding)不吃它; 仅旧链/未声明仓走 ATR分桶→HOLD_SCALE→MAX_HOLD_MIN env | v2 链超时 = 策略 `exec.hold_min`(HoldFixed 权威, §1.5) |
| `MinMarginUsd` (3.0) | `engine/constants.go:22` | **死键**(仅文档参考值, 全工程无代码引用) | 真实下限 = portfolio.Config.MinMargin/MinNotional (`account.min_margin`/`min_notional`) |
| `TP_ATR_MULT_SHORT` | `signal/signal.go:299` env | 旧链 env(死键于 v2) | 同 `risk.TP_ATR` |
| `config.symbols` (117 币) | `config.json` | **死键**(LR 模式无条件被 pack.CoinList() 覆盖) | §0 币池真源 |
| `sym_pool_150.json` | 仓库根 | **死键**(运行时无 .go 引用) | deploy_check 降 INFO |

## 8. 多单带上限 / 单笔名义硬顶 (2026-10-22 落地)

### 8.1 ① `configs/config.flex.json` → `strategies.lr_long.thr_hi` = **0.84** (原 0.90)

| 项 | 值 |
|---|---|
| 语义 | 只开 `thr(0.65) ≤ p < thr_hi(0.84)` 的多单; `0.84~0.90` 不开(追涨尾) |
| 依据 | 该带组合层每笔 **-100.6bp(穿仓1.05) / -201.7bp(1.5) / -314.0bp(2.0)** 三口径同向为负, 早/晚两时代同号; 事件层 `[0.84,0.90)` n=68 **-95.6±93.2bp**, `[0.80,0.84)` n=68 **-118.7±82.7bp** |
| 效果 | 多腿每笔 23.4→26.7bp(+14%), 加总 861%→970%(2年×419币), 单量 -1.2%(44笔/2年) |
| 邻域 | 0.82 仅再 +0.6bp(噪声内); `[0.75,0.80)` 是 **+19.9bp 正值区** → 切点**不得低于 0.80** |

### 8.2 ④ `config.json` risk 段 → `MAX_NOTIONAL_X_EQUITY` = **0.70** (0=关)

| 项 | 值 |
|---|---|
| 代码 | `engine/engine_size.go` `perTradeRiskGate()` 末尾(生产唯一调用点 = `engine/engine_scan.go` Phase2 循环内的 `perTradeRiskGate(...)`) |
| 语义 | 单笔名义 ≤ 权益×k; 超顶**等比缩张**(不拒单); 削后跌破 minSz/min_notional → **fail-closed 拒开** |
| 触发面 | 0.70 顶会同时咬住低 SL 币(原本走风险闸 0.80)与高 SL 币 → **每仓名义一刀切 0.70x**, 4 床 = 2.8x 权益 / 保证金 70% |
| 依据(10-22) | k=1.0 三口径对多腿 ±2pp/2年、空腿 -1%/年 ≈ 零成本保险; **k≤0.8 多腿 -20%** 是按"固定 POSX 时代"测的, 不适用于本档 |
| 10-28 定版 | **0.70 = 方案A 平衡档**(用户拍板)。选档依据 = 日收益 ÷ 全期MDD: 0.84→0.042 / 0.70→**0.049** / 0.60→0.056 |
| 回测口径 | **prev 保守口径**(见 §8.4): 日 +1.828% / 每笔 +0.624% / PF 1.88 / 胜率 86.9% / 2.93 笔天 / **全期MDD -37.4%** / 2026 MDD -37.4% |
| 对照档位 | POSX 0.84 → -43.8% / 0.75 → -39.7% / **0.70 → -37.4%** / 0.60 → -32.6%。**每笔 +0.624%、日收益 +1.828% 四档完全相同** —— 每笔%是相对仓位的收益率, 与 POSX 无关, 降仓位只压回撤不损单笔质量 |
| 验收线 | 日志 `[名义硬顶] <币> 名义$X(权益×a)>上限$Y(权益×k), 缩减 m→n张`; 测试 `engine/notional_cap_test.go` 五条 + `engine/pos_budget_shadow_1028_test.go` |

### 8.3 ⑩⑪ 仓位预算双修 (2026-10-28 P1)

**事故**(10-28 06:00:24 `DATA-USDT-SWAP`, 观察模式下当天唯一信号):

```
[开仓预算] 每仓$480.71 (总权益$961.42)      ← dynamicMargin 按影子权益算
[杠杆封顶] 7x→4x 保证金$228.34→$399.59      ← 突破 maxPerPos(228.34) = 41.6% 权益
[风险限额] 通过 最坏风险$35.68 ≤ $138.44     ← 反推实发只有 403 张(名义$566)
→ 无 [名义硬顶] 行(名义 $566 < 上限 $865, 全程静默)
```

| 修复 | 位置 | 内容 |
|---|---|---|
| **⑩ 杠杆封顶后重夹单仓预算** | `engine/engine_scan.go` `capLeverageKeepNotionalBudget()` | 旧实现只调 `capLeverageKeepNotional`, 把 `maxPerPos` 已封好的保证金又乘 `lever/cap`(7x→4x = ×1.75) → 单仓 41.6% 权益, 4 床需 166% → 总杠杆刹车使 **4 床退化成 2 床**。现封顶后重夹: 保证金恒 ≤ maxPerPos, 名义等比例缩水。优先级 = 单仓预算(风险) > 强平距离(舒适度) |
| **⑪ 影子权益同源** | `engine/engine_size.go` `calcPositionSizeFixed()` | `e.getTotalEq()` 恒为**真账户**权益, 而 `dynamicMargin` 在观察模式按**影子**权益算 → 张数被真实权益砍到 403 张(名义 0.59x, 设计 0.90x), 影子收益系统性低估 26% 且无任何日志。现与 `engine_scan.go` 的 totalEquity 影子覆盖逐字一致 |

**修复后实测**(10-28 06:30:25 `APR`, 重启后第一个信号):

```
[杠杆封顶·夹预算] APR 6x→4x 保证金$228.34→$228.34(封顶后$342.51超单仓预算), 名义按预算重算 ≈$913
[尺寸计算]        APR margin=$228.34 lever=4 rawSize=1884 张        ← ⑪: 不再被真账户砍成 1167
[风险限额]        APR 最坏风险$164.32 > $138.44, 缩减 84% → 1586 张
[影子开仓·占床]   APR 张数=1586 名义≈$769 (0.80x 权益)
```

### 8.4 TRAIL 参数定版 + **回测口径铁律**(2026-10-28)

#### 参数(方案A, 用户拍板)

| 参数 | 值 | 语义 |
|---|---|---|
| `risk.TRAIL_ARM_PCT` | **10** | 浮盈达 10% 启动追踪——**全局默认档**(弱单 p>0.32 / 非LR策略 / 恢复仓 / 手动仓); 实盘与影子共用 `engine/trail.go` `trailStep`。**[2026-11-28 由 1.25 上调至 7, 同日晚再上调至 10 —— 1m 完整顺序回测(4床/动态仓位/刹车) arm10 每笔 +0.92%/MDD −32.0%/期末 $100k vs arm7 +0.77%/−36.0%/$74k, 分年四年全胜; 1m 配对 t=4.51。代价: 笔数 −5.6%, 挤空月约 −10~13%]** |
| `risk.TRAIL_ARM_PCT_STRONG` | **10** | [11-07 p分层] LR **强单**(p≤TRAIL_P_SPLIT)启动线。**[2026-11-28 与默认档一起上调至 10, 两档同值 = 分层暂时失效]**。`trailArmOf` 取 max(本仓档, 全局档) → 在途仓重启后自动跟随新档。0=关闭分层 |
| `risk.TRAIL_P_SPLIT` | **0.32** | [11-07 p分层] 强单阈值: LR 信号 p≤0.32(含等号)用强单档, 否则默认档。0=关闭分层。逻辑唯一出处 `trade/trailarm.go` `TrailArmForScore` |
| `risk.TRAIL_GAP_PCT` | **0.10** | 从累计最优价回落 0.10% 即市价平 |
| **`risk.TRAIL_MARGIN_MODE`** | **1** | **[2026-12-04] 保证金口径总开关**。`1`=武装/回撤都按「浮盈 ÷ 保证金」判定；`0`=旧的**价格涨跌%**口径，逐位不变（回滚就改 0）。启用后上面 `TRAIL_ARM_PCT`/`TRAIL_GAP_PCT`/`TRAIL_REL_*`/`TRAIL_P_SPLIT` **全部不参与判定**。 |
| **`risk.TRAIL_ARM_MARGIN_PCT`** | **16** | 保证金收益率达 **16%** 才武装。口径关系：**保证金% = 价格涨跌% × 杠杆**，4x 下 16% ⇔ 价格 4%（已用 OKX `/account/positions` 的 `upl/margin/uplRatio` 逐位验证，差 0.000）。1m 回测（1812 笔/2023-09~2026-10）：受保护单 **71%**（现役 36%）、每笔 +0.921%（价格）/+3.68%（保证金）、min_eq **454**、连亏 **2 个月**（现役 5）、分年 0.78/0.86/1.12/0.86；**配对检验 vs arm10 t=−5.42 显著少赚** —— 明确是「用利润换覆盖面与连亏时长」的取舍，不是免费改进。 |
| **`risk.TRAIL_GAP_MARGIN_PP`** | **2.0** | 从**峰值保证金收益率回落 2.0 个百分点**平仓（绝对 pp，不随峰值放大）。价格 gap 0.4/0.5/0.6 扫描差 0.01pp = 平台，取 0.5%（=保证金2.0pp）。**杠杆越大，同一 2.0pp 对应的价格回撤越小**：4x→0.5%、2x→1.0%。 |
| **`risk.LOSS_STREAK_N`** | **3** | **[2026-12-04] 同币连亏拉黑阈值**（原代码默认 2）。同一 `symbol` 连续亏损满 N 笔 → 该币单独冷却 `LOSS_STREAK_CD_H` 小时，其余 400+ 币照常交易。**只按币，无全局计数**（`trade/executor.go:setCooldownByPnlLocked` 的 `e.lossStreak[symbol]`）。⚠ **`risk.loss_n` / `gate.LossN` 是死键，代码明写「闸不读」**，改那个无效。 |
| **`risk.LOSS_STREAK_CD_H`** | **24** | 连亏触发后的拉黑时长（小时）。显式写进 config 而不是靠代码默认值，否则 `deploy_check` 钉不住。 |
| **`risk.WIN_REENTRY_CD_MIN`** | **0** | **[2026-12-04] 盈利平仓后同币冷却分钟**（原默认 30，现关闭）。`0` = 平完立刻可重开。⚠ 历史上把这条从 3 分钟改到 30 分钟，是因为 10-27/28 出现「同一币一天反复开仓 7 次、第 6 次撞反向暴走把前 5 次利润全吐回」；1m 三年回测显示 0 与 30 的重复开仓次数只差 14-20%（COAI 51→61 次/3年），远低于当年「一天 7 次」的危险量级。 |
| **`risk.LOSS_REENTRY_CD_MIN`** | **0** | **[2026-12-04] 亏损平仓后同币冷却分钟**（原默认 30，现关闭）。`0` 不等于无保护——**连亏 3 笔的 24 小时拉黑仍然有效**，这一层才是真正防连环亏的闸。做多腿另有 `LONG_REENTRY_CD_H`（默认 4 小时），当前策略只做空不涉及。 |

**口径说明（必须成对阅读）**：`TRAIL_MARGIN_MODE=1` 时，`engine/trail.go` 用 `peakPx × lever` 与 `TRAIL_ARM_MARGIN_PCT` 比较；`lever` 优先用 **名义 ÷ 真实保证金** 反算（`effectiveLeverage`），不受 `Position.Leverage` 记录错误影响（实测 O-USDT-SWAP 引擎记 3x、OKX 实为 4x）。`TrailBest` 存储仍是**价格**，零迁移；在途仓的 `trail_arm_pct`（价格口径旧值）在保证金模式下被 `!mOn` 守卫忽略，**重启即生效**。

**扫参范围**: ARM {0.5,0.6,0.75,1.0,1.25,1.5,2.0,2.5,3.0} × GAP {0.05,0.08,0.10,0.15,0.20,0.30,0.40} = 44 组,
口径 `POSX=0.84`(扫 TRAIL 时) / `THR=0.36` / `TP_ATR=999`(TP 已证为死参数, 见下) / 往返 10bp。

| 判据 | 结果 |
|---|---|
| **GAP 单调性** | 完全单调: 0.05→-42.3% / 0.10→-43.8% / 0.20→-46.7% / 0.30→-48.7% / 0.40→-49.6%(全期MDD) ✅ 可信 |
| **ARM 单调性** | 全期MDD 单调: 0.50→-37.5 / 0.60→-39.5 / 0.75→-41.4 / 1.00→-42.1 / 1.25→-42.3 / 1.50→-45.4 ✅ |
| **ARM≥2.0 不可用** | 2.00 处 MDD **断崖 -58.8%**(1.50 是 -46.4%, 2.50 是 -53.7%) → 高 ARM 区不稳定 |
| **2026 MDD 不能选参** | 在 ARM 上非单调(0.75→-33.8 / 1.00→-27.7 / 1.25→-42.3) = 该区间噪声主导, 只认全期单调性 |
| **GAP=0.05 不采纳** | 只比 0.10 多 5.5% 收益、MDD 浅 1.5pp; **实盘 Go 是 tick 级更新 best, 比回测"前一根 LO"精细得多 → 0.05 在实盘会变成"启动即平"**。安全区 = 0.10~0.15 |
| **无 TRAIL 基线** | 日 +2.547% / 每笔 +1.093% / PF 1.58 / 胜率 64.9% / **MDD -66.0%** → TRAIL 是纯风险换收益: 去掉它收益 +39% 但回撤爆表 |

#### 🔴 回测口径铁律: TRAIL 的 `lvl` 必须用**前一根**的最优价

两个回测器只差一行, 结果差 32%:

| | `bt_live_1026.py:273` | `bt_mom_1028b.py:260` |
|---|---|---|
| 代码 | `lvl = best * (1+GAP)` | `lvl = prev * (1+GAP)` |
| best 含义 | **含当根 LO** | **前一根为止的 LO** |
| 同参数(1.5/0.2, POSX0.84) | 3239笔 / 每笔 **+0.871%** / PF **2.05** / MDD **-41.3%** | 3238笔 / 每笔 **+0.596%** / PF **1.72** / MDD **-48.5%** |

**为什么前者错**: 空单同一根 5m bar 内用「含当根最低价」算止损线, 再拿「当根最高价」判触发
= 假设可以"先看这根跌到哪再把止损挂上, 然后用这根涨到哪触发" —— **bar 内顺序未知 = 同根因果**。
实测高估 **每笔 +32%(0.871 vs 0.596)、MDD 浅 7.2pp(-41.3 vs -48.5)**。

**Go 实盘实现不用改**: `engine/trail.go` 的 `lvl = newBest * (1±GAP)` 在 **tick 级**是正确的 ——
每个 tick 有真实先后, 不存在同根顺序歧义。实盘真实表现应**介于两个口径之间**(tick 比 bar 精细、但比 bar-best 诚实),
所以用 **prev 口径评估 = 保守下界**, 符合"回测不许高估实盘"。实盘上线后必须用影子账本对账才算验证完。

**历史数字作废清单**: 2026-10-28 之前所有带 TRAIL 的回测结论(含 `-41.3% MDD` / `+0.871%/笔` / `PF 2.05`)
均出自 `bt_live_1026.py` 的高估口径, 一律作废。

### 8.4d [2026-11-28] TRAIL 武装线 1.25/2.5 → **7** + **动态盈利回撤**

#### 动机: 5m 回测把现役 TRAIL 高估了 1.07pp/笔

用 1m K 线重放同一批 2970 笔入场(2023-09-27 ~ 2026-10-28, 1127 天), 只把出场数据源从 5m 换成 1m:

| 出场类型 | 5m 账面 | 1m 真实 | 差 |
|---|---|---|---|
| **止损**(固定价单) | −14.2969% | **−14.2969%** | **0.0000pp** |
| 超时(600min 到点) | −1.744% | −1.412% | 0.33pp |
| **回撤跟踪** | **+4.347%** | **+1.665%** | **2.68pp** |
| **每笔合计** | **+1.073%** | **+0.006%** | **−1.067pp** |

**固定价触发的单两边逐位相同, 只有"看路径"的回撤跟踪差这么多** —— 证明不是计算错误, 而是 5m 看不见 bar 内回撤。
实盘 144 笔(11-19~11-27)每笔 −0.222% 与 1m 口径同向, 与 5m 口径相反。

**粒度误差只在低武装线时才大**(arm 越低, 回撤跟踪越频繁触发, 越吃 bar 内路径):

| 武装线 | 5m | 1m | 差 |
|---|---|---|---|
| 1.25% | +1.073% | +0.006% | **−1.067pp** |
| 2.5% | +0.350% | +0.223% | −0.127pp |
| 5% | +0.824% | +0.726% | −0.098pp |
| 7% | +1.011% | +0.932% | −0.079pp |
| 10% | +1.214% | +1.130% | −0.084pp |

⇒ **arm≥5 之后 5m/1m 只差 0.08pp, 5m 顺序回测对新配置可信; 只有 arm=1.25 的旧结论全部作废。**

#### 参数

| 键 | 旧值 | **新值** | 语义 |
|---|---|---|---|
| `risk.TRAIL_ARM_PCT` | 1.25 | **10** | 浮盈到 10% 才开始跟踪(弱单/非LR/恢复仓) |
| `risk.TRAIL_ARM_PCT_STRONG` | 2.5 | **10** | 强单同档(两档合一, P_SPLIT 暂时失效) |

> **[2026-11-28 面板口径]** 档位上调后, 在途仓 `pos_stops` 里仍留着旧档时代写下的 `TrailArmed=true`。
> 直接渲染原始标志会出现"绿色 TRAIL 上膛 10%"而峰值只有 7.8%、实际不会平仓的漂移。
> 现 `/api/positions` 的 `trailArmed` = `trailArmedShown(p)`(与 `trailDecideRel` 保护2 同口径), 原始标志另出 `trailArmedRaw`;
> `trailStep` 发现峰值 < 生效档位时把 `TrailArmed` 清回 false, 使真正跨线时能重新打一条 `[TRAIL] 追踪止损启动` 日志。

> **[2026-11-28 P1 武装口径统一]** 上面这条"清零"依赖 `trailPeakPct`(分母=开仓价), 而武装判定 `trailDecide` 原先用的是**比值口径** `(开仓价/最优价−1)` ——
> 两者差一个分母, arm=10 时差 **0.909pp**。峰值落进这条带里就会**每 tick 翻转**: `shouldResetArmed` 清零 → `trailDecide` 下一 tick 又武装 →
> 日志每秒刷「追踪止损启动 lvl=0.000000」、`pos_stops` 被反复重写, 而 `trailDecideRel` 保护2 恒返回 `lvl=0` ⇒ **该仓永远不会被 TRAIL 平掉**(只能超时/止损)。
> 实测 AT-USDT-SWAP 2026-11-28 18:37~18:53 刷 **2874 条**, 峰值卡在 9.22%(面板「最高 9.22%」< 武装 10%)。带宽随档位放大, 所以 arm 1.25/2.5 时代(带宽 0.015/0.061pp)一直没暴露:
>
> | 生效档 | 旧比值口径等效浮盈 | 摆动带宽 |
> |---|---|---|
> | 1.25% | 1.2346% | 0.015pp |
> | 2.5% | 2.4390% | 0.061pp |
> | 7% | 6.5421% | 0.458pp |
> | **10%** | **9.0909%** | **0.909pp** |
>
> 修法: `trailDecide` 武装改走 `trailPeakPct`(单一出处), `justArmed` 改以**真身状态跃迁**为准(并发副本会让同一次武装打 3-4 条重复日志)。
> 改后武装点比旧口径晚 0.909pp, 但**这正是 1m/5m 重放选 arm10 时用的口径**(`armcmp2_1128.py: peak=(1−best)*100`、`replay_full.py: (entry−prev_best)/entry`), 生产与回测由此重新对齐。
> 回归测试 `engine/trail_arm_consistency_test.go`(网格扫描 + AT 实盘数值 + 边界), deploy_check 钉 2 条(276 钉)。

| `risk.TRAIL_REL_DYN_R0` | — | **0.40** | 回撤比例起点 |
| `risk.TRAIL_REL_DYN_K` | — | **0.03** | 峰值每涨 1%, 回撤比例减 0.03 |
| `risk.TRAIL_REL_DYN_LO` | — | **0.10** | 回撤比例地板(防"峰值大→rel 0→到峰值即平") |
| `risk.TRAIL_REL_DYN_HI` | — | **0.70** | 回撤比例天花板 |
| `risk.TRAIL_REL_GAP` | 0.30 | 0.30(不变) | 动态未启用时的兜底固定值 |

**动态公式**(纯函数 `engine/trail.go:relDynPeakWith`, 单测 `engine/trail_reldyn_test.go`):

```
rel      = clamp(0.40 − 0.03 × 峰值浮盈%, 0.10, 0.70)
保留线   = 峰值浮盈% × (1 − rel)
平仓线   = 开仓价 × (1 − 保留线/100)      ← 空单
峰值浮盈% = (开仓价 − 最优价)/开仓价 × 100  ← 分母是开仓价, 不是现价
```

| 峰值 | rel | 回吐 | 平仓线 |
|---|---|---|---|
| 7% | 0.19 | 1.33% | 5.67% |
| 10% | 0.10(撞地板) | 1.00% | 9.00% |
| 15% | 0.10 | 1.50% | 13.5% |

设计意图: **小利润给空间, 大利润死抱**。固定 30% 是"不管赚多少都还三成", 于是 7% 峰值锁得最紧(2.1%)、20% 峰值还得最多(6%)——两个方向都错。

#### 回测依据(1m 重放, 同批 2926 笔, 配对)

| 档 | 每笔 | 剔最好10% | 最差年 | 近3月 |
|---|---|---|---|---|
| 现役(arm1.25/固定30) | **+0.006%** | −0.355% | −0.113% | +0.091% |
| arm7 + 固定30 | +0.920% | −0.054% | +0.278% | −0.271% |
| **arm7 + 动态** | **+0.932%** | **+0.147%** | **+0.386%** | **−0.195%** |
| arm10 + 动态 | +1.130% | +0.103% | +0.254% | −0.274% |

顺序回测(4 床 + 刹车 + 缩单闸 + 逐币滑点, $433 起, 3 年):

| 档 | 笔数 | 每笔 | 胜率 | PF | 全期MDD | 期末 |
|---|---|---|---|---|---|---|
| **arm7+动态+600min** | 2274 | +1.145% | 64.5% | 1.50 | **−40.8%** | **$219,638** |
| arm10+动态+600min | 2213 | +1.184% | 62.2% | 1.50 | −42.7% | $193,732 |

分年(arm7): 2023 +1.156% / 2024 +1.060% / 2025 +1.454% / 2026 +1.009%, **四年全正**;
年内 MDD: −19.3% / **−40.8%** / −26.9% / −28.5%(全期 −40.8% 全部来自 2024 一次)。
留一年交叉验证 4 折留出年全正(+0.05/+0.77/+1.70/+1.03); 参数在 arm 维度单调(2.5→5→7→10 = +0.22/+0.73/+0.92/+1.13),
动态回撤在 12 个格子形成平台(+0.907~+0.932), **不是单点尖峰**。

#### 🔴 档位迁移: 在途仓必须立刻用上新机制

`trailStep` 取档从"本仓档**无条件**覆盖全局"改为 **取两者较大者**(`engine/trail.go:trailArmOf`, 纯函数):

```
旧: tArm = pos.TrailArmPct > 0 ? pos.TrailArmPct : global
新: tArm = max(pos.TrailArmPct, global)          // trailArmOf
```

- **旧配置(全局 1.25 / 档位 1.25 或 2.5)结果逐位不变** —— 回归测试钉死
- 全局档上调到 7 后, 重启恢复的旧仓(记录 1.25/2.5)自动跟到 7, 否则在途仓永远用开仓时的旧档
- 面板 `trailArmPctOf` 与 `trailStep` 同源(同一纯函数), 防止显示与实盘漂移
- 单测: `TestTrailArmOf_档位迁移取较大者` / `TestTrailArmPctOf_与trailStep同源`

#### 代价(必须认)

1. **每笔期望为正, 但最近三个月(2026-08~10)约 −0.20%/笔** —— 不是"改完就赚"
2. **回撤变深**: 全期 −40.8%(收盘口径, MTM 更深); 2026 年 −28.5%
3. **全市场普涨月会亏**: 2024-02/03(93%/58% 的币涨超 10%)每笔 −0.26%/−0.81%
4. **单量从 16 笔/天 降到 2 笔/天**(52.7% 的单持满 600min)
5. **生存偏差未处理**(池子只有现存 419 币)

#### 回滚

删 `TRAIL_REL_DYN_*` 四键 + 两档 arm 改回 1.25/2.5 → 重启。**代码无需回滚**(四键缺失时 `relDynPeakWith` 原样返回固定 rel, 逐位等于旧行为)。

#### 工具(勿重复造)

- `D:/text/tmp/exp_exit1m_1127.py` = `replay_full.py` 副本 + 逐笔 dump(entry/sl/tp/arm/atr/cost_bp)
- `D:/text/tmp/pull1m_1127.py` = 按逐笔入场时刻拉 1m(6 并发, 1200 根/笔, 失败重试 4 次)
- `D:/text/tmp/sim1m_vps{5,6,7}_1127.py` = 1m 出场重放(arm/rel/动态/阶梯 网格)
- VPS `/opt/quant/cond_test.py` = 触价即平 vs 停满才平 × 成交价假设 对照(**结论: 5m 的"停满才平"优势 100% 来自不可实现的成交价假设**)

### 8.5 平仓后重开冷却对齐回测 (2026-10-28)

#### 变更

| 场景 | 旧值 | **新值** | env 覆盖键 |
|---|---|---|---|
| 盈利平仓 | 3 分钟(=1根5m) | **30 分钟** | `WIN_REENTRY_CD_MIN`(默认 30) |
| 亏损平仓·空单 | 15 分钟 | **30 分钟** | `LOSS_REENTRY_CD_MIN`(默认 30) |
| 亏损平仓·多单 | 4 小时 | 4 小时(不变) | `LONG_REENTRY_CD_H`(默认 4) |

统一入口 `trade.reentryCooldownMin(pnl, side)`(纯函数, `trade/reentry_cooldown_test.go` 钉死)。

#### 依据一: 回测器一直用 30 分钟

`bt_live_1026` / `bt_mom_1028b`: `free_after[ci] = 出场根 + GAP`, `GAP = 6` 根 5m = **30 分钟, 不分盈亏**。
引擎旧值比回测宽 **10 倍(盈利) / 2 倍(亏损)**。

#### 依据二: 实盘实证 —— 61% 的重开是无效交易

影子账 2026-10-27~28 共 32 笔平仓, 同币重开间隔中位 **12 分钟**, **61% 落在 30 分钟内**:

| 重开间隔 | 笔数 | 合计 | 每笔 |
|---|---|---|---|
| **<30 分钟** | **11 笔** | +2.37U | **+0.22U** |
| 30-120 分钟 | 1 笔 | +5.83U | +5.83U |
| **>120 分钟** | **6 笔** | **+77.12U** | **+12.85U** |

每笔 +0.22U 对应名义约 $600 → **+0.037%**, 而往返成本约 0.15%(≈0.9U) → **扣费后为负 = 纯手续费消耗**。
分币: `APR` 重开 6 次(间隔 4.6/6.1/5.6/20.6 分钟)合计 **-16.92U**; `DOOD`(9次)/`CHIP`(4次)含长间隔单, 分别 +21.29/+36.46U。

#### 依据三: 回测对冷却不敏感(诚实披露)

同一回测跑 5 种冷却口径, 结果几乎逐位相同:

| 冷却口径 | 笔/天 | 每笔% | PF | MDD |
|---|---|---|---|---|
| 6/6 根(30/30, 新值) | 2.93 | +0.574 | 1.81 | -39.3% |
| 6/3 根(旧 3分/15分) | 2.93 | +0.575 | 1.81 | -39.3% |
| 1/3 根(实盘旧值) | 2.93 | +0.574 | 1.81 | -39.3% |
| 12/12 根(60分钟) | 2.92 | +0.575 | 1.81 | -39.3% |

**说明回测里同币重开本来就极少**(床位常被其它信号占满), 冷却在回测中是死参数。
所以本改动**不是"提升回测成绩"**, 而是**修正实盘的行为偏差**(实盘单身少、床位空, 同币反复开)。
预期副作用: 实盘单量进一步下降(本来就低于回测的 2.93 笔/天)。

#### 推翻的旧结论

`trade/executor.go` 旧注释: "空单止损后 4-8h 重开每笔 +544bp 是最赚的一档, 任何冷却都使空单 -10.6%~-27.8%"。
该结论来自 **10-22 无 TRAIL 时代**, 且测的是 **4h/8h 级**冷却(会挡掉整个"4-8h 重开"黄金档);
15→30 分钟只切掉最密集的重开端, 与回测口径一致, 二者不冲突。

#### 附: TP 在当前配置下是死参数

`TP_ATR=72` 与 `TP_ATR=999`(显式不挂止盈) 跑出来**逐位相同**(3239笔/+0.871%/PF2.05/胜率84.7%/MDD-41.3%)。
原因: TRAIL 浮盈 1.25~1.5% 就启动, 而 TP 目标中位数 18.5% —— **任何 TP 都轮不到**。
高 ATR 币(ATR>1.39%, 占实际交易 30.3%)的 TP 甚至溢出成负价, 由 `calcStopsRef` 钳到入场价 1% 处挂单(永不成交)。
出场结构: TRAIL 为主 / SL 由 OKX OCO 兜 / 6h 超时仅 13.6%。
→ 出场调参一律改 TRAIL, 改 TP 无效。

### 8.6 部分成交窗口后决策: 留仓/补单/弃单 (2026-11-22 落地)

#### 机制真相(OKX 订单原始记录实测, 勿再翻案)

入场限价单是**排队单**: PROS 333→2 张那单的余量活了 2.3 秒被旧码撤掉(cancelSource=1=用户撤单),
AI 的余量 176 张在 +0.96s **真实成交**。"吃不满"的主因是旧码 1~2 秒内撤余量, 不是盘口快照失真(次因)。
另: fills 接口记录滞后 1~3s, 旧码拿滞后读数(如 13/189)判部分成交去撤单 = "盲区补成交"告警噪音的根源。

#### 语义(用户定规: 挂单期间别动它, 等窗口结束再决策)

1. **等满 `FILL_WAIT_SEC`(默认 120s)** 或订单终态/全成; 期间不撤单, 成交真值用 `GetOrderState` 的
   accFillSz/avgPx(权威), 有成交即置 `p.Filled`(本地 SL/TRAIL 监控全程覆盖部分成交)。
2. 窗口结束撤余量(保留 51400 三态裁决), 按成交比例分档:

| 档位 | 处置 | 依据 |
|---|---|---|
| ≥50% | 留仓, 按实际成交挂保护单 | 用户: "说不定窗口结束之前全成交了" |
| 5%~50% | **补单一次**(`fillTopup`: 对手价±ENTRY_IOC_CAP_PCT 限价, 等 FILL_TOPUP_WAIT_SEC=30s), 补完仍低于弃单线则弃单 | PROS 2/333 那种残仓没有意义 |
| <5% 或名义<$10 | **弃单**: 市价平掉残仓不占床 | 3 毛钱保证金的仓占床 15 分钟 |

3. **弃单冷却口径**: 原因记 `残单弃单`(与正常盈亏分开统计); 冷却 30 分钟(防"开→残→弃→马上又开"
   自转); **连亏计数豁免(不++也不清零)** —— 执行弃单不是策略亏损, 计入连亏会触发 24h 连亏冷却
   误封该币一整天(1 笔真亏 + 1 笔弃单 = 连亏 2 笔的雷)。

#### env 键(默认即最优, 不上面板)

| 键 | 默认 | 语义 |
|---|---|---|
| `FILL_WAIT_SEC` | 120 | 挂单等待窗口(秒), 窗口结束才决策 |
| `FILL_KEEP_PCT` | 50 | 留仓线(%), ≥此比例不补单 |
| `FILL_DISCARD_PCT` | 5 | 弃单线(%), <此比例直接弃单 |
| `FILL_DISCARD_MIN_USD` | 10 | 弃单名义线($), 名义低于此一律弃单 |
| `FILL_TOPUP_WAIT_SEC` | 30 | 补单等待窗口(秒), 只补一次不递归 |

#### 回放(两日实盘样本)

PROS 2/333($1.21) → 弃单档, 床位 15 分钟即释放; GRAM 47/217(21.7%) → 补单档, 差额 170 张按新盘口补足。

## 维护规则

1. 任何参数改动 = 同步改 ①对应配置/代码 ②本表 ③`scripts/backtest/bt_filters2.py` 常量 ④跑 `scripts/deploy_check.py` 直到 D 组全 PASS。
2. root 与 models/ 下同名 model pack 的 execution 必须逐字段一致 (deploy_check B3), 不一致即 FAIL。
3. 新参数入表必须写清 file:line 与口径含义, 禁止只写数值。
4. deploy_check D 组同时钉住 `configs/config.flex.json` gates 整段、`risk.SL_ABS_CAP=6`、`risk.MAX_RISK_PCT=0.144`([10-28 由 0.12 上调, 与 MAX_NOTIONAL 0.90 联解每仓 0.80~0.90x])、`max_positions=4`、`mr_fee=0.0004` 及 mr_fee↔cost_bp 一致性; B2 对 `models/model_hash.txt` 只读复核, 不回写。

## 1.14 回撤刹车 `DD_BRAKE_*` —— 2026-11-25 改为「峰值连续衰减」

| 键 | 值 | 位置 | 语义 |
|---|---|---|---|
| `DD_BRAKE_PCT` | **8.0** | `config.json` risk；判据 `engine/engine_scan.go:ddBrakeScale` | 权益距有效峰值回撤 ≥8% → 新仓保证金 ×`DD_BRAKE_SCALE`（只减新仓，不停止开仓/不强制平仓） |
| `DD_BRAKE_SCALE` | 0.5 | 同上 | 触发后新仓缩放 |
| `DD_BRAKE_RAMP` | **0.05** | `config.json` risk；判据 `engine/engine_scan.go:ddBrakeScale` | **2026-11-29 新增**：恢复线之上留 5% 宽的过渡带，新仓缩放从 0.5 线性爬回 1.0（防「刚过恢复线就开最大仓」）。`0` = 退回原二值行为 |
| `DD_BRAKE_DECAY_PER_DAY` | **0.02** | `config.json` risk；`engine/peak_state.go:BrakeDecayPerDay` | 峰值每日衰减比例（0=永不重置） |

**改了什么**：原实现 `engine_api.go` 每 7 天把 `peakEquity` 硬性重设成当前权益（`now-resetAt > 7*86400`）。
慢跌完全不受保护 —— 8 天从 500 阴跌到 400 时，第 8 天峰值被清成 400，刹车从未触发。

现实现：每次 SyncBalance 用 `updatePeak()` 把旧峰值按经过天数做指数衰减，再与当前权益取大：

```
peakEff = peak * (1 - DECAY)^(经过天数)
peakNew = max(peakEff, 当前权益)
恢复线  = peakNew * (1 - DD_BRAKE_PCT/100)
```

`resetAt` 语义从「硬清空时刻」变为「衰减起算点」；跨重启由 `(now - resetAt)` 补算停机期间的衰减，与在线逐日衰减等价。
落盘节流：相对变化 >0.1% 或距上次 >10 分钟才写（衰减让峰值每 10 秒都在变）。

**回测依据（3 年，MTM 逐根估值口径，四重验证：MTM 曲线独立重建 / 第二套实现逐位复现 / 5 随机种子扰动 / 分段）**：

| 组合 | 每笔 | 全期 MDD | 期末 | 最长连续半仓 |
|---|---|---|---|---|
| **8% + 衰减 2%/天（现役）** | +0.604% | **−39.4%** | $15,698 | 17 天 |
| 8% + 永不重置 | +0.616% | −37.2% | $15,879 | 268 天 |
| 8% + 30 天硬重置 | +0.604% | −39.4% | $15,597 | ≤30 天 |
| 12% + 7 天硬重置（旧现役） | +0.612% | **−46.0%** | $16,148 | 6 天 |

**期末差异不显著**：5 个随机种子下 12%/7天 比 8%/永不 多 0.74%，t=1.7（|t|<2）；而 MDD 差 9.1pp 在同样种子下波动仅 0.3pp。
即「同样的期望收益，更低的风险」。

**面板**：`/api/positions` 新增 `brake` 块（`on/peak/recoveryLine/decayPerDay/drawdownPct/daysToRelease`），
前端 `frontend/v2/app.js:renderBrake` 显示「生效中/未触发 · 峰值 · 每日衰减 · 恢复线 · 还差多少 · 约 N 天后自动解除」。

**单测**：`engine/peak_decay_test.go`（衰减公式 / 跨调用累加等价 / rate=0 永不遗忘 / 创新高抬升 / 实盘案例第 9 天解除 / BrakeStatus 数值）。


### 1.14.1 渐进释放 `DD_BRAKE_RAMP` —— 2026-11-29 上线

**问题（用户 2026-11-29 凌晨发现）**：原实现是二值跳变 —— 权益只要爬到 `峰值×(1-8%)` 这条线，新仓立刻从 ×0.5 跳到 ×1.0。**释放点常是反弹的局部高点，等于在局部顶开最大仓。**

实证 `O-USDT-SWAP` 2026-11-28 19:20:18：开仓时权益 ≈$440 > 恢复线 $426.13 → 刹车刚释放 → 名义 **$305.72（全仓）** → 亏 **−44.39U**；若仍在半仓只亏约 −22U。

**改法**：恢复线之上留 `DD_BRAKE_RAMP` 宽的过渡带，缩放线性爬回 1.0：

```
line = 1 - DD_BRAKE_PCT/100
x    = (权益/峰值 - line) / DD_BRAKE_RAMP
mult = DD_BRAKE_SCALE + (1 - DD_BRAKE_SCALE) * clamp(x, 0, 1)
```

`DD_BRAKE_RAMP <= 0` 时逐位退回原二值行为（线上 1 / 线下 `DD_BRAKE_SCALE`），有测试钉死。

**回测依据（3 年，HOLD=720，arm=10，逐 1m MTM 求权益；5 种子中位）**：

| RAMP | 期末$ | MTM回撤 | 每笔% | 剔尾% | 笔数 |
|---|---|---|---|---|---|
| 0（原二值）| 125,843 | −54.72% | 1.082 | 0.996 | 1581 |
| 0.02 | 123,654 | −53.45% | 1.084 | 0.998 | 1583 |
| 0.03 | 123,635 | −53.42% | 1.086 | 0.999 | 1585 |
| **0.05（现役）** | **125,504** | **−51.87%** | 1.091 | 1.005 | 1585 |
| 0.10 | 112,492 | −50.71% | 1.110 | 1.024 | 1586 |

**五档 MTM 回撤单调改善**；0.05 档期末 −0.27%（噪音内）、每笔/剔尾/胜率小幅同向。0.10 档回撤更好但期末 −10.7%（过渡带太宽 ≈ 长期半仓），故取 0.05。

**⚠️ 与已判死的「DD 滞回」不是一回事**：滞回防的是恢复线附近反复切换（3 年仅 36 次，判死）；本参数防的是「释放瞬间开最大仓」，方向完全不同。

**⚠️ MTM 口径差异（必须标）**：回测的「MTM 回撤」用**历史最高点**作峰值（−54.72%）；而引擎的 `peak_state` 带**每日 2% 衰减**（等价于滚动峰值），所以刹车实际看到的回撤更浅。报回撤数字必须写清是哪一口径。

## 1.15 信号成交量倍数标签 `vol=` —— 2026-11-25 观测上线（不参与决策）

**为什么**：`[信号]` / `[下单成功]` 行新增一个纯观测字段，记录「该信号 bar 的 5m 美元成交额 / 前 12 根中位」的倍数。零决策影响，只用于攒样本后回答一个问题：**信号落在爆量 bar 上时，实盘每笔收益是否更高。**

**依据（3 年 419 币，56.2 万个爆量事件，5m 成交额矩阵 `V_usd_1028.npy`）**：

| 分组 | n | 之后 30 分钟中位 | 上涨占比 |
|---|---|---|---|
| 全部爆量事件 | 561,943 | +0.000% | 49.7% |
| 模型 p<=0.36（信号） | 4,272 | **-0.231%** | **41.4%** |
| 模型 p 0.36-0.5 | 232,251 | -0.031% | 46.2% |
| 模型 p>0.5 | 325,029 | +0.043% | 52.4% |

爆量本身对方向零预测力（49.7% 约等于抛硬币），但**同一批爆量事件按模型 p 分层单调**，证明 lr_short 吃的就是「爆量后的衰竭」。信号落在 x50 以上爆量 bar 的密度是全样本基线的 **6.6 倍**。

同批数据还否掉了一个诱人动作：**爆量时平仓是错的**。今日 8 条逐笔 burst 实测「爆量即平」合计 -13.35% vs 实际 -3.80%（差 9.55pp）；爆量后 5 分钟中位 -0.172%、仅 33% 上涨。

**日志形状**：`vol=15.8x($25k/中位$1.6k)`

**实现**：`engine/engine_util.go` 的 `sigVolBurst()`（只读 `cache5m`，持 RLock）+ `volTag()`；接线点 `engine/engine_scan.go` 的 `[信号]` 与 `[下单成功]` 两行。

**不打标签的情形**（避免噪音，也避免除零）：缓存不足 14 根 / 当前根成交额 <=0（死盘、股票代币闭市）/ 窗口 12 根里有效成交额 <6 根 / 中位 <=0。

**已知边界**：股票代币在闭市时段成交额为 0，本字段恒缺失 —— 与挤空监测器的观测一致（43% 的分钟零成交）。加密腿不受影响。

**判读方法（攒够 2 周后）**：按 `vol` 分组比 `trades.db` 的 `pnl_pct`。判据：爆量组（>=10x）每笔收益 >= 安静组 +0.15pp（3046 笔样本的检测下限是 0.096pp/笔）。

**单测**：`engine/volburst_test.go`（9 例：正常/不足/零成交/多数死盘/全零/中位抗离群/格式/只读契约/两处日志带标签）。

**观测值落库（2026-11-28 P0）**：`vol` 等观测值现在也写进 `trades.db`，一笔成交一行 —— 归因不再需要 grep 日志 + 按 symbol+时间戳手工 join。10 个新列全部可空：

| 列 | 语义 | 来源 |
|---|---|---|
| `sig_p` | `1 - score`（lr_short 的模型概率 p） | `Position.SigP`，开仓时从 sig 落 |
| `sig_score` | 信号 score（=conf）；**0 = 本仓无观测值** | 同上 |
| `arm_pct` | 本仓 TRAIL 启动线（%浮盈），0 = 全局档 | `Position.TrailArmPct` |
| `vol_ratio` | 信号 bar 5m 成交额 / 前 12 根中位 | 同日志 `vol=` 字段 |
| `dev_bp` | (信号价 / 最后已收盘 Close − 1)×1e4 | 同日志 `偏离=` 字段 |
| `lag_s` | 手上 5m bar 收盘到下单的秒数 | 同日志 `滞后=` 字段 |
| `cache_age_s` | 5m 缓存上次刷新完成到下单的秒数 | 同日志 `缓存龄=` 字段 |
| `atr_pct` | 入场时 ATR% | `Position.EntryATR` |
| `peak_pnl_pct` | 持仓期最大浮盈% | `Position.HighestPnl` |
| `max_dd_pct` | 持仓期最大浮亏%（<=0） | `Position.LowestPnl`，唯一出处 `trade.TrackExtremes` |

**铁律**：
- 只有引擎自动开仓的单才有值，标记符是 `sig_score != 0`；恢复仓 / 手动仓 / 补录行一律落 **NULL**，**绝不写 0 冒充**。0 是合法观测值（"没爆量/没偏离"），NULL 才是"没测到"，两者混在同一个分桶里归因就是脏的。
- 日志字段与账本列**共用同一取值函数**（`engine.openLagNums`、`trade.sigDevBp`），定义上不可能漂移。
- 写不进去必须喊出来：`Executor.SetEntryExecObs` 返回 bool，失败打 `[观测列] ... 写入失败`。本项目已三次栽在「`UpdatePositionField` 静默不动作」（HighestPnl 两处 + trailStep），不许再有第四次。
- `max_dd_pct` 不落 `pos_stops`：进程重启后该笔只覆盖重启后的窗口，误差限于单笔统计，换零风险。

**为什么值得**：2026-11-28 做「13 笔止损有什么共同点」的归因，写了三版脚本去 grep 日志 + 手工对齐时间戳，第一版把匹配键建错（拿日志小时当入场时间），得出完全相反的结论。加列之后是一条 SQL。

**该组列的实测判别力（实盘 159 笔）**：`max_dd_pct` 最强 —— 曾跌破 -5% 的 27 笔胜率 36.4% 合计 -383.6U；全程没跌破 -2% 的 90 笔胜率 97.4% 合计 +245.4U。

**单测**：`trade/trade_obs_test.go`（6 例：列位与真值/NULL 语义/标记符/偏离公式/TrackExtremes/迁移幂等/两条记账路径源码契约）。


## 1.16 影子视图的回撤刹车 —— 2026-11-25 修「影子显示实盘刹车」

**现象**：面板切到「影子」分类，KPI 卡显示影子权益 $2500，但下面的刹车行仍写着「回撤刹车 生效中 · 新仓×0.50 · 峰值 $476（每日衰减 1.5%）→ 恢复线 $438」。两个数字来自两个账本，互相矛盾。

**根因（两层）**：
1. `/api/positions` 只有一个顶层 `brake` 块，由 `BrakeStatus(e.getTotalEq())` 用**实盘权益**算，而 `ShadowPeakOr()` 只在 `observeOnly=true` 时才换成影子峰值 —— 实盘模式下整块就是实盘的。
2. 前端 `renderBrake(rep)` 只读 `rep.brake`，**从不看当前视图**。

**修法**：
- 后端把 `BrakeStatus` 拆出纯函数 `brakeStatusOf(currentEq, peak, applies)`，新增 `ShadowBrakeStatus(shadowEq)`（用影子权益 + `ShadowPeak()`），并挂到 `/api/positions` 的 `shadow.brake`。
- `applies` 字段承载一个事实：**这份刹车到底作用不作用于影子**。
  - 纯观察模式（`observeOnly=true`）：主扫描的 `ddBrakeScale` 用的就是影子权益 + 影子峰值 → `applies=true`，影子按自己的回撤判定。
  - 并行影子（live + `SHADOW_PARALLEL=1`）：开仓走 `shadowSizeFor()`，只有 `posx / riskPct / capX` 三项，**不含 brake** → `applies=false`，面板显示「影子账户 独立尺寸 · 不占用回撤刹车」。
- 前端 `renderBrake(rep, shadowView)` 按视图取对应块；`applies=false` 时不再搬实盘数字。

**关键设计约束**：`applies=false` 时 `on` 必须恒为 false —— 否则前端会继续渲染「刹车生效中」，只是换成影子权益，仍然是错的。

**单测**：`engine/shadow_brake_test.go`（4 例：applies 开关 / 影子自己的权益判定 + 恢复线边界严格小于 / ShadowBrakeStatus 的 applies 跟随模式 / API shadow 块必须带 brake 的源码契约）。

**deploy_check**：3 条钉（`brakeStatusOf` 纯函数 / `ShadowBrakeStatus` / `"brake": e.ShadowBrakeStatus(`），现 PASS=257 FAIL=0。

**前端版本**：`app.js?v=20261125b`（v2/index.html 与 frontend/index.html 两处同步，否则根页会继续吃旧 js）。


## 1.17 影子超时平仓「第二驱动点」—— 2026-11-25 修 HYUNDAI 影子仓 778 分钟不平

**现象**：影子 HYUNDAI-USDT-SWAP 08:06 开仓，到 21:05 已持有 **778 分钟**（`HoldMaxMin=600`），超时 178 分钟仍未平；实盘同一笔 18:06 已按 600min 兜底平掉（+1.16U）。

**根因（职责分配缺口，不是判断逻辑错）**：
- 影子的 **SL/TP + TRAIL** 走 `engine_price.go` 的 WS 循环 → `checkPositionPriceEx` → `ShadowTryExit` / `trailStep`（正常，当日 30 笔影子平仓全部是 TRAIL）
- 影子的 **超时** 只在 `CheckShadowPositions()`（2s REST 轮询）里 → 它挂在 `CheckNakedPositions()` 的 CAS 锁 `_checkingNaked` 后面
- 该锁一旦卡住（REST 限流/网络阻塞），`CheckShadowPositions` 永不执行 → **影子超时永不触发**
- 硬证据：当日日志 `影子超时平仓` 计数 = **0**，而持仓 `holdMin=778 > holdMaxMin=600`

**修法**：新增 `Executor.ShadowForceCloseTimeout(p, price) bool`，在 `engine_price.go` 的影子循环里、`checkPositionPriceEx` **之后**调用。

**为什么放在 SL/TP 之后**：价格触发优先（SL/TP 谁先到谁赢），超时只兜「价格一直没动」这种情形；顺序颠倒会让本该止损的单被"超时"抢先平掉。

**四个不触发条件**（每个都有测试）：`HoldMaxMin<=0`（不限时语义）、`FilledAt.IsZero()`（时间不明 → fail-safe 挂着）、`price<=0`（绝不按 0 价结算）、非影子仓。

**单测**：`trade/shadow_timeout_test.go`（正常超时 / 59 分钟边界不触发 / 四个 guard / `shadowClose` 不误删 `e.positions` / 源码契约：engine_price 必须调用且顺序在 checkPositionPriceEx 之后）。

**deploy_check**：2 条钉 → 现 **PASS=259 WARN=3 FAIL=0**。

**残留**：`CheckNakedPositions` 的 CAS 锁为什么会卡住，本次没查（重启即复位）。若再次出现「实盘看门狗静默」，需要给该函数加执行时长告警。

## 1.18 执行层 A1/A2 —— 2026-11-29（记账延迟 + 状态丢失）

来源：11-29 执行层审计（旧 11-20 报告 53 条逐条核现状 + 日志实测）。全部属 Lane A（状态/记账层，不改交易判定）。

### A1 首轮防抖 4 秒复核 —— 记账延迟 33s → 约 5s

**现象（GRVT 2026-11-29 03:23 实证）**：

| 时间 | 事件 |
|---|---|
| 03:23:17 | `[同步] GRVT OKX查无此仓但本地Filled(首轮防抖,绝不单轮删), 保留下一轮确认` ← 交易所**已经平了** |
| 03:23:20~45 | 面板继续报 −12.62%（真实出场价 0.15076 = −11.23%） |
| 03:23:50 | 才落账 `[平仓补记] 出=0.15076 盈亏=−11.23%` |

**根因**：`noPosRounds` 需连续 2 轮「OKX 无仓」才删，而第二采样只能等主循环的 `time.Since(lastPosSync) >= 30*time.Second`（实测间隔 **31s**）。

**改法**：首轮防抖命中时把币收进 `followSyms`，在持锁应用段的 defer 里（**Unlock 之后**，LIFO 顺序保证）调 `scheduleFollowupSync` → 4 秒后补跑一轮 `SyncFromOKX`。
第二轮的 `noPosRounds` 已=1，走**完全同一条**被 11-20 幽灵仓事故验证过的删除+补记路径 —— 只改等待时长，不改任何判定语义。

**并发安全**：`SyncFromOKX` 入口有 `_syncFlight` singleflight（`executor.go:5468`），并发调用共享同一轮结果，不会并发写 `e.positions`；`syncFollowBusy` CAS 只用于合并重复派发。

**为什么不缩短 30s 常规周期**：那会让所有路径都更频繁打私有接口；本改只在实际发生「查无此仓」时补一次。

### A2 `coinDayLoss` / `recentCloses` 跨重启持久化

| 状态 | 作用 | 原来 | 现在 |
|---|---|---|---|
| `coinDayLoss[sym]` | 日内单币累计已实现亏损（`longRegimeGate` 判「该币今天亏掉多少点权益」）| **纯内存，重启清零** | 落 `risk_state.<acct>.json` |
| `recentCloses[sym]` | 平仓时间戳，5 分钟幽灵仓防重导窗口 | **纯内存，重启清零** | 同上 |

**语义安全**：`CoinDayLossU()` 按 CST 自然日比较 `coinDayLossDay`，跨日自动返回空表 → 恢复旧日期的表无害；`recentCloses` 是过去时间戳，5 分钟窗口外自然失效。

**过滤规则**：落盘只写 24h 内的 `recentCloses`（防无限膨胀）；加载时丢弃「未来时间戳」（防时钟漂移写入脏值）。

**锁序**：调用方持 `e.mu`，内部再取 `recentClosesMu` —— 全工程无「持 `recentClosesMu` 再取 `e.mu`」的反序路径（已 grep 核）。

**单测**：`trade/a1a2_fix_test.go` 8 例（落盘字段 / 跨重启恢复 / 跨日失效 / 时钟漂移过滤 / 旧文件兼容 / 延迟契约 / CAS 合并 / 异步执行并释放槽位）。

**deploy_check**：+3 钉 → **PASS=282 WARN=3 FAIL=0**。

## 1.19 逻辑漏洞审计四连修 —— 2026-11-29（P2 / P3-1 / P3-2 / P3-3）

来源：用户问「还有没有类似 TRAIL 那个逻辑漏洞」。逐行审计 `engine/trail.go` / `engine_monitor.go` / `engine_price.go` / `trade/executor.go` / `internal/sim` / `internal/risk`，确认 11-28 的「两把尺子」类问题（同一概念两处分母不一致 → 阈值带内永久翻转）已由 `trailPeakPct` 单一出处堵死，另查出 4 处残留隐患。

### P2 回测预过滤阈值与生产配置脱钩 —— 加钉

**位置**：`internal/sim/sim.go` 的 `btcPause` 预过滤 vs `internal/risk/gate_basic.go` 的 `btcUpPauseShortGate`。

**事实**：两侧**公式完全相同**（`(BTC价/当日开盘 − 1)×100`），阈值当前也都是 **2.0**，行为正确。但回测侧是硬编码、生产侧读 `config gates.btc_up_pause_pct` —— **没有绑定**，配置一改回测就静默失真且无任何报错。

**为什么不直接删预过滤**（2026-11-11 已试过）：删掉后 `risk.Config.BtcUpPauseShort=false` 的回归场景闸门不启用，BTC 涨日空单完全不拦（`TestSimShortDynCapWired` 会挂）。保留预过滤是正确取舍。

**改法**：字面量 `2.0` → 具名变量 `btcUpPausePctHard`，新增 `internal/sim/sim_align_test.go::TestSimBtcUpPauseThresholdAligned` 三向核对（回测常量 / `risk.Default().BtcUpPausePct` / 生产 `config.json` 与 `configs/config.flex.json` 的 `btc_up_pause_pct`）。**配置一改测试就红**。

⚠ 改 `btcUpPausePctHard` = 改回测结论口径，必须同步改 `risk.Default()` 并重跑全部闸判决。

### P3-1 实盘止损比建模的宽 —— 先量再改

**位置**：`trade/executor.go:1542` `calcStopsRef(currentPrice, sig.RefPx, ...)`，内部 `basis = max(price, refClosed)`、`slDist = basis × slPct/100`，但仍以 `price` 为锚点。回测（`replay_full.py` / `armcmp*`）只有 `sl_lvl = 1 + sl/100`，**纯按开仓价**。

**结论**：现价回落（现价 < 最后已收盘价）时实盘止损更宽 → 回测**高估撞 SL 率与单笔亏损**。实测「信号价 vs 成交价」偏离只有 −0.3~−13bp，宽出幅度预计也在 bp 级（**预计不材料**）。

**改法（本次只观测，不动公式）**：OpenPosition 里新增 `[SL基准放宽]` 日志，只在宽出 >1% 打印，把 `refPx / 现价 / 名义距离 / 实际距离 / 宽出%` 记下来。
**为什么不动公式**：改 `calcStopsRef` = 改实盘风险，且会让「SL_CAP 14→20」的回测增益重新标定 —— 必须先有实测宽出幅度再决定。等这批日志攒够样本后单独判。

### P3-2 峰值两份记录交叉校验 —— 补「看不出来」的缺口

**位置**：`engine/trail.go` 的 `trailStep`。

**失效模式（与 2026-11-28 TRAIL 事故同型）**：`pos_stops` 丢档/串仓 → `TrailBest` 回退 → `trailPeakPct` 归零 → `shouldResetArmed` 清 armed，且 `trailDecide` 的武装条件再也满足不了 → **该仓 TRAIL 永久失效，只能超时/止损**。

**已有防护**：`P1-7 单调守卫`（只允许 best 向更优方向推进）+ 30 分钟串仓口径。
**缺口**：状态丢失时**没有任何日志**，只会观察到「一个仓一直不武装」——正是最难排的故障。

**改法**：`trailStep` 的写回回调里加交叉校验 —— `trailPeakPct(TrailBest)` 与 `HighestPnl` 是同一概念的两份记录（同为「开仓价口径的峰值浮盈%」），偏离 >1.0pp 就打 `WARN [TRAIL峰值交叉校验]`。**只告警不改判定**（判定链路另有单调守卫兜着）。

### P3-3 `TrackExtremes` 首值起算 —— 修「最高 0.00%」误导

**位置**：`trade/executor.go` 的 `TrackExtremes` + `Position.ExtremesInit` 新字段。

**现象**：`HighestPnl` / `LowestPnl` 初值都是 0，一笔**全程浮亏**的单 `HighestPnl` 恒为 `0.00%`，面板/日志显示「最高 0.00%」被误读成「曾经打平过」。

**改法**：新增 `Position.ExtremesInit bool`；首次 `TrackExtremes` 用当次观测值起算 `HighestPnl`。**恢复仓/手动仓例外**：它们的 `HighestPnl` 由 `LoadHighestPnl` 从 pos_stops 读回（非零时不覆盖），否则重启丢峰值会让 P3-2 交叉校验误报。`LowestPnl` 保持「初值 0 = 从没浮亏过」旧语义不动（只修最高那一半）。

**单测**：`trade/p3_fixes_test.go` 3 例（全程浮亏真峰值 / 恢复值不覆盖 / 两份峰值记录同口径）+ `internal/sim/sim_align_test.go` 1 例。

### 本次刻意不动的

| 项 | 为什么不动 |
|---|---|
| `SL_CAP` 14→20 | 11-29 复测发现分年 2/2 分裂（2023/24 支持 20、2025/26 支持 14），是取舍题不是单向改进，等用户裁决 |
| `calcStopsRef` 的 refClosed 基准 | 改它 = 改实盘风险，需先有 P3-1 的实测宽出幅度 |
| 超薄盘/爆量入场闸 | 实盘 163 笔逐笔回放净 −16U，绝对阈值不跨期稳健，判死 |
| 相对流动性缩仓 | 敞口 >5x 的 45 笔合计 −1.04U，救不了，判死 |


## 1.20 连涨1天禁空 `NO_STREAK1_ON` —— 2026-11-30 上线

**规则**：开仓前按 **UTC 日线**（00:00 切）算该币"截至昨日"的连续上涨天数；**等于 1**（昨涨、前日不涨）→ 拒开，日志 `[连涨1天拒开] SYM p=... streak=1`。

**为什么**：币刚启动就空 = 接刀。等连涨 2-3 天（有回吐空间）再空。

| 连涨天数 | 笔数 | 每笔 | 胜率 |
|---|---|---|---|
| 0 天（昨跌/平） | 867 | +1.758% | 67.0% |
| **1 天** | **640** | **+0.433%** | **61.1%** |
| 2-3 天 | 994 | **+2.121%** | 67.5% |
| 4-6 天 | 393 | +1.879% | 68.7% |
| 7+ 天 | 32 | +0.237% | 68.8% |

**回测（1m 真实路径 / 3621 笔 / 231+184 币）**：
- 每笔 +0.98% → **+1.24%**（+26.5%）、PF 1.38 → **1.51**、剔尾 0.90 → **1.15**
- 期末 116,388 → **166,821**（+43.3%）、最低权益 429.79 → **446.62**
- 笔数 1683 → 1382（−17.9%）、信号量 4.96 → 3.76 单/天
- 2026-08 每笔 −0.62% → **0.00%**（翻正）；2026-10 −0.36% → −0.77%（恶化）
- 分年：2023 +0.50→+0.33（差）/ 2024 +0.79→+1.03 / 2025 +1.27→+1.80 / 2026 +0.90→+1.10

**严谨性验证**：
- **时间分割**：前 60%（2023-09~2026-01）发现、后 40% 验证，两段都是"1 天最差、2-3 天最好"
- **半年分段 7/7 同向**（差 +0.13 ~ +3.20pp）
- **12 个日切点（UTC 0~22 每 2 小时）全为正**：最强 UTC 00:00（+1.482pp，≈美股收盘后）、最弱 UTC 18:00（+0.339pp，美股盘中）
- **bootstrap 1000 次**：p5 35,262 → 71,849（+104%）、亏损概率 1.2% → 0.1%
- **成本×2**：期末 47,642 → ~60,000（+26%）

**⚠ 实现约束（最重要）**：
- **必须按 UTC 日切（`c.Ts / 86400000`）**。改成北京日（`+8h`）效应只剩 1/3（+1.48pp → +0.50pp）
- 至少 3 天数据，不足 → **fail-open**（池内 419 币均有 ≥30 天，实际触发率 0）
- 平盘（close 相等）不算涨
- 倒数第 1 天是"今日"（未收盘），不参与计算；streak 从"昨日"往前数

**开关**：env `NO_STREAK1_ON`，默认开；`=0` 关闭（无需重启改代码，重启生效）。

**回归测试**：`internal/strategies/lr_short/streak_test.go` 4 例（数据不足 / 昨跌 / streak1 / 连涨2天 / 开关）。

**已知弱点**：
1. 2023 年权益贡献 −0.17pp（那年只有 103 笔，样本小）
2. 2026-10 恶化 0.41pp（救 8 月、伤 10 月，两者幅度接近）
3. MDD 从 −29.83% 升到 −35.96%——是 s1 峰值更高导致的比率变化，绝对最低权益反而更高（446.62 > 429.79）

## 1.21 加密超额床位 `max_positions_crypto` —— 2026-12-03

### 语义
- `config.json` 顶层 `max_positions_crypto`（生产 **99**）= **加密币**（非美股/商品代币）可开到的**总持仓数**上限；美股/商品代币仍受 `max_positions`（4）限制。
- `0` 或 `<=max_positions` = 关闭，行为与改动前**逐位一致**（单测钉 `posForSymbol` / `posLimitForSymbol` / `bedsAvailable` 三组默认档）。
- 超额只受**保证金**与原有单仓风险闸约束（POSX 0.698 / MAX_RISK_PCT / MAX_NOTIONAL_X_EQUITY / 流动性闸全不变）。

### 生效点（三层都必须改，漏一层=静默失效）
1. `engine/engine_scan.go` Phase2 满仓闸：`remainingSlots = bedsAvailable(maxPosCeiling(), currentActive)`；`[满仓评估]` 判据同样走 ceiling。
2. `engine/engine_scan.go` 逐候选复检：`maxPosFor(c.symbol)`（美股 4 / 加密 99）。
3. `trade/executor.go` `OpenPosition` 最后一道硬闸：`posLimitForSymbol(risk.IsStockToken(sym), e.maxPos, e.maxPosCrypto)`，由 `main.go` 的 `executor.SetMaxPosCrypto(cfg.MaxPositionsCrypto)` 注入。

### 2026-12-03 P0 事故与修法（commit 15c6e94）
- 17:58 首次上产时只改了 (2) 与 Phase1 快速过滤，**Phase2 仍用 `getDynamicMaxPos()` 算 remainingSlots** → 满 4 床即 `return`，日志每轮 `[满仓评估] 仓位满 4/4` + `[满仓] N个候选未开仓（无空位，B1）`，加密单池零新增（18:23:48 起实证）。
- 修法：Phase2 与满仓日志改用 `maxPosCeiling()`；执行层同步注入上限（否则即使引擎放行，`OpenPosition` 仍按 4 拒单）。
- 验收口径（运行时真触发）：满 4 床后出现 `[开仓预算] 本轮开N个 每仓$X (已有4仓 ...)` 且**不再**出现 `[满仓评估] 仓位满 4/4`；美股候选仍被 `[满仓] SYM 开仓前复检槽位已满 4/4` 拦下。
- 回滚：`config.json` 的 `max_positions_crypto` 置 0 + 重启（无需回滚二进制）。
