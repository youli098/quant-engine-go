import sqlite3, os
db_path = r'C:\Users\A\Desktop\text\quant-engine-go-v2-refactor\trades.db'
conn = sqlite3.connect(db_path)
cur = conn.cursor()
cur.execute("SELECT name FROM sqlite_master WHERE type='table'")
tables = [r[0] for r in cur.fetchall()]
print('Tables:', tables)
for t in tables:
    cur.execute(f'PRAGMA table_info({t})')
    cols = [r[1] for r in cur.fetchall()]
    print(f'  {t}: {cols}')

# Recent trades
for t in tables:
    if 'trade' in t.lower() or 'position' in t.lower() or 'fill' in t.lower():
        cur.execute(f'SELECT COUNT(*) FROM {t}')
        cnt = cur.fetchone()[0]
        print(f'\n{t} has {cnt} rows')
        if cnt > 0:
            cur.execute(f'PRAGMA table_info({t})')
            cols = [r[1] for r in cur.fetchall()]
            print(f'  columns: {cols}')
            cur.execute(f'SELECT * FROM {t} ORDER BY rowid DESC LIMIT 20')
            rows = cur.fetchall()
            for row in rows:
                print(f'  {row}')

conn.close()
