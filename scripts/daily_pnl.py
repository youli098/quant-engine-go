import csv
from datetime import datetime
from collections import defaultdict

trades = []
with open('scripts/bt_archive/multi_with_bear.csv') as f:
    for row in csv.DictReader(f):
        trades.append({
            'dir': row['Direction'],
            'pnl': float(row['PnLPct']),
            'ts': int(row['EntryTs']),
            'sym': row['Symbol'],
            'reason': row['Reason'],
            'regime': row.get('Regime', ''),
        })

trades.sort(key=lambda x: x['ts'])

# 按天统计
daily = defaultdict(lambda: {'n': 0, 'long_n': 0, 'short_n': 0, 'pnl': 0.0, 'long_pnl': 0.0, 'short_pnl': 0.0})
for t in trades:
    day = datetime.fromtimestamp(t['ts']/1000).strftime('%Y-%m-%d')
    daily[day]['n'] += 1
    daily[day]['pnl'] += t['pnl']
    if t['dir'] == 'buy':
        daily[day]['long_n'] += 1
        daily[day]['long_pnl'] += t['pnl']
    else:
        daily[day]['short_n'] += 1
        daily[day]['short_pnl'] += t['pnl']

print(f"=== MULTI 每天盈利（1307笔, 含bear） ===")
print(f"{'日期':12s} {'笔数':>4s} {'总盈亏':>8s} {'多笔':>4s} {'多盈亏':>8s} {'空笔':>4s} {'空盈亏':>8s}")
print("-" * 60)

win_days = 0
loss_days = 0
total_pnl = 0.0

for day in sorted(daily.keys()):
    d = daily[day]
    total_pnl += d['pnl']
    if d['pnl'] >= 0:
        win_days += 1
    else:
        loss_days += 1
    marker = " ✅" if d['pnl'] >= 0 else " ❌"
    print(f"{day:12s} {d['n']:4d} {d['pnl']:+7.1f}% {d['long_n']:4d} {d['long_pnl']:+7.1f}% {d['short_n']:4d} {d['short_pnl']:+7.1f}%{marker}")

print("-" * 60)
print(f"总天数: {len(daily)}, 赚: {win_days}天, 亏: {loss_days}天")
print(f"总盈亏: {total_pnl:+.1f}%")
print(f"日均: {total_pnl/len(daily):+.2f}%")

# 最大连续亏损
print(f"\n=== 最大连续亏损 ===")
max_loss_streak = 0
cur_loss_streak = 0
max_loss_pnl = 0.0
cur_loss_pnl = 0.0
for day in sorted(daily.keys()):
    d = daily[day]
    if d['pnl'] < 0:
        cur_loss_streak += 1
        cur_loss_pnl += d['pnl']
        if cur_loss_streak > max_loss_streak:
            max_loss_streak = cur_loss_streak
            max_loss_pnl = cur_loss_pnl
    else:
        cur_loss_streak = 0
        cur_loss_pnl = 0.0
print(f"最大连亏: {max_loss_streak}天, 共 {max_loss_pnl:.1f}%")

# 最大单日亏损
worst_day = min(daily.items(), key=lambda x: x[1]['pnl'])
print(f"最大单日亏: {worst_day[0]} {worst_day[1]['pnl']:+.1f}% ({worst_day[1]['n']}笔)")
