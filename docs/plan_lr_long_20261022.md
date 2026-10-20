# LR 兼职做多腿 · 具体实施方案（v1 · 2026-10-22 · 待批）

> 判决依据：X4 组合回测（746 天，4 仓共用）随机扫描序 10 种子：总账 **+1439.3% ± 50.2**（现役两腿 +703.3%）；多腿 4.2 笔/天、+15.5bp/笔。1012 老多腿 10 种子全负（-228±24）判死；挑单=未来函数判死；镜像闸/企稳件证伪；A3H 过滤包留档为紧缩模式。
> 回测口径声明：入场间隔"持仓窗贪心 48 根"（生产 held+6 会**更多**单，量偏保守）；同根选床按币序（随机序敏感性已验结论稳健 std≈3.5%）；逐笔%口径无复利；返佣 +0.10%/笔；SL 穿仓 1.5x 为成本模型（实盘=真实滑点）。

## 1. 信号定义（逐字钉死）

| 项 | 值 | 出处 |
|---|---|---|
| 模型 | `models/model_pack_mtf7b.json`（现役 LR 空侧同包，**零新增文件**） | engine/v2_bridge.go:182 `lr_short.New(resolve(s.Model),…)` |
| 分数 | p = sigmoid(w·x+b)，特征走现役 LR 管线（parity 已验 8.5e-14） | internal/strategies/lr_short/strategy.go |
| **开多条件** | **0.65 ≤ p < 0.90**（下含上不含） | 回测 X4 逐字口径 |
| 币种 | 仅加密币（`stockTokenSet` 名单外），`long_stock_block=true` 复用 | internal/risk/gate_basic.go；configs/config.flex.json:90 |
| 时段 | 复用现役加密开仓窗（`us_open_block_*` 家族 → 06:00-23:00 语义），**禁止手写时间判断**（闸死事故教训） | config.flex.json:76-79 |
| 去重 | 一币一仓 + 平仓后 6 根（30min）冷却，复用现役 [已有持仓] 机制 | trade/executor.go |
| 不设 | 无 p99 门、无逐币阈值、无多单配额、无挑单排名（未来函数判死） | 判决记录 |

## 2. 出场与几何（LR 腿专属参数 · 扫参定案 2026-10-22）

> **注意：不复用 lgb_long_r12 的 exec 块（sl_atr12/tp_atr36/hold240）——LR 腿几何是独立扫参产物。**

| 项 | 值 | 出处 |
|---|---|---|
| SL | **min(16×ATR, 8%×价)**，地板 2% | run_lrl_sweep.py 阶段1：SL16/TP24 格 +1332.4% vs 现役格 +1088.9%（+22%），两时代同向、邻域单调平坦 |
| TP | **24×ATR**，地板 4%，不封顶 | 同上（TP24 全列最优：反弹落袋型钱源，与空侧"鱼越等越大"相反） |
| 超时 | **180min** 按收盘平 | 超时对照 180(+1443.8) > 240(+1332.4) > 360(+1180.4) 单调 |
| 入场带 | **0.65 ≤ p < 0.90** | 组合终测 X21：唯一两时代双正（+152.5/+1499.2），0.60 带两时代翻脸出局 |
| SL 执行 | OKX OCO 触发单（protect_coverage 自动覆盖校验） | trade/ 现链路 |

> 边界旗标【中】：SL/TP/超时三轴均在搜索框边上仍单调（SL16=框顶、TP24=框底、180=框底），按预注册"延框无效"冻结——留钱在桌上不追（防钓鱼）。
> 终测账（746 天 4 仓组合）：X21 总账 +1651.7% vs 旧几何/旧带 X4 +1439.3%（+14.8% 过换参线）；SL 地板 2%/TP 地板 4%/穿仓 1.5x 口径不变。

> 注：`Signal.SLPct/TPPct`（signal/signal.go:25-26）填值与 v2_bridge 地板钳制的最终关系，以行为级测试断言**最终生效值**为准（测试项里钉死）。

## 3. 仓位与风控（零新增）

- 4 仓共用（config.json:10 `max_positions:4`），MAX_RISK_PCT=0.12（config.json:181），EnsureStopMargin/openLeverageCap/强平收窄全部走现役 OpenPosition 链路（trade/executor.go:724）。
- 同币任意方向已有仓位 → 不再开。多单并发上限沿用现役 `max_long_pos=2`（=X5 形态，与无配额 X4 统计打平，无需改）。

## 4. 代码改动清单

### 第 0 步：停掉 LGBM 做多（判决：1012 腿死刑）

| # | 文件 | 改动 | 量 |
|---|------|------|-----|
| 0 | configs/config.flex.json:49 | **`lgb_long_r12.enabled: true → false`**（停 LGBM 做多；证据：三腿组合 +1151.6% < 两腿 +1414.2%，10 随机序 solo 全负 -228±24。旧 lgb_long.enabled 已是 false 不动。停它=给 LR 腿腾床，实盘它近期也近乎摆设） | 1 行 |

> 附：`max_long_pos: 2`（config.flex.json:66）= 多单并发上限 2，即 X5 形态（与 X4 统计打平），**维持不动**。

| # | 文件 | 改动 | 量 |
|---|------|------|-----|
| 1 | internal/strategies/lr_short/strategy.go（或新包 lr_long） | 分数算出后加高分端分支：p∈[0.65,0.90) & 加密 & 窗内 → `Signal{Direction:"buy", Score:p, SLPct, TPPct, Strategy:"LRLONG"}` | ~60 行 |
| 2 | engine/v2_bridge.go（:182 一带） | 接线进扫描循环 + 日志 `[LR多头出线] p=…` / `[LR多头拒绝] reason=…` | ~20 行 |
| 3 | configs/config.flex.json | 新键 `lr_long_on=false` / `lr_long_min=0.65` / `lr_long_max=0.90`（键名与 Flex 结构体 tag **一致**——双结构体陷阱，deploy_check 钉死） | 3 键 |
| 4 | 对应 config 结构体 | 加字段+解析 | ~10 行 |
| 5 | 行为级测试 | 边界 0.6499✗/0.65✓/0.8999✓/0.90✗、美股币拒、23:00-06:00 拒、一币一仓、SL/TP 最终值、超时 240min | ~150 行 |
| 6 | deploy_check | 钉 lr_long_on/min/max + long_stock_block=true + execution 几何四参 | ~20 行 |

## 5. 上线验收链（一步不许跳）

1. `go test -p 1` 全绿（-p 1 防 GOCACHE 锁冲突假报错）；
2. deploy_check 全 PASS（含新键钉子）；
3. **infer parity 对拍**：生产 p 值 vs 回测脚本 p 值，误差 <1e-6，重点验 0.65-0.90 带内样本（cmd/lrparity 或 scripts/infer_parity_test.py）；
4. `go build -o engine_new.exe .` → **exe 时间戳 > commit 时间戳**（铁律，被抓过两次）；
5. commit（v2-refactor 无 remote，本地 commit 即终态）；
6. **用户手动重启**（硬约束）；
7. 当天真账验收：日志出现 `[LR多头出线]`→`[LR多头开仓]`，OKX positions-history 出现多单仓位，SL/TP 距离与 execution 参数一致（±地板钳制）。

## 6. 回退

- **一键**：`lr_long_on=false`（不用回滚代码、不用重启两次以外的操作）；
- 代码级：git revert + 重建 exe。

## 7. 上线后监控（预注册判据）

- 每周拉 OKX positions-history 多单腿账（realizedPnl 含费），对照回测预期：**4.2 笔/天 ±、+15.5bp/笔 ±**；
- **4 周累计为正 → 留**；4 周为负且样本 ≥30 笔 → 切紧缩模式（A3H：mom24<0 & BTC 当日跌 & 避开 9/22 点，届时实现，config 开关）再观察 2 周；紧缩仍负 → 关闸收档；
- 预期风险明示：彩票腿月度波动极大（历史单月 -300%~+900% 区间都出现过），**以 4 周累计论英雄，单月亏损不砍**。

## 8. 明确不做（防走样清单）

① 挑单排名（未来函数）② 镜像五闸（证伪）③ 多单配额（无益）④ 动 SL/TP 几何（六关终审）⑤ 1012 腿（死刑）⑥ 紧缩模式本期不上（留档）。

## 9. 工期

代码+测试+验收链：一次到位（半天内）；重启与真账验收：用户执行。批准即动工。
