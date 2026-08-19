import csv
from collections import defaultdict

trades = []
with open('scripts/bt_archive/multi_with_bear.csv') as f:
    for row in csv.DictReader(f):
        trades.append({
            'dir': row['Direction'],
            'pnl': float(row['PnLPct']),
            'ts': int(row['EntryTs']),
            'sym': row['Symbol'],
            'regime': row.get('Regime', ''),
        })

# 按 regime 分 long/short PF
print("=== MULTI 含 bear - 按 Regime 分 多空 PF ===")
print(f"{'Regime':8s} {'方向':4s} {'笔数':>4s} {'胜率':>6s} {'总盈亏':>8s} {'PF':>6s}")

for reg in ['bull', 'bear', 'range']:
    reg_trades = [t for t in trades if t['regime'] == reg]
    for d in ['buy', 'sell']:
        dir_trades = [t for t in reg_trades if t['dir'] == d]
        if not dir_trades:
            continue
        wins = [t for t in dir_trades if t['pnl'] > 0]
        losses = [t for t in dir_trades if t['pnl'] <= 0]
        n = len(dir_trades)
        wr = len(wins)/n*100 if n else 0
        total = sum(t['pnl'] for t in dir_trades)
        win_sum = sum(t['pnl'] for t in wins)
        loss_sum = -sum(t['pnl'] for t in losses)
        pf = win_sum/loss_sum if loss_sum > 0 else float('inf')
        print(f"{reg:8s} {d:4s} {n:4d} {wr:5.1f}% {total:+7.1f}% {pf:5.2f}")

# 整体
print(f"\n{'整体':8s} {'多':4s} ", end='')
longs = [t for t in trades if t['dir'] == 'buy']
wins = [t for t in longs if t['pnl'] > 0]
losses = [t for t in longs if t['pnl'] <= 0]
n = len(longs)
wr = len(wins)/n*100 if n else 0
total = sum(t['pnl'] for t in longs)
win_sum = sum(t['pnl'] for t in wins)
loss_sum = -sum(t['pnl'] for t in losses)
pf = win_sum/loss_sum if loss_sum > 0 else float('inf')
print(f"{n:4d} {wr:5.1f}% {total:+7.1f}% {pf:5.2f}")

print(f"{'整体':8s} {'空':4s} ", end='')
shorts = [t for t in trades if t['dir'] == 'sell']
wins = [t for t in shorts if t['pnl'] > 0]
losses = [t for t in shorts if t['pnl'] <= 0]
n = len(shorts)
wr = len(wins)/n*100 if n else 0
total = sum(t['pnl'] for t in shorts)
win_sum = sum(t['pnl'] for t in wins)
loss_sum = -sum(t['pnl'] for t in losses)
pf = win_sum/loss_sum if loss_sum > 0 else float('inf')
print(f"{n:4d} {wr:5.1f}% {total:+7.1f}% {pf:5.2f}")
