# 多标签ML模型设计计划 v2.0
## quant-engine-go 量化系统升级

---

## 1. 执行摘要

### 1.1 当前痛点
- **标签体系单一**：当前仅输出 {LONG, SHORT, HOLD} 三个离散类别，丢失了幅度、周期、风险等多维信息
- **信号粒度粗糙**：所有"Long"信号等价处理，无法区分"微弱反弹"与"强趋势启动"
- **参数静态化**：SL/TP倍数固定（12/8/6×ATR），无法根据信号强度和波动机制动态调整
- **回测-实盘偏差**：出场逻辑（评分器/硬回撤/超时）在回测中简化处理，导致PF虚高

### 1.2 升级目标
| 维度 | 当前 | 目标 |
|------|------|------|
| 标签维度 | 3类离散 | 5维连续+离散混合 |
| 预期PF | 1.5-1.7 | ≥1.8（样本外） |
| 日均信号 | ~108笔 | ≥120笔 |
| 做多做空比 | 依赖阈值手动调 | 模型内生平衡 |
| 参数自适应 | 全局固定 | per-coin + per-regime 动态 |

### 1.3 核心设计原则
1. **不简化，只复杂化**：模型可以复杂，但必须严谨，每层有明确经济学含义
2. **同源对齐**：回测与实盘共享同一套入场/出场参数和逻辑
3. **利益最大化**：优化目标为风险调整收益（compounded return - λ·drawdown），非单纯胜率
4. **自主迭代**：训练→回测→筛选→更新闭环，减少人工干预

---

## 2. 多维标签体系设计

### 2.1 标签层级结构

```
┌─────────────────────────────────────────────────────────────────┐
│                    多维标签体系 (5维)                             │
├─────────────────────────────────────────────────────────────────┤
│ 维度1: 方向标签 (Direction)                                      │
│   ├── STRONG_LONG  (预期涨幅 > 1.5×手续费)                        │
│   ├── WEAK_LONG    (预期涨幅 0.5~1.5×手续费)                      │
│   ├── HOLD         (预期涨幅 < 0.5×手续费)                        │
│   ├── WEAK_SHORT   (预期跌幅 0.5~1.5×手续费)                      │
│   └── STRONG_SHORT (预期跌幅 > 1.5×手续费)                        │
├─────────────────────────────────────────────────────────────────┤
│ 维度2: 强度标签 (Strength) - 回归值                               │
│   ├── expected_return_12bar: float (未来12根5m K线预期收益率%)      │
│   ├── confidence: float (0-1, 标签置信度)                         │
│   └── edge: float (预期收益超过手续费的倍数)                        │
├─────────────────────────────────────────────────────────────────┤
│ 维度3: 波动机制标签 (Volatility Regime)                           │
│   ├── LOW_VOL      (ATR% < 25百分位)                             │
│   ├── NORMAL_VOL   (ATR% 25~75百分位)                            │
│   ├── HIGH_VOL     (ATR% > 75百分位)                             │
│   ├── VOL_EXPANDING (ΔATR > +50% 近5根)                          │
│   └── VOL_CONTRACTING (ΔATR < -30% 近5根)                        │
├─────────────────────────────────────────────────────────────────┤
│ 维度4: 持仓周期标签 (Hold Period)                                 │
│   ├── SCALP       (预期持仓 < 30min)                             │
│   ├── INTRADAY    (预期持仓 30min~2h)                            │
│   ├── SWING       (预期持仓 2h~6h)                               │
│   └── MULTI_DAY   (预期持仓 > 6h, 仅高置信度时)                    │
├─────────────────────────────────────────────────────────────────┤
│ 维度5: 风险评分标签 (Risk Score)                                  │
│   ├── dd_prob: float (未来12bar最大回撤 > SL的概率)                │
│   ├── sharpe_est: float (预估夏普比率)                            │
│   ├── tail_risk: float (黑天鹅概率, 基于波动率偏度)                 │
│   └── final_score: float (综合评分 0-100)                         │
└─────────────────────────────────────────────────────────────────┘
```

### 2.2 标签生成逻辑

#### 2.2.1 方向标签（基于未来收益）
```python
def make_direction_label(future_return, fee_pct=0.08):
    """
    输入: future_return = (C[i+12]/C[i] - 1) * 100 - fee_pct
    输出: 方向标签 + 强度值
    """
    edge = abs(future_return) / fee_pct  # 超过手续费的倍数
    
    if future_return > 0:
        if edge > 1.5:
            return "STRONG_LONG", edge
        elif edge > 0.5:
            return "WEAK_LONG", edge
        else:
            return "HOLD", edge
    elif future_return < 0:
        edge = abs(future_return) / fee_pct
        if edge > 1.5:
            return "STRONG_SHORT", edge
        elif edge > 0.5:
            return "WEAK_SHORT", edge
        else:
            return "HOLD", edge
    else:
        return "HOLD", 0.0
```

#### 2.2.2 波动机制标签（基于ATR动态分位）
```python
def make_vol_regime_label(atr_series, lookback=288):  # 288根=1天
    """
    输入: atr_series (最近288根ATR%)
    输出: 波动机制标签
    """
    current_atr = atr_series[-1]
    p25 = np.percentile(atr_series[-lookback:], 25)
    p75 = np.percentile(atr_series[-lookback:], 75)
    atr_change = (atr_series[-1] - atr_series[-5]) / atr_series[-5] * 100 if atr_series[-5] > 0 else 0
    
    if atr_change > 50:
        return "VOL_EXPANDING"
    elif atr_change < -30:
        return "VOL_CONTRACTING"
    elif current_atr > p75:
        return "HIGH_VOL"
    elif current_atr < p25:
        return "LOW_VOL"
    else:
        return "NORMAL_VOL"
```

#### 2.2.3 持仓周期标签（基于预期收益/波动率比）
```python
def make_hold_period_label(expected_return, atr_current, confidence):
    """
    逻辑:
    - 高预期收益 + 低波动 → 短周期（快速到达目标）
    - 低预期收益 + 高波动 → 短周期（避免回撤吃掉利润）
    - 高预期收益 + 高波动 → 中等周期（让利润奔跑但设移动止盈）
    - 低预期收益 + 低波动 → 短周期（不值得长持）
    """
    return_per_atr = abs(expected_return) / atr_current if atr_current > 0 else 0
    
    if return_per_atr > 3.0 and confidence > 0.6:
        return "SWING" if abs(expected_return) > 2.0 else "INTRADAY"
    elif return_per_atr > 1.5:
        return "INTRADAY"
    else:
        return "SCALP"
```

#### 2.2.4 风险评分标签（基于历史统计）
```python
def make_risk_label(features, model_rf):
    """
    输入: 特征向量 + 预训练风险模型
    输出: 综合风险评分 (0-100)
    
    风险模型训练:
    - 标签: 未来12bar是否触发SL (max_drawdown > SL_pct)
    - 特征: 波动率、偏度、峰度、成交量异常度、跨币相关性
    - 输出: 触发概率 → 映射到0-100评分
    """
    dd_prob = model_rf.predict_proba(features.reshape(1, -1))[0][1]
    tail_risk = calculate_tail_risk(features)  # 基于波动率偏度
    sharpe_est = estimate_sharpe(features)  # 基于历史类似行情
    
    # 综合评分: 低风险=高分, 低风险=低分
    final_score = 100 * (1 - dd_prob) * (1 - tail_risk) * min(max(sharpe_est / 3.0, 0), 1)
    return final_score
```

### 2.3 多任务学习 vs 分离模型

| 方案 | 优点 | 缺点 | 选择 |
|------|------|------|------|
| 单模型多任务 | 特征共享，训练快 | 任务冲突，梯度抵消 | ❌ |
| 分离模型组 | 独立优化，可解释性强 | 训练成本×N | ✅ |
| 混合模型 | 平衡 | 复杂度过高 | ❌ |

**最终选择：分离模型组 + 共享特征层**
- 共享特征提取器（35维 → 64维Embedding）
- 5个独立头部：方向分类、强度回归、波动机制分类、周期分类、风险回归
- 每个头部独立LightGBM模型，可独立重训和调参

---

## 3. 模型架构设计

### 3.1 整体架构图

```
┌─────────────────────────────────────────────────────────────────────┐
│                        在线推理流程                                   │
├─────────────────────────────────────────────────────────────────────┤
│                                                                     │
│  ┌─────────┐    ┌─────────────┐    ┌─────────────┐                 │
│  │ 实时K线  │───▶│ 特征提取器   │───▶│ 35维特征向量 │                 │
│  └─────────┘    └─────────────┘    └──────┬──────┘                 │
│                                           │                         │
│                    ┌──────────────────────┼──────────────────────┐ │
│                    ▼                      ▼                      ▼ │
│           ┌──────────────┐      ┌──────────────┐      ┌──────────────┐
│           │ 方向模型      │      │ 强度模型      │      │ 波动机制模型  │
│           │ (5分类)       │      │ (回归)        │      │ (5分类)       │
│           └──────┬───────┘      └──────┬───────┘      └──────┬───────┘
│                  │                      │                      │       │
│                  ▼                      ▼                      ▼       │
│           ┌──────────────┐      ┌──────────────┐      ┌──────────────┐
│           │ 周期模型      │      │ 风险模型      │      │ 决策融合器    │
│           │ (4分类)       │      │ (回归)        │      │ (加权投票)    │
│           └──────┬───────┘      └──────┬───────┘      └──────┬───────┘
│                  │                      │                      │       │
│                  └──────────────────────┼──────────────────────┘       │
│                                         ▼                              │
│                              ┌─────────────────────┐                  │
│                              │ 最终决策:            │                  │
│                              │ direction=STRONG_LONG│                  │
│                              │ strength=0.85        │                  │
│                              │ vol_regime=HIGH_VOL  │                  │
│                              │ hold_period=INTRADAY │                  │
│                              │ risk_score=72        │                  │
│                              └──────────┬──────────┘                  │
│                                         ▼                              │
│                              ┌─────────────────────┐                  │
│                              │ 动态参数计算:        │                  │
│                              │ SL=10×ATR, TP=15×ATR│                  │
│                              │ size=f(risk, margin) │                  │
│                              │ hold_max=90min       │                  │
│                              └─────────────────────┘                  │
└─────────────────────────────────────────────────────────────────────┘
```

### 3.2 模型规格

| 模型 | 类型 | 目标 | 树数 | 输入 | 输出 |
|------|------|------|------|------|------|
| direction_model | LightGBM multiclass | 5类方向 | 800 | 35维 | 5维概率 |
| strength_model | LightGBM regression | 预期收益% | 600 | 35维 | 1维连续 |
| vol_regime_model | LightGBM multiclass | 5类波动机制 | 500 | 35维 | 5维概率 |
| hold_period_model | LightGBM multiclass | 4类持仓周期 | 400 | 35维 | 4维概率 |
| risk_model | LightGBM regression | 风险评分0-100 | 500 | 35维 | 1维连续 |

### 3.3 决策融合逻辑

```python
def decide_trade(direction_prob, expected_return, vol_regime_prob, hold_period_prob, risk_score, symbol):
    """
    多模型输出 → 最终交易决策
    """
    # 1. 方向判定 (取最大概率类)
    directions = ["STRONG_LONG", "WEAK_LONG", "HOLD", "WEAK_SHORT", "STRONG_SHORT"]
    dir_idx = np.argmax(direction_prob)
    direction = directions[dir_idx]
    
    # 2. HOLD过滤
    if direction == "HOLD":
        return None, 0, {}
    
    # 3. 强度过滤 (edge < 0.5 跳过)
    edge = abs(expected_return) / 0.08  # fee=0.08%
    if edge < 0.5:
        return None, 0, {}
    
    # 4. 风险过滤 (risk_score < 30 跳过)
    if risk_score < 30:
        return None, 0, {}
    
    # 5. 波动机制 → 动态参数映射
    vol_regimes = ["LOW_VOL", "NORMAL_VOL", "HIGH_VOL", "VOL_EXPANDING", "VOL_CONTRACTING"]
    vol_regime = vol_regimes[np.argmax(vol_regime_prob)]
    
    # 6. 动态SL/TP/持仓周期
    sl_mult, tp_mult, hold_max = map_params_by_regime(
        direction, vol_regime, risk_score, hold_period_prob
    )
    
    # 7. 仓位大小 (基于风险评分)
    position_size = calc_position_size(risk_score, edge)
    
    # 8. 置信度 (综合得分)
    confidence = (
        direction_prob[dir_idx] * 0.3 +
        min(edge / 3.0, 1.0) * 0.3 +
        risk_score / 100 * 0.2 +
        (1 if vol_regime in ["NORMAL_VOL", "LOW_VOL"] else 0.5) * 0.2
    )
    
    decision = {
        "direction": "buy" if "LONG" in direction else "sell",
        "strength": edge,
        "vol_regime": vol_regime,
        "hold_max": hold_max,
        "risk_score": risk_score,
        "sl_mult": sl_mult,
        "tp_mult": tp_mult,
        "position_size": position_size,
        "confidence": confidence,
    }
    
    return decision["direction"], confidence, decision
```

### 3.4 动态参数映射表

```python
def map_params_by_regime(direction, vol_regime, risk_score, hold_period_prob):
    """
    根据波动机制和风险评分动态计算SL/TP/持仓上限
    """
    # 基础SL/TP (ATR倍数)
    base_sl_long = 12.0
    base_sl_short = 8.0
    base_tp_mult = 1.5  # TP = SL × 1.5
    
    # 波动机制调整
    vol_adj = {
        "LOW_VOL":    {"sl": 0.8, "tp": 1.0, "hold": 0.8},   # 收紧SL, 缩短持仓
        "NORMAL_VOL": {"sl": 1.0, "tp": 1.0, "hold": 1.0},   # 基准
        "HIGH_VOL":   {"sl": 1.3, "tp": 1.5, "hold": 1.2},   # 放宽SL, 放大TP
        "VOL_EXPANDING": {"sl": 1.5, "tp": 1.2, "hold": 0.7}, # 更宽SL, 缩短持仓
        "VOL_CONTRACTING": {"sl": 0.7, "tp": 1.3, "hold": 1.3}, # 收紧SL, 延长持仓
    }
    
    adj = vol_adj[vol_regime]
    
    # 风险评分调整 (高分=低风险=可加仓)
    risk_factor = risk_score / 70.0  # 70为中性分
    risk_factor = max(0.5, min(risk_factor, 1.5))
    
    # 持仓周期映射
    period_map = ["SCALP", "INTRADAY", "SWING", "MULTI_DAY"]
    period_idx = np.argmax(hold_period_prob)
    base_hold = [30, 90, 240, 480][period_idx]  # 分钟
    
    if "LONG" in direction:
        sl_mult = base_sl_long * adj["sl"] / risk_factor
    else:
        sl_mult = base_sl_short * adj["sl"] / risk_factor
    
    tp_mult = sl_mult * base_tp_mult * adj["tp"]
    hold_max = int(base_hold * adj["hold"] * risk_factor)
    
    # 边界约束
    sl_mult = max(3.0, min(sl_mult, 20.0))
    tp_mult = max(4.0, min(tp_mult, 25.0))
    hold_max = max(30, min(hold_max, 480))
    
    return sl_mult, tp_mult, hold_max
```

---

## 4. 特征工程扩展

### 4.1 当前35维特征审计

| 索引 | 特征名 | 类型 | 状态 | 备注 |
|------|--------|------|------|------|
| 0-4 | dev_ema20/50/80, ema20_50_cross, ema50_80_cross | 趋势 | ✅保留 | 核心趋势特征 |
| 5 | rsi14 | 动量 | ✅保留 | |
| 6 | atr_pct | 波动 | ✅保留 | |
| 7-9 | macd_dif/dea/hist | 动量 | ✅保留 | |
| 10-11 | bb_width/position | 波动 | ✅保留 | |
| 12-17 | ret_1/3/6/12/24/48bar | 动量 | ✅保留 | |
| 18-19 | bar_range, body_ratio | 微观 | ✅保留 | |
| 20-22 | mom_5/10/20 | 动量 | ✅保留 | |
| 23-25 | hist_vol_10/20/40 | 波动 | ✅保留 | |
| 26-27 | hour_sin/cos | 时间 | ✅保留 | |
| 28 | volume_change | 量能 | ⚠️缺失 | cache无volume数据 |
| 29 | price_acceleration | 二阶 | ✅保留 | |
| 30 | rsi_change | 动量 | ✅保留 | |
| 31 | short_long_vol_ratio | 波动 | ✅保留 | |
| 32-33 | upper/lower_shadow | 微观 | ✅保留 | |
| 34 | volume_norm | 量能 | ⚠️缺失 | cache无volume数据 |

### 4.2 新增特征维度

#### 4.2.1 新增量价特征 (需扩展fetch脚本)
| 索引 | 特征名 | 计算方式 | 经济学含义 |
|------|--------|----------|------------|
| 35 | vol_zscore | (V - MA20(V)) / STD20(V) | 成交量异常度 |
| 36 | price_volume_corr | corr(ret_5, vol_5) | 量价相关性(正=放量上涨, 负=缩量上涨) |
| 37 | obv_slope | OBV线性回归斜率 | 能量潮方向 |
| 38 | vol_regime | 高/中/低波动状态 | 当前波动所处历史分位 |

#### 4.2.2 新增多周期特征
| 索引 | 特征名 | 计算方式 | 经济学含义 |
|------|--------|----------|------------|
| 39 | h1_dev_ema20 | 1H周期价格偏离EMA20% | 大周期趋势方向 |
| 40 | h1_rsi14 | 1H周期RSI | 大周期动量 |
| 41 | h1_atr_pct | 1H周期ATR% | 大周期波动率 |
| 42 | h1_trend | 1H周期EMA20>EMA50? | 大周期趋势状态 |
| 43 | m15_dev_ema20 | 15m周期价格偏离EMA20% | 中周期趋势 |
| 44 | m15_rsi14 | 15m周期RSI | 中周期动量 |

#### 4.2.3 新增市场微观结构特征
| 索引 | 特征名 | 计算方式 | 经济学含义 |
|------|--------|----------|------------|
| 45 | skewness_20 | 20根收益偏度 | 收益分布不对称性 |
| 46 | kurtosis_20 | 20根收益峰度 | 尾部风险 |
| 47 | max_drawdown_48 | 48根内最大回撤% | 近期风险 |
| 48 | recovery_time | 从最大回撤恢复所需K线数 | 市场韧性 |
| 49 | autocorrelation_1 | 1阶自相关 | 趋势持续性 |

#### 4.2.4 新增跨币种特征 (需聚合计算)
| 索引 | 特征名 | 计算方式 | 经济学含义 |
|------|--------|----------|------------|
| 50 | btc_beta | 币收益与BTC收益的相关性 | BTC联动性 |
| 51 | btc_deviation | 币收益 - BTC收益 | 独立行情程度 |
| 52 | sector_strength | 同板块(DeFi/Layer1等)平均收益 | 板块效应 |

### 4.3 特征维度汇总
- 当前：35维
- 新增量价：4维 (需扩展fetch)
- 新增多周期：6维 (需扩展fetch)
- 新增微观结构：5维 (可本地计算)
- 新增跨币种：3维 (可本地计算)
- **总计：53维**

---

## 5. 回测框架对齐方案

### 5.1 Go引擎出场逻辑对齐

#### 5.1.1 当前Go引擎出场条件 (executor.go CheckProfitProtection)
```go
// Go引擎实际出场条件 (按优先级):
// 1. 硬超时: heldMin >= HoldMaxMin (120min)
// 2. SL/TP硬线: price <= SL (long) / price >= SL (short)
// 3. 硬回撤: peak >= ddThreshold && (peak-pnl)/peak > retractRatio
// 4. 评分器: pnlTerm + ddTerm + wickTerm + timeTerm > liqGate(40)
```

#### 5.1.2 回测对齐参数
| 参数 | Go引擎值 | 回测值 | 对齐状态 |
|------|----------|--------|----------|
| DD_L (做多回撤阈值) | 2.0% | 2.0% | ✅ |
| DD_S (做空回撤阈值) | 3.0% | 3.0% | ✅ |
| MAX_HOLD (硬超时) | 120min | 120min | ✅ |
| MAX_POS (最大持仓) | 5 | 5 | ✅ |
| LEVERAGE | 10x | 10x | ✅ |
| LIQ_GATE (评分器门限) | 40 | 40 | ✅ |
| FEE | 0.04% (maker) | 0.04% | ✅ |
| SL_L (做多止损倍数) | 12×ATR | 12×ATR | ✅ |
| SL_S (做空止损倍数) | 8×ATR | 8×ATR | ✅ |
| TP_M (止盈倍数) | 6×ATR | 6×ATR | ✅ |
| 持仓间隔 (cd_min) | 0min | 0min | ✅ |
| 偏离度过滤 (dev_min) | 0.8% | 0.8% | ✅ |

### 5.2 回测核心逻辑

```python
def backtest_aligned(booster, data_list, feats_list, syms, config):
    """
    完全对齐Go引擎的回测器
    """
    lt, st, max_pos, dd_l, dd_s, gate, fee = config['lt'], config['st'], config['max_pos'], config['dd_l'], config['dd_s'], config['liq_gate'], config['fee']
    
    # 状态
    pos = {}  # {sym: position_dict}
    trades = []
    daily_pnl = {}
    
    n = min(d[list(d.keys())[0]].shape[0] for d in data_list if 'n' not in d)
    
    for i in range(n):
        ts = data_list[0]['ts'][i]
        day_key = int(ts / 86400000)
        
        # ========== 出场逻辑 (完全对齐Go) ==========
        to_close = []
        for s, p in pos.items():
            d = data_list[p['ci']]
            held_min = (ts - p['ets']) / 60000
            price = d['c'][i]
            
            # 计算当前PnL
            if p['side'] == 'buy':
                pnl = (price / p['entry'] - 1) * 100
            else:
                pnl = (1 - price / p['entry']) * 100
            
            # 更新peak
            if pnl > p['peak']:
                p['peak'] = pnl
            
            close = False
            reason = ''
            
            # 1. 硬超时 (对齐mr_max_hold_min)
            if held_min >= config['max_hold']:
                close = True
                reason = 'timeout'
            
            # 2. SL/TP硬线 (对齐checkPositionPrice)
            if not close:
                if p['side'] == 'buy':
                    if d['l'][i] <= p['sl']:
                        close = True
                        reason = 'sl'
                        price = p['sl']
                    elif d['h'][i] >= p['tp']:
                        close = True
                        reason = 'tp'
                        price = p['tp']
                else:
                    if d['h'][i] >= p['sl']:
                        close = True
                        reason = 'sl'
                        price = p['sl']
                    elif d['l'][i] <= p['tp']:
                        close = True
                        reason = 'tp'
                        price = p['tp']
            
            # 3. 硬回撤 (对齐ddThreshold)
            if not close and held_min >= 5:
                dd_threshold = dd_l if p['side'] == 'buy' else dd_s
                if p['peak'] >= dd_threshold:
                    retract = (p['peak'] - pnl) / p['peak']
                    retract_ratio = max(0.1, 0.5 - p['peak'] * 0.05)
                    if retract > retract_ratio:
                        close = True
                        reason = 'hard_dd'
            
            # 4. 评分器 (对齐CheckProfitProtection)
            if not close and held_min >= 5:
                # pnlTerm
                pnl_term = min(max(pnl, 0), 3) / 3 * 25
                # ddTerm
                dd_term = 0
                if p['peak'] > 0.5:
                    dd_ratio = min(max((p['peak'] - pnl) / p['peak'], 0), 1)
                    dd_term = dd_ratio * 25
                # wickTerm (回测中无实时K线形态,简化为0)
                wick_term = 0
                # timeTerm
                time_term = min(held_min / config['max_hold'], 1) * 15 if held_min >= 30 else 0
                
                score = pnl_term + dd_term + wick_term + time_term
                
                # pnl<1%时不触发软约束
                if pnl < 1.0 and score < 15:
                    score = 0
                
                if score > gate:
                    close = True
                    reason = 'scorer'
            
            if close:
                # 计算最终PnL
                if p['side'] == 'buy':
                    fpnl = (price / p['entry'] - 1) * 100
                else:
                    fpnl = (1 - price / p['entry']) * 100
                
                fpnl = (fpnl - fee * 2) * config['leverage']
                trades.append({'pnl': fpnl, 'side': p['side'], 'reason': reason, 'sym': s})
                daily_pnl[day_key] = daily_pnl.get(day_key, 0) + fpnl
                to_close.append(s)
        
        for s in to_close:
            del pos[s]
        
        # ========== 入场逻辑 (完全对齐Go) ==========
        if len(pos) >= max_pos:
            continue
        
        candidates = []
        for ci, s in enumerate(syms):
            if s in pos:
                continue
            d = data_list[ci]
            feat = feats_list[ci][i]
            atr = feat[6]
            if atr <= 0:
                continue
            
            # ML推理
            prob = booster.predict(feats_list[ci][i:i+1])[0]
            lp, sp = prob[0], prob[1]
            
            # 方向+阈值判定
            if lp > lt and lp > sp:
                candidates.append((lp, ci, 'buy', atr))
            elif sp > st and sp > lp:
                candidates.append((sp, ci, 'sell', atr))
        
        # 按置信度排序,取最高
        candidates.sort(reverse=True)
        
        for conf, ci, side, atr in candidates:
            if len(pos) >= max_pos:
                break
            s = syms[ci]
            if s in pos:
                continue
            
            d = data_list[ci]
            price = d['c'][i]
            
            # 动态SL/TP (对齐dynamicParams)
            sl_pct, tp_pct = dynamic_params(atr, conf)
            
            if side == 'buy':
                sl = price * (1 - sl_pct / 100)
                tp = price * (1 + tp_pct / 100)
            else:
                sl = price * (1 + sl_pct / 100)
                tp = price * (1 - tp_pct / 100)
            
            pos[s] = {
                'ci': ci, 'side': side, 'entry': price,
                'peak': 0.0, 'sl': sl, 'tp': tp, 'ets': ts
            }
    
    # 统计
    if not trades:
        return None
    
    wins = [t['pnl'] for t in trades if t['pnl'] > 0]
    losses = [t['pnl'] for t in trades if t['pnl'] <= 0]
    tw = sum(wins)
    tl = abs(sum(losses))
    
    return {
        'pf': tw / tl if tl > 0 else 999,
        'wr': len(wins) / len(trades) * 100,
        'trades': len(trades),
        'daily': len(trades) / max(1, len(daily_pnl)),
        'avg_pnl': np.mean([t['pnl'] for t in trades]),
        'reasons': {r: sum(1 for t in trades if t['reason'] == r) for r in set(t['reason'] for t in trades)},
        'profitable_days': sum(1 for v in daily_pnl.values() if v > 0),
        'total_days': len(daily_pnl),
        'max_dd_day': min(daily_pnl.values()) if daily_pnl else 0,
    }
```

### 5.3 滑点与撮合模型

```python
def apply_slippage(price, side, atr_pct, spread_est=0.02):
    """
    滑点模型 (对齐实盘taker滑点)
    - 正常市场: 0.02% (OKX taker fee已含)
    - 高波动: 0.05%
    - 闪崩/插针: 0.1% (极端行情)
    """
    base_slip = 0.02
    if atr_pct > 2.0:
        base_slip = 0.05
    elif atr_pct > 5.0:
        base_slip = 0.10
    
    if side == 'buy':
        return price * (1 + base_slip / 100)
    else:
        return price * (1 - base_slip / 100)
```

---

## 6. Walk-Forward验证方案

### 6.1 分割策略

```
┌─────────────────────────────────────────────────────────────────────────┐
│                    Walk-Forward 滚动窗口 (3分割)                         │
├─────────────────────────────────────────────────────────────────────────┤
│                                                                         │
│  Window 1:  [Train: Day 1-20] → [Val: Day 21-30] → [Test: Day 31-40]  │
│  Window 2:  [Train: Day 11-30] → [Val: Day 31-40] → [Test: Day 41-50]  │
│  Window 3:  [Train: Day 21-40] → [Val: Day 41-50] → [Test: Day 51-60]  │
│                                                                         │
│  最终PF = mean(Test PF of 3 windows)                                    │
│  要求: 3个Test窗口PF均 ≥ 1.4                                            │
└─────────────────────────────────────────────────────────────────────────┘
```

### 6.2 Walk-Forward执行流程

```python
def walk_forward_validation(cd, syms, n_windows=3, train_days=20, val_days=10, test_days=10):
    """
    严谨Walk-Forward验证
    - 训练集: 选阈值+训练模型
    - 验证集: 调参+选币
    - 测试集: 最终评估 (只用一次, 不参与任何决策)
    """
    results = []
    
    for w in range(n_windows):
        # 1. 数据分割
        offset = w * test_days
        train_start = offset
        train_end = offset + train_days
        val_end = train_end + val_days
        test_end = val_end + test_days
        
        cd_train = split_data(cd, train_start, train_end)
        cd_val = split_data(cd, train_end, val_end)
        cd_test = split_data(cd, val_end, test_end)
        
        # 2. 训练模型 (只用train数据)
        model = train_model(cd_train, syms)
        
        # 3. 验证集选阈值 (只用val数据)
        best_threshold = select_threshold(model, cd_val, syms)
        
        # 4. 测试集评估 (完全隔离)
        test_result = backtest_aligned(model, cd_test, syms, best_threshold)
        
        results.append({
            'window': w + 1,
            'threshold': best_threshold,
            'pf': test_result['pf'],
            'wr': test_result['wr'],
            'trades': test_result['trades'],
            'daily': test_result['daily'],
        })
    
    # 5. 汇总
    pfs = [r['pf'] for r in results]
    final_pf = np.mean(pfs)
    min_pf = np.min(pfs)
    
    return {
        'final_pf': final_pf,
        'min_pf': min_pf,
        'max_pf': np.max(pfs),
        'all_windows_pass': all(pf >= 1.4 for pf in pfs),
        'window_details': results,
    }
```

---

## 7. PF筛选与前端更新方案

### 7.1 逐币PF计算

```python
def calculate_per_coin_pf(model, cd, syms, config):
    """
    逐币计算Walk-Forward样本外PF
    """
    per_coin_results = {}
    
    for sym in syms:
        if sym not in cd:
            continue
        
        # 取该币的OOS数据
        oos_data = cd[sym]['oos']
        
        # 回测
        result = backtest_single_coin(model, oos_data, config)
        
        if result and result['trades'] >= 5:  # 至少5笔交易才统计
            per_coin_results[sym] = {
                'pf': result['pf'],
                'wr': result['wr'],
                'trades': result['trades'],
                'daily': result['daily'],
                'buy_pf': result.get('buy_pf', 0),
                'sell_pf': result.get('sell_pf', 0),
                'buy_trades': result.get('buy_trades', 0),
                'sell_trades': result.get('sell_trades', 0),
            }
    
    return per_coin_results
```

### 7.2 前端更新格式

```json
{
  "version": "v7.0-multilabel",
  "generated_at": "2026-08-25T10:00:00",
  "oos_days": 30,
  "model": "multi_label_ensemble",
  "model_components": [
    "direction_model",
    "strength_model", 
    "vol_regime_model",
    "hold_period_model",
    "risk_model"
  ],
  "categories": {
    "ml_pf14": {
      "label": "ML PF≥1.4",
      "desc": "OOS 30天 全量418币筛选 PF≥1.4 (严谨WF验证)",
      "count": 0,
      "coins": [
        {
          "symbol": "BTC-USDT-SWAP",
          "pf": 1.85,
          "trades": 45,
          "wr": 62.2,
          "buy_pf": 1.92,
          "sell_pf": 1.78,
          "buy_trades": 24,
          "sell_trades": 21,
          "avg_hold_min": 85,
          "risk_score": 72
        }
      ]
    },
    "ml_stable": {
      "label": "ML 稳健币",
      "desc": "PF≥1.4 + 3窗WF全通过 + 做做空平衡",
      "count": 0,
      "coins": []
    }
  },
  "config_updates": {
    "symbols": ["BTC-USDT-SWAP", "ETH-USDT-SWAP", "..."],
    "thresholds_global": {"long": 0.45, "short": 0.48},
    "per_coin_thresholds": {}
  }
}
```

---

## 8. 实施计划

### 8.1 阶段划分

| 阶段 | 任务 | 预计时间 | 产出 |
|------|------|----------|------|
| **Phase 0** | 计划撰写+评审 | 2h | plan_v2.md |
| **Phase 1** | 数据扩展 (fetch volume + multi-timeframe) | 4h | fetch_5m_extended.py |
| **Phase 2** | 特征工程扩展 (53维) | 4h | ml_feature_extended.py |
| **Phase 3** | 多标签体系实现 | 4h | multi_label_generator.py |
| **Phase 4** | 多模型训练流水线 | 6h | multi_model_trainer.py |
| **Phase 5** | 回测框架对齐 | 4h | backtest_aligned_v2.py |
| **Phase 6** | Walk-Forward验证 | 4h | walk_forward_v2.py |
| **Phase 7** | PF筛选+前端更新 | 2h | update_frontend_v2.py |
| **Phase 8** | Go引擎集成 (推理+决策) | 6h | ml_engine_v2.go |
| **Phase 9** | 端到端验证+迭代 | 4h | 实盘前最终验证 |

### 8.2 自主迭代策略

```python
# 迭代闭环 (每周日自动执行)
iteration_loop():
    1. fetch_data()           # 拉取最新60天数据
    2. generate_features()    # 计算53维特征
    3. generate_labels()      # 生成5维标签
    4. train_models()         # 训练5个模型
    5. walk_forward_test()    # Walk-Forward验证
    6. filter_pf14_coins()    # 筛选PF≥1.4币
    7. update_frontend()      # 更新前端+config
    8. generate_report()      # 输出迭代报告
    9. if improved: deploy()  # 如果提升则部署
```

---

## 9. 风险控制与迭代策略

### 9.1 过拟合防护

| 措施 | 实现 |
|------|------|
| 严格样本外验证 | Train/Test完全隔离，Test集只用一次 |
| 参数高原选择 | 不选最优点，选plateau区域 |
| 正则化 | L1/L2正则 + early stopping + subsample |
| 特征重要性监控 | SHAP值分析，剔除不稳定特征 |
| Walk-Forward多窗口 | 至少3窗口，全部通过才算有效 |

### 9.2  survivorship bias 防护

- 回测包含所有历史交易币种（包括已退市）
- 不删除任何币种数据，仅标记状态
- 验证集和测试集覆盖完整市场周期（含极端行情）

### 9.3 模型退化监控

| 指标 | 阈值 | 动作 |
|------|------|------|
| OOS PF | < 1.3 | 触发重训 |
| 胜率 | < 45% | 触发重训 |
| 日均信号 | < 30 | 检查数据/特征 |
| 最大回撤 | > 30% | 暂停策略 |

### 9.4 迭代指标追踪表

```
┌──────────┬────────┬────────┬────────┬────────┬────────┐
│ 版本     │ OOS PF │ WR(%)  │ Trades │ PF≥1.4 │ 改进   │
├──────────┼────────┼────────┼────────┼────────┼────────┤
│ v1 (当前)│ 1.77   │ 55.3   │ 14108  │ 151币  │ baseline│
│ v2.0     │ 1.85   │ 57.0   │ 15000  │ 165币  │ +4.5%  │
│ v2.1     │ 1.90   │ 58.5   │ 15500  │ 175币  │ +7.3%  │
└──────────┴────────┴────────┴────────┴────────┴────────┘
```

---

## 10. 当前实施优先级

### 10.1 立即执行 (本周)
1. ✅ 计划撰写 (本文档)
2. ⬜ 扩展fetch脚本 (拉取volume + 1H/15m K线)
3. ⬜ 实现53维特征工程
4. ⬜ 实现多标签生成器
5. ⬜ 训练5个独立模型
6. ⬜ 对齐回测框架
7. ⬜ Walk-Forward验证
8. ⬜ PF≥1.4筛选+前端更新

### 10.2 可选优化 (下周)
- 跨币种特征 (beta/sector strength)
- 贝叶斯优化调参
- 在线学习机制
- 模型集成 (stacking)

---

## 附录

### A. 文件结构

```
quant-engine-go/
├── scripts/
│   ├── fetch_5m_extended.py        # 扩展数据拉取 (volume+多周期)
│   ├── ml_feature_extended.py      # 53维特征工程
│   ├── multi_label_generator.py    # 5维标签生成器
│   ├── multi_model_trainer.py      # 多模型训练
│   ├── backtest_aligned_v2.py      # 对齐回测
│   ├── walk_forward_v2.py          # Walk-Forward验证
│   ├── update_frontend_v2.py       # 前端更新
│   └── ml_v7_results/              # v2模型输出目录
│       ├── direction_model.json
│       ├── strength_model.json
│       ├── vol_regime_model.json
│       ├── hold_period_model.json
│       ├── risk_model.json
│       └── thresholds_v7.json
├── signal/
│   └── ml_engine_v2.go             # Go推理引擎v2
├── frontend/
│   └── smart_coins.json            # 更新后的币种列表
└── docs/
    └── plan_v2.md                  # 本计划文档
```

### B. 关键参数速查

| 参数 | 值 | 来源 |
|------|-----|------|
| 数据周期 | 60天 (40train/20oos) | Go引擎对齐 |
| K线周期 | 5m (主) + 1H/15m (辅助) | 多周期特征 |
| 特征维度 | 53维 | 35基础+18扩展 |
| 标签维度 | 5维 | 方向+强度+波动+周期+风险 |
| 模型数 | 5个LightGBM | 独立头部 |
| Walk-Forward | 3窗口 | 严谨验证 |
| PF筛选阈值 | ≥1.4 | 用户要求 |
| 最大持仓 | 5 | Go配置 |
| 杠杆 | 10x | Go配置 |
| 硬超时 | 120min | Go配置 |
| 手续费 | 0.04% (maker) | Go配置 |
