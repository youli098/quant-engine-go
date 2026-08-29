#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""探针: 拉 20币 × 7天 1min K线 (历史可重现). 出口 .cache_1m_7d.json
OKX history-candles bar=1m, 每页100根, 7天=10080根/币 -> 101页.
"""
import json, os, sys, time, threading, requests

HERE = os.path.dirname(os.path.abspath(__file__))
PROXY = "http://127.0.0.1:7890"
OUT = os.path.join(HERE, '.cache_1m_7d.json')

# 取 v6 的 pf14 币前20个 (流动性好)
ALL = json.load(open(os.path.join(HERE,'ml_v6_results/symbols_v6.json')))
SYMS = [s for s in ALL.get('pf14', []) if s.endswith('SWAP')][:20]
print(f"探针币: {len(SYMS)}")

PAGES = 101   # 101*100=10100根 ~7天
PER_PAGE = 100
THREADS = 5
RATE_SLEEP = 0.30

lock = threading.Lock()
session = requests.Session()
session.proxies = {'http': PROXY, 'https': PROXY}
session.headers.update({'User-Agent': 'quant-probe/1.0'})

out = {}
last_flush = [time.time()]

def fetch_page(sym, after_ts):
    url = f"https://www.okx.com/api/v5/market/history-candles?instId={sym}&bar=1m&limit={PER_PAGE}"
    if after_ts:
        url += f"&after={after_ts}"
    try:
        r = session.get(url, timeout=10)
        if r.status_code == 429:
            return '429'
        if r.status_code != 200:
            return None
        j = r.json()
        if j.get('code') != '0':
            return None
        return [[int(row[0]), float(row[1]), float(row[2]), float(row[3]), float(row[4])] for row in j.get('data', [])]
    except Exception:
        return None

def worker(sym):
    rows = []
    after_ts = ''
    fails = 0
    for _ in range(PAGES):
        if after_ts == 'done':
            break
        res = fetch_page(sym, after_ts if after_ts else None)
        if res == '429':
            time.sleep(2.0); continue
        if res is None:
            fails += 1
            if fails > PAGES*2:
                break
            time.sleep(0.5); continue
        if not res:
            after_ts = 'done'; continue
        rows.extend(res)
        after_ts = str(res[-1][0])
        time.sleep(RATE_SLEEP)
    if len(rows) > 50:
        with lock:
            out[sym] = rows
            print(f"  {sym}: {len(rows)}根", flush=True)
            if time.time()-last_flush[0] > 5:
                json.dump({'candles': out}, open(OUT,'w'), separators=(',',':'))
                last_flush[0] = time.time()

ts = [time.time()]
pool = [threading.Thread(target=worker, args=(s,)) for s in SYMS]
for t in pool: t.start()
for t in pool: t.join()
json.dump({'candles': out}, open(OUT,'w'), separators=(',',':'))
print(f"完成: {len(out)}币, 用时{time.time()-ts[0]:.0f}s -> {OUT}")
