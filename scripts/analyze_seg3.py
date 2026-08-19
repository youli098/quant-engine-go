import csv
from datetime import datetime

trades = []
with open('scripts/bt_archive/backtest_20260817_055946.csv') as f:
    for row in csv.DictReader(f):
        trades.append({
            'dir': row['Direction'],
            'pnl': float(row['PnLPct']),
            'ts': int(row['EntryTs']),
            'sym': row['Symbol'],
            'reason': row['Reason'],
            'sl': float(row['SLPct']),
            'tp': float(row['TPPct']),
        })

trades.sort(key=lambda x: x['ts'])
n = len(trades)
seg_size = n // 3

# 三段的时间范围
seg1 = trades[:seg_size]
seg2 = trades[seg_size:2*seg_size]
seg3 = trades[2*seg_size:]

print(f'总数据: {n} 笔')
print(f'')
print(f'第1段: {len(seg1)} 笔 | {datetime.fromtimestamp(seg1[0]["ts"]/1000)} → {datetime.fromtimestamp(seg1[-1]["ts"]/1000)}')
print(f'第2段: {len(seg2)} 笔 | {datetime.fromtimestamp(seg2[0]["ts"]/1000)} → {datetime.fromtimestamp(seg2[-1]["ts"]/1000)}')
print(f'第3段: {len(seg3)} 笔 | {datetime.fromtimestamp(seg3[0]["ts"]/1000)} → {datetime.fromtimestamp(seg3[-1]["ts"]/1000)}')

# 第3段按天聚合笔数
from collections import defaultdict
daily = defaultdict(int)
for t in seg3:
    day = datetime.fromtimestamp(t['ts']/1000).strftime('%m-%d')
    daily[day] += 1

print(f'')
print(f'=== 第3段按天分布 ===')
for day in sorted(daily.keys()):
    print(f'  {day}: {daily[day]} 笔')
