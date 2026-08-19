import csv
from datetime import datetime
from collections import Counter

# 看 MULTI 输出的 regState 分布，临时加日志太麻烦，直接看独立 T1 回测
# 由于回测器没打 regState 到 CSV，我直接用 Python 估算：看 MR 信号的 PnL 分布
# 如果 MR 在 bear 市还开多，说明 regState 分布不均匀

trades = []
with open('scripts/bt_archive/backtest_20260817_055946.csv') as f:
    for row in csv.DictReader(f):
        trades.append({
            'dir': row['Direction'],
            'pnl': float(row['PnLPct']),
            'ts': int(row['EntryTs']),
            'sym': row['Symbol'],
            'reason': row['Reason'],
        })

trades.sort(key=lambda x: x['ts'])

# 看连亏最严重的第3段
n = len(trades)
seg3 = trades[2*(n//3):]

# 按时间窗口看多空分布（看是否多单集中在下跌段）
print(f"第3段 {len(seg3)} 笔")

# 看每 10 笔的累计盈亏
for i in range(0, len(seg3), 10):
    batch = seg3[i:i+10]
    longs = [t for t in batch if t['dir'] == 'buy']
    shorts = [t for t in batch if t['dir'] == 'sell']
    pnl = sum(t['pnl'] for t in batch)
    print(f"  [{i:3d}-{i+10:3d}] 多{len(longs):2d} 空{len(shorts):2d} 总{pnl:+.1f}%")

# 统计亏损>5%的那几天的多亏 vs 空亏
print()
print("=== 亏损日的多空贡献 ===")
daily = {}
for t in trades:
    day = datetime.fromtimestamp(t['ts']/1000).strftime('%m-%d')
    if day not in daily:
        daily[day] = {'long_pnl': 0, 'short_pnl': 0, 'long_n': 0, 'short_n': 0}
    if t['dir'] == 'buy':
        daily[day]['long_pnl'] += t['pnl']
        daily[day]['long_n'] += 1
    else:
        daily[day]['short_pnl'] += t['pnl']
        daily[day]['short_n'] += 1

for day in sorted(daily.keys()):
    d = daily[day]
    total = d['long_pnl'] + d['short_pnl']
    if total < -5:
        print(f"  {day}: 总{total:+.1f}% | 多{d['long_n']}笔{d['long_pnl']:+.1f}% 空{d['short_n']}笔{d['short_pnl']:+.1f}%")
