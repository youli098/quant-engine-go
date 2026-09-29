import sqlite3, os
from datetime import datetime

# 原始项目 trades.db (9/27 之前)
for db_path, label in [
    (r'C:\Users\A\Desktop\text\quant-engine-go-v2\trades.db', '原始项目'),
    (r'C:\Users\A\Desktop\text\quant-engine-go-v2-refactor\trades.db', '重构项目'),
]:
    if not os.path.exists(db_path):
        print(f'\n=== {label}: 文件不存在 ===')
        continue
    conn = sqlite3.connect(db_path)
    cur = conn.cursor()
    cur.execute('SELECT COUNT(*) FROM trades')
    cnt = cur.fetchone()[0]
    print(f'\n=== {label} ({cnt} 笔) ===')
    cur.execute('SELECT symbol, side, pnl, pnl_pct, close_reason, entry_time, exit_time, leverage FROM trades ORDER BY entry_time')
    rows = cur.fetchall()
    total = 0
    for r in rows:
        sym, side, pnl, pnl_pct, reason, et, xt, lev = r
        total += pnl
        try:
            dt = datetime.strptime(et[:19], '%Y-%m-%d %H:%M:%S')
            hour = dt.hour
            date_str = dt.strftime('%m-%d')
        except:
            hour = -1
            date_str = '??'
        tag = '夜' if 0 <= hour < 8 else ('早' if 8 <= hour < 12 else ('午' if 12 <= hour < 18 else '晚'))
        print(f'  {date_str} {hour:02d}h[{tag}] {sym:<20} {side:<5} {pnl:>8.3f}U {pnl_pct:>7.2f}% {reason[:35]}')
    print(f'  合计: {total:.3f}U')
    conn.close()
