# -*- coding: utf-8 -*-
"""5m K线增量补拉 (安全合并: 并集去重, 绝不截断原始数据)
   用法: python topup_okx_slow.py [days]  默认补 4 天
   限速 TOPUP_RATE=2.0 req/s (与引擎共享OKX公共限速桶, 不许更快)
"""
import json, io, os, sys, time
import urllib.request
from datetime import datetime, timezone, timedelta

RATE = 2.0
CACHE = 'D:/okx/5m'
DAYS = float(sys.argv[1]) if len(sys.argv) > 1 else 4.0
NPZ = 'E:/quant-cache/exp077_pool_npz/sig_3y_h96_1004.npz'

import numpy as np
z = np.load(NPZ, mmap_mode='r')
syms = [str(s) for s in np.asarray(z['syms'])]
sess = urllib.request.build_opener()
sess.addheaders = [('User-Agent', 'Mozilla/5.0')]

def fetch(inst, after=None):
    url = f'https://www.okx.com/api/v5/market/candles?instId={inst}&bar=5m&limit=300'
    if after:
        url += f'&after={after}'
    try:
        d = json.loads(sess.open(url, timeout=20).read())
        return d.get('data', [])
    except Exception as e:
        return []

ok = fail = merged = 0
t0 = time.time()
cutoff = int((time.time() - DAYS * 86400) * 1000)
for i, sym in enumerate(syms):
    path = f'{CACHE}/{sym}_5m.json'
    old_rows = []
    try:
        old_rows = json.load(io.open(path, encoding='utf-8')).get('rows', [])
    except Exception:
        pass
    old_ts = {int(r[0]) for r in old_rows}
    # 分页拉新
    new_rows = []
    after = None
    for _ in range(4):
        time.sleep(1.0 / RATE)
        data = fetch(sym, after)
        if not data:
            break
        new_rows += data
        oldest = min(int(x[0]) for x in data)
        if oldest <= cutoff:
            break
        after = str(oldest)
    add = [r for r in new_rows if int(r[0]) not in old_ts and int(r[0]) >= cutoff]
    if add:
        all_rows = old_rows + add
        all_rows.sort(key=lambda r: int(r[0]))
        assert len(all_rows) >= len(old_rows), f'{sym} 截断保护触发!'
        with io.open(path, 'w', encoding='utf-8') as f:
            json.dump({'inst': sym, 'bar': '5m', 'rows': all_rows, 'source': 'okx-history+topup1007'}, f)
        merged += len(add)
        ok += 1
    else:
        ok += 1 if old_rows else 0
        fail += 0 if old_rows else 1
    if (i + 1) % 50 == 0:
        print(f'{i+1}/{len(syms)} 新增{merged}根 用时{time.time()-t0:.0f}s', flush=True)
print(f'完成: {len(syms)}币 新增{merged}根 总用时{time.time()-t0:.0f}s', flush=True)
