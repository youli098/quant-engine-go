# P0 周训练流水线

## 流程

### ① 拉数据
```bash
cd C:\Users\A\Desktop\text\quant-engine-go\scripts && python fetch_5m_big.py
```
验证: `C:\Users\A\Desktop\text\quant-engine-go\scripts\.cache_5m_60d.json` 大小 > 100MB

### ② 训练P0
```bash
cd C:\Users\A\Desktop\text\quant-engine-go\ml_optimizations\p0_adaptive_labels && python ml_p0_train.py
```
输出: `model_p0.txt`, `model_p0.json`, `thresholds_p0.json`, `symbols_p0_full.json`
验证: `results_p0.json` 中 `oos_pf > 1.4`

### ③ 部署到生产
```bash
cd C:\Users\A\Desktop\text\quant-engine-go
cp ml_optimizations/p0_adaptive_labels/model_p0.txt scripts/ml_v6_results/model_v6.txt
cp ml_optimizations/p0_adaptive_labels/thresholds_p0.json scripts/ml_v6_results/thresholds_go.json
cp ml_optimizations/p0_adaptive_labels/symbols_p0_full.json scripts/ml_v6_results/symbols_v6_full.json
python -c "import json; d=json.load(open('scripts/ml_v6_results/symbols_v6_full.json')); json.dump({'pf14':sorted(d['pf14'].keys())}, open('scripts/ml_v6_results/symbols_v6.json','w'), indent=2)"
python -c "
import json
with open('scripts/ml_v6_results/symbols_v6_full.json','r') as f:
    full = json.load(f)
coins = []
for sym, info in sorted(full['pf14'].items(), key=lambda x: -x[1].get('pf',0)):
    coins.append({'symbol':sym,'pf':info.get('pf',0.0),'trades':info.get('t',0),'wr':info.get('wr',0.0),'buy_pf':0.0,'buy_t':0,'sell_pf':0.0,'sell_t':0})
with open('frontend/smart_coins.json','r') as f:
    smart = json.load(f)
smart['categories']['ml_pf14'] = {'label':'ML PF≥1.4 (P0自适应horizon, MIN_TRADES=10)','desc':f'P0模型 OOS PF>=1.4 共{len(coins)}币','count':len(coins),'coins':coins}
smart['version'] = 'p0-adaptive-horizon'
smart['model'] = 'model_p0.txt'
with open('frontend/smart_coins.json','w') as f:
    json.dump(smart, f, ensure_ascii=False, indent=2)
print(f'frontend/smart_coins.json updated: {len(coins)} coins')
"
```

### ④ 编译
```bash
cd C:\Users\A\Desktop\text\quant-engine-go
go build -o quant-engine-go.exe .
```
验证: `quant-engine-go.exe` 存在

### ⑤ 全链路回归
- 文件完整性: `scripts/ml_v6_results/model_v6.txt`, `scripts/ml_v6_results/thresholds_go.json`, `scripts/ml_v6_results/symbols_v6.json`, `frontend/smart_coins.json`
- JSON格式: 所有json文件可解析
- symbols一致性: `symbols_v6.json` 的币在 `thresholds.per_coin` 和 `symbols_v6_full.json` 中
- `smart_coins.json`: `ml_pf14.count == len(coins)`
- `model_v6.json`: `feature_count=35`, `num_class=3`

### ⑥ Git提交+打tag+push
```bash
cd C:\Users\A\Desktop\text\quant-engine-go
git add frontend/smart_coins.json scripts/ml_v6_results/symbols_v6.json scripts/ml_v6_results/symbols_v6_full.json scripts/ml_v6_results/thresholds_go.json ml_optimizations/p0_adaptive_labels/ml_p0_train.py
git commit -m "cron: P0 weekly retrain"
git tag -a v1.53.x -m "P0 weekly retrain"

# push前检查大文件
python -c "
import subprocess, sys
result = subprocess.run(['git','diff','--cached','--numstat'], capture_output=True, text=True)
lines = result.stdout.strip().split('\n')
big = []
for line in lines:
    parts = line.split('\t')
    if len(parts) >= 3 and parts[2]:
        size = int(parts[0]) + int(parts[1])
        if size > 5000000:
            big.append(f'{size/1024/1024:.1f}MB {parts[2]}')
if big:
    print('ERROR: 存在大文件，禁止push:')
    for b in big:
        print(f'  - {b}')
    sys.exit(1)
else:
    print('OK: 没有大文件，可以push')
"
# 检查通过才push
git push origin main --tags
```

## 硬约束
- 训练脚本必须是 `ml_p0_train.py`（P0自适应horizon标签）
- 不得使用 `ml_train_v6.py`（旧脚本）
- 任何步骤失败则终止，保留旧模型不部署
- **不重启引擎**，用户自行重启
- push前必须检查大文件（>5MB），存在则跳过push
