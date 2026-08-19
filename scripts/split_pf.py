import csv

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

n = len(trades)
seg_size = n // 3
seg3 = trades[2*seg_size:]

longs_all = [t for t in trades if t['dir'] == 'buy']
shorts_all = [t for t in trades if t['dir'] == 'sell']

longs_seg3 = [t for t in seg3 if t['dir'] == 'buy']
shorts_seg3 = [t for t in seg3 if t['dir'] == 'sell']

print(f'=== 基线 多空拆分 ===')
print(f'')
for label, arr in [('全量', longs_all), ('全量', shorts_all), ('第3段', longs_seg3), ('第3段', shorts_seg3)]:
    wins = [t for t in arr if t['pnl'] > 0]
    losses = [t for t in arr if t['pnl'] <= 0]
    n = len(arr)
    wr = len(wins)/n*100
    win_sum = sum(t['pnl'] for t in wins)
    loss_sum = -sum(t['pnl'] for t in losses)
    pf = win_sum/loss_sum if loss_sum > 0 else float('inf')
    tot = sum(t['pnl'] for t in arr)
    print(f'{label} {"做多" if arr is longs_all or arr is longs_seg3 else "做空"}: {n}笔 胜率{wr:.1f}% PF={pf:.2f} 总{tot:+.1f}%')

# 看看第3段做空那53笔的入场regime
print(f'')
print(f'=== 第3段做空 {len(shorts_seg3)} 笔详情 ===')
for i, t in enumerate(shorts_seg3[:10]):
    print(f'  [{i}] {t["sym"]} {t["pnl"]:+.2f}% {t["reason"][:10]}')
