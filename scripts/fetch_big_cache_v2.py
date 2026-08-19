# -*- coding: utf-8 -*-
"""拉更多 5m 数据：8000根=27.8天，并发拉取提速。
用法: python fetch_big_cache_v2.py
"""
import json, os, time, sys
from concurrent.futures import ThreadPoolExecutor, as_completed

try:
    import requests
except ImportError:
    print("缺少 requests，请先 pip install requests")
    sys.exit(1)

HERE = os.path.dirname(os.path.abspath(__file__))
CFG = json.load(open(os.path.join(HERE, '..', 'config.json'), encoding='utf-8'))
PROXY = {'http': CFG.get('proxy'), 'https': CFG.get('proxy')} if CFG.get('proxy') else None
BASE = 'https://www.okx.com'

# 并发拉取，每线程独立节流
import threading
_locks = [threading.Lock() for _ in range(16)]
_last = [0.0] * 16
THROTTLE = 0.09


def throttled_get(path, slot=0):
    for attempt in range(4):
        with _locks[slot]:
            dt = time.time() - _last[slot]
            if dt < THROTTLE:
                time.sleep(THROTTLE - dt)
            _last[slot] = time.time()
        try:
            r = requests.get(BASE + path, proxies=PROXY, timeout=20)
            j = r.json()
            if j.get('code') == '0':
                return j.get('data') or []
            if j.get('code') == '50011':
                time.sleep(0.5 * (attempt + 1))
                continue
            return []
        except Exception:
            time.sleep(0.4 * (attempt + 1))
    return []


def fetch_series(sym, bar, target, slot=0):
    rows = throttled_get('/api/v5/market/candles?instId=%s&bar=%s&limit=300' % (sym, bar), slot)
    if not rows:
        return None
    seen = {r[0]: r for r in rows}
    oldest = min(int(r[0]) for r in rows)
    while len(seen) < target:
        page = throttled_get('/api/v5/market/history-candles?instId=%s&bar=%s&after=%d&limit=100'
                             % (sym, bar, oldest), slot)
        if not page:
            break
        before = len(seen)
        for r in page:
            seen[r[0]] = r
        if len(seen) == before:
            break
        oldest = min(int(r[0]) for r in page)
    ordered = sorted(seen.values(), key=lambda r: int(r[0]))
    return {
        'ts': [int(r[0]) for r in ordered],
        'o': [float(r[1]) for r in ordered],
        'h': [float(r[2]) for r in ordered],
        'l': [float(r[3]) for r in ordered],
        'c': [float(r[4]) for r in ordered],
    }


def build(bar, target, out_name, symbols, workers=16):
    t0 = time.time()
    candles = {}
    done = [0]

    def task(idx_sym):
        idx, sym = idx_sym
        slot = idx % workers
        d = fetch_series(sym, bar, target, slot)
        return sym, d

    with ThreadPoolExecutor(max_workers=workers) as ex:
        futures = [ex.submit(task, (i, s)) for i, s in enumerate(symbols)]
        for fut in as_completed(futures):
            sym, d = fut.result()
            done[0] += 1
            if d and len(d['c']) >= 4000:  # 至少14天数据才保留
                candles[sym] = d
            if done[0] % 50 == 0:
                print('  %s %d/%d 已收 %d 币 (%.0fs)' % (bar, done[0], len(symbols), len(candles), time.time() - t0),
                      flush=True)
    path = os.path.join(HERE, out_name)
    json.dump({'candles': candles, 'bar': bar, 'ts': int(time.time())}, open(path, 'w'))
    lens = sorted(len(v['c']) for v in candles.values())
    med = lens[len(lens) // 2] if lens else 0
    print('%s -> %s  币种 %d  K线中位 %d 根  耗时 %.0fs' % (bar, out_name, len(candles), med, time.time() - t0))
    return len(candles), med


if __name__ == '__main__':
    syms = json.load(open(os.path.join(HERE, 'fixed_symbols.json'), encoding='utf-8'))
    if isinstance(syms, dict):
        syms = syms.get('symbols') or list(syms.values())[0]
    print('固定币种列表 %d 个' % len(syms))
    # 17280根5m = 60天
    bar, target, out = '5m', 17280, '.cache_5m_big.json'
    build(bar, target, out, syms, workers=16)
