import csv
from datetime import datetime
from collections import defaultdict

trades = []
with open('scripts/bt_archive/backtest_20260817_055946.csv') as f:
    for row in csv.DictReader(f):
        trades.append({
            'dir': row['Direction'],
            'pnl': float(row['PnLPct']),
            'ts': int(row['EntryTs']),
            'sym': row['Symbol'],
        })

trades.sort(key=lambda x: x['ts'])

# 按天统计
daily = defaultdict(lambda: {'n': 0, 'longs': 0, 'shorts': 0, 'pnl': 0.0, 'long_pnl': 0.0, 'short_pnl': 0.0})
for t in trades:
    day = datetime.fromtimestamp(t['ts']/1000).strftime('%Y-%m-%d')
    daily[day]['n'] += 1
    daily[day]['pnl'] += t['pnl']
    if t['dir'] == 'buy':
        daily[day]['longs'] += 1
        daily[day]['long_pnl'] += t['pnl']
    else:
        daily[day]['shorts'] += 1
        daily[day]['short_pnl'] += t['pnl']

print(f'=== 全量 60 天 按天盈亏 ===')
bad_days = []
for day in sorted(daily.keys()):
    d = daily[day]
    if d['pnl'] < -5:
        bad_days.append((day, d))
        print(f'  {day}: {d["n"]:3d}笔 总{d["pnl"]:+.1f}% | 多{d["longs"]:3d}笔{d["long_pnl"]:+.1f}% 空{d["shorts"]:3d}笔{d["short_pnl"]:+.1f}% ❌')
    elif d['pnl'] < 0:
        print(f'  {day}: {d["n"]:3d}笔 总{d["pnl"]:+.1f}% | 多{d["longs"]:3d}笔{d["long_pnl"]:+.1f}% 空{d["shorts"]:3d}笔{d["short_pnl"]:+.1f}%')

print(f'')
print(f'=== 总结 ===')
print(f'总天数: {len(daily)}')
print(f'亏 >5% 的天数: {len(bad_days)}')
print(f'总亏 >5% 的合计: {sum(d["pnl"] for _, d in bad_days):+.1f}%')

# 看看其他段有没有类似 07-28 的
print(f'')
print(f'=== 各段 "亏 >10% 天数" ===')
n = len(trades)
seg_size = n // 3
for seg_idx, seg_name in enumerate(['第1段', '第2段', '第3段']):
    seg = trades[seg_idx*seg_size:(seg_idx+1)*seg_size]
    seg_days = defaultdict(float)
    for t in seg:
        day = datetime.fromtimestamp(t['ts']/1000).strftime('%m-%d')
        seg_days[day] += t['pnl']
    bad = [(d, p) for d, p in seg_days.items() if p < -10]
    print(f'{seg_name}: {len(bad)} 天亏>10%')
    for d, p in sorted(bad, key=lambda x: x[1]):
        print(f'  {d}: {p:+.1f}%')
