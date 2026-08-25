#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
拉取5m K线历史（扩展版）
- 包含volume数据（用于量价特征）
- 包含1H/15m K线（用于多周期特征）
- 代理 + 5线程 + 限流退避
- 修复: OKX history-candles 用 after=向更早翻页 (非 before)
- OKX 返回最新在前, after=最老时间戳 → 下一页更老数据
"""
import json, os, sys, time, threading, requests
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE = os.path.dirname(os.path.abspath(__file__))
PROXY = "http://127.0.0.1:7890"
OUT_5M = os.path.join(HERE, '.cache_5m_60d_extended.json')
OUT_1H = os.path.join(HERE, '.cache_1H_60d.json')
OUT_15M = os.path.join(HERE, '.cache_15m_60d.json')

# 读取币列表
SYMS_FILE = os.path.join(HERE, 'fixed_symbols.json')
if os.path.exists(SYMS_FILE):
    with open(SYMS_FILE, encoding='utf-8') as f:
        ALL_SYMS = json.load(f)
else:
    cache_5m = os.path.join(HERE, '.cache_5m_60d.json')
    if os.path.exists(cache_5m):
        with open(cache_5m, encoding='utf-8') as f:
            ALL_SYMS = list(json.load(f)['candles'].keys())
    else:
        ALL_SYMS = []
SYMS = [s for s in ALL_SYMS if s.endswith('SWAP')][:410]

# 数据参数 (OKX history-candles 单次最多100根, 175页×100=17500根≈60天)
PAGES_5M = 175
PAGES_1H = 144
PAGES_15M = 288
PER_PAGE = 100
THREADS = 5
RATE_SLEEP = 0.30

session = requests.Session()
session.proxies = {'http': PROXY, 'https': PROXY}
session.headers.update({'User-Agent': 'quant-backtest/1.0', 'Accept': 'application/json'})

candles_lock = threading.Lock()
flush_lock = threading.Lock()
last_flush = {'5m': 0, '1H': 0, '15m': 0}


def fetch_candles(sym, bar, after_ts='', limit=PER_PAGE):
    """通用K线获取 (OKX history-candles, after=向更早翻页)"""
    url = f"https://www.okx.com/api/v5/market/history-candles?instId={sym}&bar={bar}&limit={limit}"
    if after_ts:
        url += f"&after={after_ts}"
    try:
        r = session.get(url, timeout=15)
        if r.status_code == 429:
            return '429'
        if r.status_code != 200:
            return None
        j = r.json()
        if j.get('code') != '0':
            return None
        data = j.get('data', [])
        result = []
        for row in data:
            result.append({
                'ts': int(row[0]),
                'o': float(row[1]),
                'h': float(row[2]),
                'l': float(row[3]),
                'c': float(row[4]),
                'vol': float(row[5]) if row[5] else 0,
                'volCcy': float(row[6]) if row[6] else 0,
            })
        return result
    except Exception:
        return None


def fetch_all_candles(sym, bar, pages):
    """获取某币某周期的全部K线 (从最新向更早翻页)"""
    all_candles = []
    after_ts = ''
    fetched_pages = 0
    backoff = 1.0
    seen_ts = set()  # 防重复

    while fetched_pages < pages:
        rows = fetch_candles(sym, bar, after_ts)
        if rows == '429':
            time.sleep(backoff)
            backoff = min(backoff * 2, 10)
            continue
        if not rows:
            time.sleep(0.5)
            backoff = min(backoff * 1.5, 10)
            continue

        backoff = 1.0
        new_count = 0
        for r in rows:
            if r['ts'] not in seen_ts:
                all_candles.append(r)
                seen_ts.add(r['ts'])
                new_count += 1
        
        fetched_pages += 1
        
        if new_count == 0:
            # 没有新数据了，到头了
            break
        
        # 用当前最老的时间戳作为下一页的 after
        after_ts = str(min(r['ts'] for r in rows))
        time.sleep(RATE_SLEEP)
        
        if len(rows) < PER_PAGE:
            # 返回少于PER_PAGE根，说明到头了
            break

    all_candles.sort(key=lambda x: x['ts'])
    return all_candles


def flush_cache(cache_5m, cache_1H, cache_15m, period, out_file):
    """定期刷新缓存到磁盘"""
    now = time.time()
    if now - last_flush[period] < 30:
        return
    with flush_lock:
        if now - last_flush[period] < 30:
            return
        last_flush[period] = now
        with candles_lock:
            data = {'candles': cache_5m} if period == '5m' else \
                   {'candles': cache_1H} if period == '1H' else \
                   {'candles': cache_15m}
        with open(out_file, 'w', encoding='utf-8') as f:
            json.dump(data, f, ensure_ascii=False)
        print(f"  [flush] {period}: {len(data['candles'])}币")


def worker_task(args):
    """worker: 拉取某币的全部K线"""
    sym, period, pages = args
    candles = fetch_all_candles(sym, period, pages)
    return sym, period, candles


def main():
    print("=" * 60)
    print("扩展版K线拉取 (5m + 1H + 15m + volume)")
    print(f"  币种: {len(SYMS)}")
    print(f"  5m: {PAGES_5M}页 × {PER_PAGE}根/页")
    print(f"  1H: {PAGES_1H}页 × {PER_PAGE}根/页")
    print(f"  15m: {PAGES_15M}页 × {PER_PAGE}根/页")
    print("=" * 60)

    cache_5m = {}
    cache_1H = {}
    cache_15m = {}

    tasks = []
    for sym in SYMS:
        tasks.append((sym, '5m', PAGES_5M))
        tasks.append((sym, '1H', PAGES_1H))
        tasks.append((sym, '15m', PAGES_15M))

    completed = 0
    with ThreadPoolExecutor(max_workers=THREADS) as ex:
        futures = {ex.submit(worker_task, t): t for t in tasks}
        for fut in as_completed(futures):
            try:
                sym, period, candles = fut.result()
                if candles:
                    with candles_lock:
                        if period == '5m':
                            cache_5m[sym] = candles
                        elif period == '1H':
                            cache_1H[sym] = candles
                        else:
                            cache_15m[sym] = candles
            except Exception:
                pass

            completed += 1
            if completed % 50 == 0:
                print(f"  [{completed}/{len(tasks)}] 5m={len(cache_5m)} 1H={len(cache_1H)} 15m={len(cache_15m)}")
                flush_cache(cache_5m, cache_1H, cache_15m, '5m', OUT_5M)
                flush_cache(cache_5m, cache_1H, cache_15m, '1H', OUT_1H)
                flush_cache(cache_5m, cache_1H, cache_15m, '15m', OUT_15M)

    # 最终保存
    with open(OUT_5M, 'w', encoding='utf-8') as f:
        json.dump({'candles': cache_5m}, f, ensure_ascii=False)
    with open(OUT_1H, 'w', encoding='utf-8') as f:
        json.dump({'candles': cache_1H}, f, ensure_ascii=False)
    with open(OUT_15M, 'w', encoding='utf-8') as f:
        json.dump({'candles': cache_15m}, f, ensure_ascii=False)

    print(f"\n最终保存:")
    print(f"  5m: {len(cache_5m)}币 → {OUT_5M}")
    print(f"  1H: {len(cache_1H)}币 → {OUT_1H}")
    print(f"  15m: {len(cache_15m)}币 → {OUT_15M}")

    # 示例检查
    if cache_5m:
        sym = list(cache_5m.keys())[0]
        c = cache_5m[sym]
        has_vol = any(x.get('vol', 0) > 0 for x in c[-5:])
        ts = [x['ts'] for x in c]
        span_h = (max(ts) - min(ts)) / 1000 / 3600
        print(f"\n示例: {sym} 5m={len(c)}根 has_vol={has_vol} span={span_h:.1f}h ({span_h/24:.1f}天)")
    if cache_1H:
        sym = list(cache_1H.keys())[0]
        c = cache_1H[sym]
        ts = [x['ts'] for x in c]
        span_h = (max(ts) - min(ts)) / 1000 / 3600
        print(f"示例: {sym} 1H={len(c)}根 span={span_h:.1f}h ({span_h/24:.1f}天)")
    if cache_15m:
        sym = list(cache_15m.keys())[0]
        c = cache_15m[sym]
        ts = [x['ts'] for x in c]
        span_h = (max(ts) - min(ts)) / 1000 / 3600
        print(f"示例: {sym} 15m={len(c)}根 span={span_h:.1f}h ({span_h/24:.1f}天)")

    print("\n完成!")


if __name__ == '__main__':
    main()
