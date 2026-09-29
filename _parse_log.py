import re
from datetime import datetime

log_path = r'C:\Users\A\Desktop\text\quant-engine-go-v2-refactor\engine.log'
with open(log_path, 'r', encoding='utf-8', errors='replace') as f:
    lines = f.readlines()

print(f'总行数: {len(lines)}')

# 1. WS 冻结事件
freeze_events = []
for i, line in enumerate(lines):
    if '假活' in line or '冻结' in line or '强制重连' in line:
        freeze_events.append((i, line.strip()[:120]))
print(f'\n=== WS 冻结事件 ({len(freeze_events)} 条) ===')
for i, l in freeze_events[-30:]:
    print(f'  {l}')

# 2. 开仓信号
opens = []
for i, line in enumerate(lines):
    if '[信号]' in line and ('sell' in line or 'buy' in line):
        opens.append((i, line.strip()[:150]))
print(f'\n=== 开仓信号 ({len(opens)} 条) ===')
for i, l in opens[-30:]:
    print(f'  {l}')

# 3. 开仓失败/拦截
rejects = []
for i, line in enumerate(lines):
    if any(k in line for k in ['开仓失败', '黑名单', '冷却', '拒绝', '偏离', '点差', '盘口', 'ATR拦截', 'BLOCK']):
        rejects.append((i, line.strip()[:150]))
print(f'\n=== 拦截/失败 ({len(rejects)} 条) ===')
for i, l in rejects[-30:]:
    print(f'  {l}')

# 4. 扫描摘要 (看信号量变化)
summaries = []
for i, line in enumerate(lines):
    if '扫描摘要' in line or '推理' in line and '出信号' in line:
        summaries.append((i, line.strip()[:200]))
print(f'\n=== 扫描摘要 ({len(summaries)} 条, 最近10条) ===')
for i, l in summaries[-10:]:
    print(f'  {l}')

# 5. 平仓记录
closes = []
for i, line in enumerate(lines):
    if '平仓' in line and ('盈亏' in line or '入=' in line):
        closes.append((i, line.strip()[:180]))
print(f'\n=== 平仓记录 ({len(closes)} 条) ===')
for i, l in closes[-20:]:
    print(f'  {l}')

# 6. 价格陈旧检查
stale = []
for i, line in enumerate(lines):
    if 'priceStale' in line or '价格陈旧' in line or 'stale' in line.lower():
        stale.append((i, line.strip()[:150]))
print(f'\n=== 价格陈旧 ({len(stale)} 条) ===')
for i, l in stale[-20:]:
    print(f'  {l}')
