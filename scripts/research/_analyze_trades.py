import sqlite3, os
from datetime import datetime

db_path = r'C:\Users\A\Desktop\text\quant-engine-go-v2-refactor\trades.db'
conn = sqlite3.connect(db_path)
cur = conn.cursor()

cur.execute('SELECT symbol, side, entry_price, exit_price, pnl, pnl_pct, close_reason, entry_time, exit_time, leverage FROM trades ORDER BY entry_time')
rows = cur.fetchall()

print(f'总笔数: {len(rows)}')
print(f'{"币":<20} {"方向":<5} {"入":>10} {"出":>10} {"盈亏$":>8} {"盈亏%":>8} {"杠杆":>3} {"入场时间":<20} {"平仓原因"}')
print('-' * 130)

total_pnl = 0
night_pnl = 0
day_pnl = 0
night_trades = []
day_trades = []

for r in rows:
    sym, side, ep, xp, pnl, pnl_pct, reason, et, xt, lev = r
    total_pnl += pnl
    # Parse entry time to get hour
    # Format: 2026-09-28 22:38:45.6908768 +0800 CST m=+41.713944301
    try:
        # Extract just the datetime part
        dt_str = et[:19]  # "2026-09-28 22:38:45"
        dt = datetime.strptime(dt_str, '%Y-%m-%d %H:%M:%S')
        hour = dt.hour
    except:
        hour = -1

    is_night = 0 <= hour < 8  # 00:00-08:00 = 夜间
    if is_night:
        night_pnl += pnl
        night_trades.append((sym, side, pnl, pnl_pct, hour, reason))
    else:
        day_pnl += pnl
        day_trades.append((sym, side, pnl, pnl_pct, hour, reason))

    print(f'{sym:<20} {side:<5} {ep:>10.6g} {xp:>10.6g} {pnl:>8.3f} {pnl_pct:>7.2f}% {lev:>3}x {et[:19]} {reason[:30]}')

print(f'\n=== 汇总 ===')
print(f'总盈亏: {total_pnl:.3f}U')
print(f'日间(08-24): {day_pnl:.3f}U ({len(day_trades)}笔)')
print(f'夜间(00-08): {night_pnl:.3f}U ({len(night_trades)}笔)')

print(f'\n=== 夜间明细 ===')
for t in night_trades:
    sym, side, pnl, pnl_pct, hour, reason = t
    print(f'  {hour:02d}:00 {sym:<20} {side:<5} {pnl:>8.3f}U {pnl_pct:>7.2f}% {reason[:40]}')

print(f'\n=== 按小时分布 ===')
hour_stats = {}
for r in rows:
    sym, side, ep, xp, pnl, pnl_pct, reason, et, xt, lev = r
    try:
        dt_str = et[:19]
        dt = datetime.strptime(dt_str, '%Y-%m-%d %H:%M:%S')
        hour = dt.hour
    except:
        continue
    if hour not in hour_stats:
        hour_stats[hour] = {'pnl': 0, 'wins': 0, 'losses': 0, 'n': 0}
    hour_stats[hour]['pnl'] += pnl
    hour_stats[hour]['n'] += 1
    if pnl > 0:
        hour_stats[hour]['wins'] += 1
    else:
        hour_stats[hour]['losses'] += 1

for h in sorted(hour_stats.keys()):
    s = hour_stats[h]
    print(f'  {h:02d}:00  笔数={s["n"]:>2}  胜={s["wins"]} 负={s["losses"]}  盈亏={s["pnl"]:>8.3f}U')

print(f'\n=== 做空 vs 做多 ===')
for side in ['sell', 'buy']:
    side_pnl = sum(r[4] for r in rows if r[1] == side)
    side_n = sum(1 for r in rows if r[1] == side)
    side_w = sum(1 for r in rows if r[1] == side and r[4] > 0)
    print(f'  {side}: {side_n}笔  胜{side_w}  盈亏={side_pnl:.3f}U')

print(f'\n=== 按币种 ===')
sym_stats = {}
for r in rows:
    sym = r[0]
    pnl = r[4]
    if sym not in sym_stats:
        sym_stats[sym] = {'pnl': 0, 'n': 0, 'w': 0}
    sym_stats[sym]['pnl'] += pnl
    sym_stats[sym]['n'] += 1
    if pnl > 0:
        sym_stats[sym]['w'] += 1

for sym, s in sorted(sym_stats.items(), key=lambda x: x[1]['pnl']):
    print(f'  {sym:<20} {s["n"]}笔  胜{s["w"]}  盈亏={s["pnl"]:>8.3f}U')

conn.close()
