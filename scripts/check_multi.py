import csv
from datetime import datetime

trades = []
with open('scripts/bt_archive/backtest_20260817_055946.csv') as f:
    for row in csv.DictReader(f):
        trades.append({'dir': row['Direction'], 'pnl': float(row['PnLPct']), 'ts': int(row['EntryTs']), 'sym': row['Symbol']})

# 看 Strategy 列分布
from collections import Counter
strategies = Counter()
for t in trades:
    s = t.get('Strategy', '')
    strategies[s] += 1

print("Strategy 分布:")
for s, n in strategies.most_common():
    print(f"  '{s}': {n}")
