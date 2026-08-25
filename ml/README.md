# 模型推理引擎 (Go)
# 加载Python导出的model_ml.json, 实现毫秒级实时预测
# 架构: 特征提取 -> LightGBM树推理 -> Platt校准 -> 概率输出

## 文件结构
```
ml/
  inference.go      # 核心推理引擎
  features.go       # 特征计算 (对齐Python)
  platt.go          # Platt校准
  inference_test.go # 测试
```

## 核心设计

### 1. 模型格式 (model_ml.json)
```json
{
  "buy_model": {
    "feature_names": ["dev_ema20", "rsi14", ...],
    "trees": [LightGBM树结构],
    "platt_A": 1.234,
    "platt_B": -0.567,
    "threshold": 0.50,
    "tree_count": 300
  },
  "sell_model": { ... }
}
```

### 2. 推理流程
```
实时K线 -> features.go计算特征 -> inference.go遍历树 -> Platt校准 -> 买概率/卖概率
```

### 3. 性能目标
- 单次推理 < 1μs (1000ns)
- 418币全扫描 < 10ms
- 内存 < 100MB

### 4. 特征对齐
Go特征计算必须与Python完全一致:
- EMA: 相同初始化方式
- RSI: 相同平滑方式
- ATR: 相同TR计算
- MACD: 相同EMA周期

### 5. 树推理
LightGBM树结构:
```
tree = {
  "split_feature": 5,
  "split_gain": 0.123,
  "threshold": 0.456,
  "decision_type": "<=",
  "left_child": {...},
  "right_child": {...},
  "value": 0.789  // 叶子节点
}
```

推理: 从根节点开始, 根据特征值走左/右子树, 直到叶子节点。

### 6. Platt校准
```
prob = 1 / (1 + exp(A * raw_score + B))
```

### 7. 信号生成
```
if buy_prob > threshold && buy_prob > sell_prob:
    signal = BUY
elif sell_prob > threshold && sell_prob > buy_prob:
    signal = SELL
else:
    signal = NONE
```

### 8. 集成到现有引擎
- 替换/补充现有MR引擎
- 与现有风控、仓位管理、OCO兼容
- 可通过配置开关: use_ml=true/false

### 9. 模型更新
- 每周一3点定时训练 (cronjob)
- 新模型热加载 (不重启引擎)
- 版本管理: model_ml.json + model_ml.json.bak

### 10. 监控
- 推理延迟 histogram
- 预测概率分布
- 特征重要性 (从模型读取)
- 每日训练报告
