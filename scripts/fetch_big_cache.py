# -*- coding: utf-8 -*-
"""
扩展K线缓存：5m/15m 各拉 4000 根，411币种
OKX /market/candles 单次最多 300 根；更早历史要走 /market/history-candles（每页 100）。
全局节流 0.085s 防 50011 限流。串行执行（避免线程池阻塞问题）。
"""
import json, os, time, sys

try:
    import requests
except ImportError:
    print("缺少 requests，请先 pip install requests")
    sys.exit(1)

HERE = os.path.dirname(os.path.abspath(__file__))
CFG = json.load(open(os.path.join(HERE, '..', 'config.json'), encoding='utf-8'))
PROXY = {'http': CFG.get('proxy'), 'https': CFG.get('proxy')} if CFG.get('proxy') else None
BASE = 'https://www.okx.com'

THROTTLE = 0.085
_last = 0.0


def throttled_get(path):
    global _last
    for attempt in range(4):
        dt = time.time() - _last
        if dt < THROTTLE:
            time.sleep(THROTTLE - dt)
        _last = time.time()
        try:
            r = requests.get(BASE + path, proxies=PROXY, timeout=20)
            j = r.json()
            if j.get('code') == '0':
                return j.get('data') or []
            if j.get('code') == '50011':  # 限流，退避重试
                time.sleep(0.5 * (attempt + 1))
                continue
            return []
        except Exception:
            time.sleep(0.4 * (attempt + 1))
    return []


def fetch_series(sym, bar, target):
    """分页往更早方向拉，返回时间升序的 OHLC dict"""
    rows = throttled_get('/api/v5/market/candles?instId=%s&bar=%s&limit=300' % (sym, bar))
    if not rows:
        return None
    seen = {r[0]: r for r in rows}
    oldest = min(int(r[0]) for r in rows)
    while len(seen) < target:
        page = throttled_get('/api/v5/market/history-candles?instId=%s&bar=%s&after=%d&limit=100'
                             % (sym, bar, oldest))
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


def build(bar, target, out_name, symbols):
    t0 = time.time()
    candles = {}
    for i, sym in enumerate(symbols):
        d = fetch_series(sym, bar, target)
        if d and len(d['c']) >= target * 0.5:
            candles[sym] = d
        if (i + 1) % 40 == 0:
            print('  %s %d/%d 已收 %d 币 (%.0fs)' % (bar, i + 1, len(symbols), len(candles), time.time() - t0),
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
    jobs = [('5m', 4000, '.cache_5m_big.json'), ('15m', 4000, '.cache_15m_big.json')]
    if len(sys.argv) > 1:
        jobs = [j for j in jobs if j[0] == sys.argv[1]]
    for bar, target, out in jobs:
        build(bar, target, out, syms)
