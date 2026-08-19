import csv
from datetime import datetime, timedelta
from collections import deque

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

# 速率限制：30 分钟窗口最多开 N 笔
def simulate_rate_limit(trades, window_min=30, max_per_window=5):
    result = []
    window = deque()  # 存储最近开仓的时间戳
    
    for t in trades:
        ts = t['ts']
        # 移除窗口外的
        cutoff = ts - window_min * 60 * 1000
        while window and window[0] < cutoff:
            window.popleft()
        
        if len(window) < max_per_window:
            result.append(t)
            window.append(ts)
        # 否则跳过（不记录）
    
    return result

# 测试不同档位
for max_opens in [3, 5, 8, 10]:
    filtered = simulate_rate_limit(trades, window_min=30, max_per_window=max_opens)
    
    longs = [t for t in filtered if t['dir'] == 'buy']
    shorts = [t for t in filtered if t['dir'] == 'sell']
    long_wins = [t for t in longs if t['pnl'] > 0]
    short_wins = [t for t in shorts if t['pnl'] > 0]
    
    total_pnl = sum(t['pnl'] for t in filtered)
    win_sum = sum(t['pnl'] for t in filtered if t['pnl'] > 0)
    loss_sum = -sum(t['pnl'] for t in filtered if t['pnl'] <= 0)
    pf = win_sum / loss_sum if loss_sum > 0 else float('inf')
    
    wr = len(long_wins + short_wins) / len(filtered) * 100 if filtered else 0
    
    # 回撤
    equity = 100.0
    peak = equity
    max_dd = 0
    for t in filtered:
        equity += t['pnl']
        if equity > peak:
            peak = equity
        dd = (peak - equity) / peak * 100
        if dd > max_dd:
            max_dd = dd
    
    # 第3段回撤
    n = len(filtered)
    seg3 = filtered[2*(n//3):]
    eq3 = 100.0
    pk3 = eq3
    dd3 = 0
    for t in seg3:
        eq3 += t['pnl']
        if eq3 > pk3:
            pk3 = eq3
        d = (pk3 - eq3) / pk3 * 100
        if d > dd3:
            dd3 = d
    
    print(f'限制 {max_opens} 笔/30分钟: {len(filtered)} 笔(原{len(trades)}), PF={pf:.2f}, 胜率{wr:.1f}%, 全样本回撤{max_dd:.1f}%, 第3段回撤{dd3:.1f}%')

print()
print('=== 基线（无限制）===')
longs = [t for t in trades if t['dir'] == 'buy']
shorts = [t for t in trades if t['dir'] == 'sell']
long_wins = [t for t in longs if t['pnl'] > 0]
short_wins = [t for t in shorts if t['pnl'] > 0]
total_pnl = sum(t['pnl'] for t in trades)
win_sum = sum(t['pnl'] for t in trades if t['pnl'] > 0)
loss_sum = -sum(t['pnl'] for t in trades if t['pnl'] <= 0)
pf = win_sum / loss_sum if loss_sum > 0 else float('inf')
wr = len(long_wins + short_wins) / len(trades) * 100
equity = 100.0
peak = equity
max_dd = 0
for t in trades:
    equity += t['pnl']
    if equity > peak:
        peak = equity
    dd = (peak - equity) / peak * 100
    if dd > max_dd:
        max_dd = dd

n = len(trades)
seg3 = trades[2*(n//3):]
eq3 = 100.0
pk3 = eq3
dd3 = 0
for t in seg3:
    eq3 += t['pnl']
    if eq3 > pk3:
        pk3 = eq3
    d = (pk3 - eq3) / pk3 * 100
    if d > dd3:
        dd3 = d

print(f'无限制: {len(trades)} 笔, PF={pf:.2f}, 胜率{wr:.1f}%, 全样本回撤{max_dd:.1f}%, 第3段回撤{dd3:.1f}%')

# 07-28 那天在限制 5 笔/30min 下剩多少
print()
print('=== 07-28 当天对比 ===')
jul28 = [t for t in trades if datetime.fromtimestamp(t['ts']/1000).strftime('%m-%d') == '07-28']
jul28_filtered = simulate_rate_limit(jul28, window_min=30, max_per_window=5)
print(f'07-28 原 {len(jul28)} 笔 → 限制后 {len(jul28_filtered)} 笔')
print(f'07-28 原盈亏 {sum(t["pnl"] for t in jul28):+.1f}% → 限制后 {sum(t["pnl"] for t in jul28_filtered):+.1f}%')
