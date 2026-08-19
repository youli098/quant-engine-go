import csv
from datetime import datetime, timedelta
from collections import defaultdict

trades = []
with open('scripts/bt_archive/multi_with_bear.csv') as f:
    for row in csv.DictReader(f):
        trades.append({
            'dir': row['Direction'],
            'pnl': float(row['PnLPct']),
            'ts': int(row['EntryTs']),
            'sym': row['Symbol'],
        })

trades.sort(key=lambda x: x['ts'])

# 看信号密度：每小时内开了多少仓
print("=== 信号密度分析（MULTI 含 bear, 1307笔）===")

# 按小时聚合
hourly = defaultdict(int)
for t in trades:
    dt = datetime.fromtimestamp(t['ts']/1000)
    hour_key = dt.strftime('%m-%d %H:00')
    hourly[hour_key] += 1

# 找信号最密集的 1 小时
max_hour = max(hourly.items(), key=lambda x: x[1])
print(f"最密集 1 小时: {max_hour[0]} = {max_hour[1]} 笔")

# 看连续开仓的时间间隔
print(f"\n=== 连续开仓时间间隔 ===")
intervals = []
for i in range(1, len(trades)):
    dt1 = datetime.fromtimestamp(trades[i-1]['ts']/1000)
    dt2 = datetime.fromtimestamp(trades[i]['ts']/1000)
    interval = (dt2 - dt1).total_seconds() / 60.0
    intervals.append(interval)

intervals.sort()
print(f"最小间隔: {intervals[0]:.1f} 分钟")
print(f"25% 分位: {intervals[len(intervals)//4]:.1f} 分钟")
print(f"中位数: {intervals[len(intervals)//2]:.1f} 分钟")
print(f"75% 分位: {intervals[3*len(intervals)//4]:.1f} 分钟")
print(f"最大间隔: {intervals[-1]:.1f} 分钟")

# 间隔 < 5 分钟的占比
short_intervals = [x for x in intervals if x < 5]
print(f"\n间隔 < 5 分钟: {len(short_intervals)} 次 ({len(short_intervals)/len(intervals)*100:.1f}%)")

# 间隔 < 1 分钟的占比
very_short = [x for x in intervals if x < 1]
print(f"间隔 < 1 分钟: {len(very_short)} 次 ({len(very_short)/len(intervals)*100:.1f}%)")

# 看每天的开仓数
daily = defaultdict(int)
for t in trades:
    day = datetime.fromtimestamp(t['ts']/1000).strftime('%m-%d')
    daily[day] += 1

print(f"\n=== 每天开仓数 ===")
for day in sorted(daily.keys()):
    print(f"  {day}: {daily[day]} 笔")

print(f"\n日均: {sum(daily.values())/len(daily):.0f} 笔/天")
