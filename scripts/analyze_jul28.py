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
            'reason': row['Reason'],
            'sl': float(row['SLPct']),
            'tp': float(row['TPPct']),
        })

trades.sort(key=lambda x: x['ts'])

# 筛选 07-28 的交易
day_trades = []
for t in trades:
    dt = datetime.fromtimestamp(t['ts']/1000)
    if dt.strftime('%m-%d') == '07-28':
        day_trades.append(t)

print(f'=== 2026-07-28: 共 {len(day_trades)} 笔 ===')
print('')

# 按时间排序
day_trades.sort(key=lambda x: x['ts'])

# 统计
longs = [t for t in day_trades if t['dir'] == 'buy']
shorts = [t for t in day_trades if t['dir'] == 'sell']
long_wins = [t for t in longs if t['pnl'] > 0]
short_wins = [t for t in shorts if t['pnl'] > 0]

print(f'做多: {len(longs)}笔 胜率{len(long_wins)/len(longs)*100:.1f}% 总{sum(t["pnl"] for t in longs):+.1f}%')
print(f'做空: {len(shorts)}笔 胜率{len(short_wins)/len(shorts)*100:.1f}% 总{sum(t["pnl"] for t in shorts):+.1f}%')
print(f'总盈亏: {sum(t["pnl"] for t in day_trades):+.1f}%')
print('')

# 出场原因
reasons = defaultdict(lambda: {'n': 0, 'pnl': 0})
for t in day_trades:
    r = t['reason']
    reasons[r]['n'] += 1
    reasons[r]['pnl'] += t['pnl']
print('出场原因:')
for r, v in sorted(reasons.items(), key=lambda x: -x[1]['n']):
    wins = len([t for t in day_trades if t['reason'] == r and t['pnl'] > 0])
    print(f'  {r}: {v["n"]}笔 胜率{wins/v["n"]*100:.0f}% 总{v["pnl"]:+.1f}%')
print('')

# 前20笔
print('=== 当天前 20 笔 ===')
for i, t in enumerate(day_trades[:20]):
    dt = datetime.fromtimestamp(t['ts']/1000)
    print(f'  [{i:2d}] {dt.strftime("%H:%M")} {t["dir"]:4s} {t["sym"]:25s} {t["pnl"]:+.2f}% {t["reason"][:10]}')

print('')

# 权益曲线
equity = 100.0
peak = equity
max_dd = 0
print('=== 当天权益曲线 ===')
for i, t in enumerate(day_trades):
    equity += t['pnl']
    if equity > peak:
        peak = equity
    dd = (peak - equity) / peak * 100
    if dd > max_dd:
        max_dd = dd
    if i % 10 == 0 or i == len(day_trades)-1:
        dt = datetime.fromtimestamp(t['ts']/1000)
        print(f'  [{i:2d}] {dt.strftime("%H:%M")} 权益={equity:.1f} 回撤={dd:.1f}%')

print(f'')
print(f'当天最大回撤: {max_dd:.1f}%')
print(f'当天起始权益: 100.0 → 终止: {equity:.1f}（{equity-100:+.1f}%）')
