# quant-engine-go

OKX 永续合约（USDT-SWAP）量化交易系统：**单进程 Go 实盘引擎 + Python(LightGBM) 训练管线 + 跨语言特征逐位校验**。真实金运行。

当前策略：**ML 三分类（zbt60, 34维, 261树）**，做多+做空，5m 信号 + 1H/4H 上下文，出场由评分器+OCO 服务端保护。

> ⚠️ 版本以 `git tag`/`git describe` 为准（当前 `v1.63.3-x`）。根目录 `VERSION` 已忽略。

---

## 0. 关键数字（2026-09-13，全部真样本外）

| 口径 | PF | 备注 |
|---|---|---|
| 回测 窗1 09-03→09-13 | **1.34** | 492 笔，FEE 0.10% 已扣 |
| 回测 窗2 08-29→09-08 | **1.44** | 477 笔 |
| 混合费率(开仓maker 0.02%) | **1.46 / 1.51** | 同交易纯费率差，已实装(v1647) |
| 实盘 3日 80 笔（旧污染样本） | 0.97 | 仅作量具对齐参考 |

评估框架：`lab_v2/`（**诚实评估**——预注册判定规则、双窗、多 seed 报中位数不挑最大、
模型固定只动出场以消除重训偏差）。

## 0.5 三个硬问题与解法（面试叙事）

**1. 训练-服务偏斜（时间维度）** — 引擎曾用滞后 5~16 分钟的 K 线决策（无条件丢最后一根 bar），
conf 系统性虚高 5~10pp。修复后实盘 conf 分布与验证集一致（lp≥0.50 占比 1.12% vs 1%），
回测与实盘**首次对齐**。教训：实时系统 vs 离线回测有差异时，先查数据时间戳。

**2. 跨语言特征一致性** — Python 训练、Go 推理，34 维特征两边独立实现。
`tools/featparity` 对同一输入逐位比对，否则实盘等于在跑另一个模型。

**3. 评估的自欺** — 单窗挑参数/样本内窗/坏量具曾制造 PF 1.47 幻觉（实盘 0.97）。
6 个出场变体 × 2 窗全部否决的记录保留在 `lab_v2/exitlogs/` —— **否决记录与通过记录同样重要**。

**费率工程** — OKX 按成交时"谁先挂簿"判 maker(0.02%)/taker(0.05%)。spread≥0.10% 时挂同侧
post-only（穿越即拒单，成交必为 maker），费率 0.10→0.07 实证 PF +0.065（双窗一致）。

已修复代表性 bug（全量见 `TODO.md` 20 项）：主循环启动阻塞致"零信号"、4H 覆盖不足致只扫 1/5
的币、风控闸门量纲错误、训练不可复现（`as_completed` 顺序不确定）等。

---

## 1. 架构总览

```
main.go                程序入口
  ├─ 加载 config.json
  ├─ 初始化 client(realClient 始终实盘余额) / wsManager / sigEngine / executor / tradeDB / eng
  ├─ 启动 frontendWS(前端推送) + 价格广播 goroutine(1s 一次)
  └─ 注册 HTTP 路由(:8081) + 引擎 Start() 主循环

config/                配置加载 + 所有可调参数结构 (config.go 92 行)
okx/                   OKX REST/WS 客户端 (client.go 1131 行) + 类型定义(types.go)
  └─ FlexFloat         自定义 JSON 类型，兼容 OKX pos 字段的 number/字符串/null 漂移
signal/                信号层（核心）
  ├─ signal.go         1530 行。EvaluateMTF() / StrategyRouter.Evaluate() 是开仓信号入口 (ML模型加载后实盘走 evaluateML 路由, 2026-09-11 更正)
  ├─ multi_strategy.go StrategyRouter 路由(把 extra 周期数据传给 EvaluateMTF)
  ├─ state_detector.go 市场状态辅助判定
  └─ templates*.go     备用模板策略(非主路径)
engine/                引擎主循环 + 行情缓存 + 仓位编排
  ├─ engine.go         2410 行。scanCycle(并行扫描) + 开仓调度 + 持仓巡检
  ├─ ws_manager.go     WS 订阅 + REST tickers 全市场兜底 + 重连 + 内存泄漏修复
  ├─ regime.go         市场状态(bull/bear/range)判定 (EMA20/50 + ADX>25)
  ├─ portfolio_risk.go 组合层风控(VaR / 回撤缩放)
  ├─ monitor.go        监控采集
  └─ frontend_ws.go    前端 WebSocket 推送
trade/                 执行层
  ├─ executor.go       2493 行。OpenPosition / CheckPositions / CheckProfitProtection(评分器) / OCO / 裸奔看门狗
  └─ trade_db.go       trades.db(SQLite) 成交记录持久化
cmd/backtest/          回测器(1785 行)，直接调 signal.EvaluateMTF 做历史信号→出场仿真
```

### 单一信号源设计（铁律）

`signal.EvaluateMTF` 同时被实盘 `engine.scanCycle` 和 `cmd/backtest` 调用，**回测即实盘信号，不存在"两套信号"**。历史 Python 回测脚本（`scripts/bt_*.py`）与引擎真实代码脱节，一律禁止用于出 PF/信号量结论。

### 平仓逻辑一致性状态（重要）

`CheckProfitProtection`（实盘）与 `liqScoreAt`（回测）权重框架已于 v1.34.75 对齐（均读同一组 `envFloat` 权重）。唯一结构性差异：**OBI（盘口失衡）**——实盘用真实 `RealtimeOBI` 盘口数据，回测器无盘口历史故不建模该维度（历史曾用成交量比近似，v1.34.90 已删）。其余 5 个软因子（pnl/dd/wick/mom/time）语义一致。

---

## 2. 构建与运行

### 2.1 编译

```bash
# 主程序（产物 quant-engine.exe，Windows）
go build -o quant-engine.exe .

# 回测器
go build -o backtest.exe ./cmd/backtest/
```

要求 Go ≥ 1.21（见 `go.mod`）。

### 2.2 启动

```bash
./quant-engine.exe
```

- 默认监听 `:8081`，浏览器打开 `http://localhost:8081` 为 Web 监控面板。
- 日志同时写 `stdout` 与 `engine.log`（append 模式）。**引擎运行时 `engine.log` 被进程占用，不要手动删除运行中的日志文件。**
- API Key 首次通过 Web UI 填写（`/api/setup/keys`）；实盘/模拟盘在 UI 切换。
- 行情源：OKX REST + WebSocket，经本地代理 `127.0.0.1:7890`。WS 单 IP 有推流上限，已用 REST `tickers` 全市场兜底（每 3s 轮询）绕过。

### 2.3 启动流程细节（main.go）

1. panic 捕获 → 写 `engine.log` + stdout（不丢堆栈）。
2. 注册 `SIGINT/SIGTERM` 优雅退出（`eng.Stop()` 后 defer 执行）。
3. 加载 `config.json`。
4. 创建 `client`（默认 `SetDemo(true)` 防初始化误查实盘持仓）+ `realClient`（仪表盘余额始终显示实盘，独立于 `client` 的模式）。
5. `sigEngine.SetClient(client)` 注入 OKX client 供 OBI 实时因子；`SetOIClient(client)` 供 OI/多空比测量。
6. `executor` + `tradeDB("trades.db")` 初始化。
7. `eng = engine.New(...)`，`SetDemoMode(true)` 与 client 一致。
8. `frontendWS` 启动，价格广播 goroutine 每 1s 推一次全部 tick。
9. 注册路由 → `eng.Start()` 进入主循环。

### 2.4 进程管理铁律

- 引擎运行时**不要删 `engine.log`、不要 `git checkout` 未提交改动、不要擅自重启**。
- 查持仓/诊断用 HTTP 接口，不要 `grep` 日志：`GET /api/account/positions`、`/api/autotrade/status`、`/api/debug/cache-count`。
- 杀进程用精确 PID：`taskkill /F /PID <pid>`（禁止 `taskkill /F /IM python.exe` 之类模糊匹配，会误杀其他进程）。

---

## 3. 策略逻辑（均值回归 MR）

### 3.1 多时间框架

| 维度 | 周期 | 用途 | 数据源 |
|------|------|------|--------|
| 信号 / 出场 | 5m（实时 tick 价评估） | 偏离度、RSI、ATR、SL/TP | `candles5mClosed` + `currentPrice` |
| 方向过滤 | 1H | `recentDown`（做多要求 1H 跌）/ 做空 `recentUp` 已关闭 | `cache1H` |
| 市场状态 | 1H EMA（regime.go，`ClassifyAll` 每 1 分钟刷新） | `regime == range` 才做空 | `cache1H` |

> 注意：regime 数据源自 v1.34.73 起是 **1H**（非 4H）。回测器 `cmd/backtest` 默认 `REGIME_TF=4H` 是**错的**，须显式 `REGIME_TF=1H` 才对齐实盘。

### 3.2 真实开仓条件（signal.go，2026-08-16 现状）

**做空（MR 逆势，赌回落）** —— 主条件 `signal.go:1069`：
```
dev5m > devThreshShort (= DevATRMultShort × ATR%, clamp 到 [地板, 上限])
  && rsi > RsiShortFloor (60)
  && atrOK(atrFloorShort=0.25)              // ATR 过低(低波动)不接
  && atrPct >= atrMinShortPct              // 同上
  && regime == "range"                     // 只在横盘市做空(ADX>25 强趋势市禁空, 防逆势接飞刀)
  && surge > 1.0%                          // 近15m涨幅>1%才空(暴涨后均值回归空间大)
  && 未在 1H 单边上涨禁令内 (ShortTrendBan=4.0%,  uprising>4% 禁空)
  && 未触发急跌护栏 (DropGuard, 近1h从坑里反弹>D% 禁空)
  && 未触发强趋势/放量/无上影线/近前高/上涨加速 等候选过滤器 (A~F 开关, 默认全关)
```
注意：做空**不要求 1H `recentUp`**（回测证去 recentUp 做空 PF 反而 +121.6%→+194.7%，因横盘市里"5小时前涨"≠"现在涨"，常接假横盘真上涨飞刀）。如需恢复设 `SHORT_USE_RECENTUP=1`。

**做多（MR 逆势，赌反弹）** —— `signal.go:1170+`：
```
dev5m < -devThreshLong (= DevATRMultLong × ATR%)   // 价格偏离均线下方(超卖)
  && rsi < RsiLongBase (15)                         // 极端超卖
  && atrOK(atrFloorLong=0.35)                       // 低波动垃圾信号过滤
  && recentDown (1H 实时价 < 5根1H前收盘价, 确认跌势)
  && 做多峰值追踪: dev5m > peakLow×0.995           // 从最低点回升 0.5% 才进, 防接飞刀
  && regime != bear (除非 LONG_BAN_BEAR=1, 否则 bear 市要求更强超卖 LongRsiBear)
```
注意：做多**有峰值追踪**（从最低点回升 0.5% 才进），做空**无峰值追踪**（MR 逆势做空需要在峰值进，等回落反而错过）。

### 3.3 出场（四层优先级）

1. **评分器平仓** `CheckProfitProtection`（主力，详见 §4）
2. **硬回撤保护**（确定性 `return`）：峰值 ≥ `ddThreshold` 且回吐比例 > `ddRatioFor(side,峰值)` 立即平，不依赖实时管线新鲜度
3. **SL/TP 硬线**（ATR 倍数，`clampPct` 到 `[地板, 上限]`）：
   - 做多：`slATRMultLong × ATR%`（默认 12×）
   - 做空：`slATRMult × ATR%`（默认 6×）/`tpATRMult`（默认 8×）
   - ATR 取不到时回退 config 固定 SL/TP（6.0/8.0）
4. **超时兜底** `CheckPositions`：`HoldMaxMin × 2`（做多 96×2=192min / 做空 60×2=120min），仅极端情况

> `config.json` 的 `mr_max_hold_min_long/short` 对常规平仓**完全无效**——评分器 `W_TIME` 默认 0（timeTerm 恒为 0），真正硬生效只有 ×2 兜底。该字段只是 `HoldMaxMin` 的计算基数。

---

## 4. 平仓评分器（CheckProfitProtection）

实盘 `trade/executor.go:1959`，回测 `cmd/backtest/main.go:840`，两者权重框架已对齐。

### 4.1 因子与权重（均 envFloat 可读，默认值两边一致）

| 因子 | 变量 | 默认 | 计算逻辑 |
|------|------|------|----------|
| 浮盈 | `W_PNL` | 25 | `min(pnlPct, 3.0)/3.0 × W_PNL`（封顶 3%）|
| 回撤 | `W_DD` | 25 | 峰值>0.5% 时，`min(回吐比例,1.0) × W_DD` |
| 反向大影线 | `W_WICK` | 20 | 做多 `RealtimeWickHi > X_WICK_RATIO(0.6)` / 做空 `RealtimeWickLo > 0.6` → 趋势衰竭信号 |
| 反向斜率加速 | `W_MOM` | 15 | 做多 `RealtimeMom < 0` / 做空 `RealtimeMom > 0` → 反向动量 |
| 盘口失衡 | `W_OBI` | 15 | 做多 `RealtimeOBI < X_OBI_MIN(-0.1)` / 做空 `RealtimeOBI > 0.1` → 净卖/买压 |
| 持仓时长 | `W_TIME` | 0 | 关闭（timeTerm 恒 0）|

总分 `score = pnl + dd + wick + mom + obi + time`，`score > X_LIQ_GATE(默认 65)` → 平仓。

### 4.2 硬约束（独立于评分）

- **确定性回撤硬平**：`latestHighest >= ddThreshold` 且回吐 > `ddRatioFor` → 直接平（不进 score，不依赖管线新鲜度）。
  - 做多 `ddThresholdLong = 1.0%`，做空 `ddThresholdShort = 2.0%`（实盘证做空 0.3% 过度敏感，PNUT 案例 +0.52%→-0.13% 倒亏）。
  - `ddRatioFor = max(0.10, 0.50 - peak×0.05)`。
- **降级安全网**：实时上下文超 10s 未更新 → 退回 `legacyProfitProtect`（静态 DD + 移动止损，峰值>0.8% 激活，做多 `×0.995`/做空 `×1.005` 追踪）。防管线挂了裸奔。
- `X_LIQ_GATE <= 0` → 关闭评分器，退回 legacy 静态逻辑。

### 4.3 水下因子（澄清）

2026-08-16 实盘**整段删除** `W_UNDER` 死代码（默认 0 从未生效）。回测器同步移除。任何以 `W_UNDER=20` 为基准的历史扫描结论（如"做多102%/做空27.6%/总129.6%"）**对当前实盘已失效**。

---

## 5. 配置

### 5.1 config.json（运行时注入，被 .gitignore 忽略，含 Key 不入库）

主要字段：
- `max_positions`：6（同时最多持仓数；实际动态上限 `getDynamicMaxPos = min(6, floor(总权益×0.95/1.5))`，余额缩水会卡更低）
- `margin_per_pos_pct`：0.35（每仓目标保证金占权益比，v1.34.x 从 0.20 提升）
- `mr_max_hold_min` / `mr_max_hold_min_long`(96) / `mr_max_hold_min_short`(60)：评分器预期时长，非硬上限
- `max_account_leverage`：13.0
- `ws_candidate_limit`：WS 实时推送优选币数上限
- `demo`：实盘 false / 模拟盘 true
- `okx` / `okx_real`：两套 Key（启动默认 demo=true，UI 可切）

信号硬参数（signal.go 包级 const，可被 config 或 env 覆盖）：
| 参数 | 值 | 含义 |
|------|-----|------|
| `DevATRMultLong` / `devATRMult` | 2.5 / 2.5 | 做多/做空入场偏离门槛 = 该倍数 × ATR% |
| `slATRMultLong` / `slATRMult` | 12.0 / 6.0 | 做多/做空止损 = 该倍数 × ATR% |
| `tpATRMult` | 8.0 | 止盈 = 该倍数 × ATR% |
| `RsiLongBase` / `RsiShortFloor` | 15 / 60 | 做多 RSI 上限 / 做空 RSI 下限 |
| `atrFloorLong` / `atrFloorShort` | 0.35 / 0.25 | ATR 准入下限（过滤低波动）|
| `ShortTrendBan` / `LongTrendBan` | 4.0 / 6.0 | 做空/做多 1H 单边趋势禁令（%）|

### 5.2 环境变量（覆盖评分器/信号扫描）

| 变量 | 默认 | 用途 |
|------|------|------|
| `W_PNL/W_DD/W_WICK/W_MOM/W_OBI/W_TIME` | 25/25/20/15/15/0 | 评分器权重 |
| `X_LIQ_GATE` | 65 | 评分器平仓总分门槛（≤0 关评分器）|
| `X_WICK_RATIO` | 0.6 | 影线占区间比阈值 |
| `X_OBI_MIN` | -0.1 | 盘口净卖/买压阈值（做多拦 OBI<-0.1）|
| `ADX_MIN` | 25 | regime 趋势强度门槛 |
| `REGIME_TF` | （回测器默认 4H，**须设 1H**）| regime 周期 |
| `STRATEGY` | T1/T2/T4 | 回测：纯做多/纯做空/双向 |
| `HOLD_LONG` / `HOLD_SHORT` | 96/120 | 回测持仓时长（分钟）|
| `DD_LONG` / `DD_SHORT` | 1.0/2.0 | 回测硬回撤峰值门槛 |
| `SHORT_ALLOW_TREND` | 关 | 回测：去 regime==range 限制 |
| `LONG_BAN_BEAR` | 关 | 回测：bear 市禁止做多 |
| `TIMEOUT_PROFIT_ONLY` | 关 | 回测器专属：超时平仓仅对盈利仓生效（**实盘未实现**）|

---

## 6. 回测（cmd/backtest）

**直接调用 `signal.EvaluateMTF`**，与实盘同款信号，是验证参数改动的权威工具。

### 6.1 用法

```bash
backtest.exe
# 或带 env：
REGIME_TF=1H STRATEGY=T4 HOLD_LONG=96 HOLD_SHORT=120 \
  W_PNL=25 W_DD=25 W_WICK=20 W_MOM=15 W_OBI=15 W_TIME=0 \
  DD_LONG=1.0 DD_SHORT=2.0 \
  backtest.exe
```

回测器读取 `scripts/.cache_5m_60d.json`（由 `scripts/fetch_ohlcv.py` 拉取，60 天 5m 数据，需 `pages=173`）。

### 6.2 回测器局限（必须知晓）

- **不建模杠杆/强平/滑点**（设计如此，代码注释明示）——输出的 PF 是"信号+出场层"PF，不含资金层损耗。实盘 PF 与回测 PF 的鸿沟来自**执行层**（OCO 失败/强平/超时），非信号策略。
- **OBI 维度缺失**（无盘口历史），故"评分器平仓"笔数/做多收益与实盘在 OBI 维度有差异，但 PF 量级不受影响。
- **wick/mom 源不同**：回测用已收盘 K 线派生，实盘用实时 tick 字段（`RealtimeWickHi`/`RealtimeMom`），语义一致、数据源不同（回测用已收盘 5m bar 的固有取舍）。
- **`REGIME_TF` 必须设 1H**：否则回测用 4H regime（错配），做空 PF 会被显著扭曲（295 笔/PF1.32 假 vs 设 1H 得 342 笔/PF1.51 真值）。

### 6.3 信号量外推警告

回测器扫 `scripts/.cache_5m_60d.json` 实际仅 **157 币**（非前端全选 423）。157→423 线性外推会高估——边际币多为 BTC/ETH 类低波动币，MR 信号密度远低于线性。报"扫描全市场一天多少信号"时必须说明是 157 币外推且非线性。

---

## 7. HTTP API 路由（main.go，:8081）

### 引擎控制
| 路由 | 说明 |
|------|------|
| `/api/autotrade/status` | 引擎状态（running/balance/positions/goroutines/scanning）|
| `/api/autotrade/start` `/stop` | 启动/停止自动交易 |
| `/api/autotrade/log` | 日志流 |
| `/api/autotrade/scan` | 当前是否扫描中（布尔）|
| `/api/autotrade/signals` | 当前候选信号列表 |
| `/api/autotrade/update-symbols` | 更新扫描币池（前端全选在此调用）|
| `/api/autotrade/switch-mode` | 实盘/模拟盘切换 |

### 诊断（只读）
| 路由 | 说明 |
|------|------|
| `/api/debug/cache-count` | `price_cache_count` / `scan_pool_count` / `mode`（验证推送完整性）|
| `/api/account/positions` | 当前持仓（**实盘/模拟盘须区分**，模拟盘环境 OKX APP 不可见）|
| `/api/account/balance` `/balance/full` | 余额（full 含各币种明细）|
| `/api/account/funding` `/orders` `/trades` | 资金费率 / 挂单 / 成交 |
| `/api/account/resync` | 强制重新同步余额+持仓 |
| `/api/data/realtime/<SYM>` | 实时价 + 毫秒 ts（证伪冻价）|
| `/api/data/historical/<SYM>?interval=1D` | 历史 K 线（OKX 直接拉）|
| `/api/data/tickers` | 全市场 tickers |

### 交易 / 设置
| 路由 | 说明 |
|------|------|
| `/api/trade` `/trade/contract` | 手动下单 |
| `/api/trade/cancel` | 撤单 |
| `/api/trade/contract/close` | 平仓 |
| `/api/account/transfer` `/sell-all` | 资金划转 / 全平 |
| `/api/setup/status` `/setup/keys` | Key 设置状态 / 保存 Key |
| `/api/portfolio` `/monitor/stats` `/ml/stats` `/alerts` | 组合 / 监控 / ML / 告警 |
| `/api/trades` `/trades/stats` `/trades/analysis` | 成交历史 / 统计 / 分析 |
| `/ws` | 前端 WebSocket 推送（日志 + tick）|

---

## 8. 引擎主循环（scanCycle）

`engine.go:631`，**分批并行扫描**（每批 100 币，4 轮覆盖全部 411 币），防重入（`_scanning` 原子标志）。

每轮 scanCycle：
1. **Phase 1（并行读价）**：`freshAllPrices` 拉全市场价格 → 各币 goroutine 并行调用 `freshAllPrices` 取价 → 跳过 WS 价缺失/过期的币（等 REST 兜底）。
2. **信号生成**：对每个币调 `sigEngine.EvaluateMTF`（信号冷却 5 分钟内的币跳过，防刷屏+省算力）→ 生成 `Signal{Direction, Score, SL, TP}`。
3. **Phase 2（串行写开仓）**：按 Score 降序，检查持仓数 / 杠杆刹车 / 黑名单 → 调 `executor.OpenPosition` 下单（maker 限价单，挂对手价，正常立即成交 = maker 费率 0.04%）。
4. **持仓巡检** `CheckPositions`：遍历持仓，依次跑 评分器平仓 → 硬回撤 → SL/TP 硬线 → 超时 ×2 兜底。OCO（止盈止损单）由独立 goroutine 管理，裸奔看门狗（NakedPositions 检测）兜底强平 + 30 分钟黑名单防死循环。

> WS 推流：OKX 单 IP 有总量限制，423 币实盘 WS 每轮 100-248 币过期。已用 REST `tickers` 每 3s 全市场兜底（绕过单 IP 限制）。诊断：`/api/debug/cache-count` 的 `price_cache_count` 应接近全市场币数。

---

## 9. 关键修复记录（v1.34.x 近期）

| 版本 | 修复 |
|------|------|
| v1.34.91 | 修复 OKX `pos` 字段类型漂移（number/字符串/null）导致持仓同步崩溃 → `FlexFloat` 自定义 UnmarshalJSON；新增 `okx/flexfloat_test.go`。此 bug 表现为引擎无法同步真实持仓→风控/名额计算失准（"开 4 仓就不开了"真凶之一）|
| v1.34.90 | 回测器删 `volTerm`（OBI 成交量代理）与 `underwaterTerm`，彻底对齐实盘（实盘无此二项）；补 README；清理根目录垃圾；修 `.gitignore` 误吞 `cmd/backtest` 源码目录 |
| v1.34.75 | regime 数据源 4H→1H；评分器权重改为 envFloat 读（与回测对齐）|
| v1.34.66 | 仅 `LONG_RF_MA=1` 落地（回撤 56.6%→21.9%），其余因子扫描证伪未动 |
| v1.34.55 | 做多 OBI 实时因子上线（默认 `LONG_OBI_MIN=0` 关闭，温和阈值 -0.1 可开）|

---

## 10. 已知文档/代码不一致点

| 问题 | 状态 | 说明 |
|------|------|------|
| `VERSION` 写 `v1.0.0` | 过期 | 实际以 git tag 为准（v1.34.91）|
| `signal.go` 注释写 SL=12/10 | 与代码不符 | 实际以 config/包级 const 为准，注释过期 |
| `OpenPosition`/`CheckPositions` 注释写"做多8h/做空1.5h" | 过期 | 实际以 `mr_max_hold_min_*` + `HoldMaxMin×2` 为准 |
| 回测器 `REGIME_TF` 默认 4H | 错配 | 须显式 `REGIME_TF=1H` 对齐实盘 |
| 回测 Python 脚本 | 已废弃 | 铁律：回测只用 `cmd/backtest` |
| `api/`、`risk/` 空目录 | 已删除 | 历史遗留 |
| `TIMEOUT_PROFIT_ONLY` 回测开关 | 仅回测器 | 实盘 `CheckPositions` 无条件超时平仓，未实现"仅盈利仓"语义 |

---

## 11. 测试

```bash
go test ./...                                    # 全量单元测试
go vet ./okx/ ./trade/ ./engine/ ./signal/       # 静态检查
go build -o quant-engine.exe .                   # 编译主程序
go build -o backtest.exe ./cmd/backtest/         # 编译回测器
```

关键测试：
- `okx/flexfloat_test.go`（pos 字段三种 OKX 返回格式）
- `trade/profit_protect_hard_dd_test.go`（硬回撤评分器路径触发/不误杀）
- `signal/*_test.go`、`trade/*_test.go`（OCO、裸奔看门狗、部分成交、入场价）
- `engine/portfolio_risk_test.go`

> 改完 Go 代码须：`go build` → `go vet` → `go test ./...` → 改 `cmd/backtest` 参数扫一遍确认信号/PF 未破坏 → 提交 git + 打 tag → 交给用户重启加载（agent 不擅自重启运行中引擎）。

---

## 12. 快速问答

**Q: 回测和实盘信号一致吗？**
A: 信号（`EvaluateMTF`）100% 一致（同一函数）。平仓评分器框架已对齐，唯一差异是 OBI 维度（实盘有真实盘口，回测无）。回测 PF 不含杠杆/强平/滑点，实盘 PF 与回测的鸿沟来自执行层（OCO 失败/强平/超时）。

**Q: 为什么"开 4 个仓就不开了"？**
A: 多重因素叠加——① 余额缩水（如 $24→$8.81）使动态上限 `floor(权益×0.95/1.5)` 从 6 卡到 5；② 每仓最低 $1 保证金底线 + 总杠杆刹车（所有仓保证金和 ≤ 权益×0.98）；③ **OKX `pos` 字段类型漂移导致持仓同步崩溃**（v1.34.91 已修），引擎误判本地持仓状态。重启加载新代码后观察 `/api/account/positions` 是否恢复正常。

**Q: 为什么根目录之前一堆 csv/exe？**
A: 回测输出和编译产物未纳入 git 时散落。现已通过 `.gitignore` + 清理解决；`scripts/` 子目录含大量 `bt_*.py`（按铁律禁止的 Python 回测脚本）需用户单独授权后再清理。

**Q: 改完代码怎么验证？**
A: `go build -o quant-engine.exe .` → `go test ./...` → 回测器扫一遍确认信号/PF 未破坏 → 提交 + 打 tag → 用户重启加载（不擅自重启）。
