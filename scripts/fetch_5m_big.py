# -*- coding: utf-8 -*-
"""
拉取5m K线历史（覆盖约60天）—— 代理 + 10线程 + 超时保护
OKX history-candles 每页100根，按after翻页
目标：173页 × 100 = 17300根5m ≈ 60天
"""
import json, os, sys, time, threading, requests

HERE = os.path.dirname(os.path.abspath(__file__))
PROXY = "http://127.0.0.1:7890"
OUT = os.path.join(HERE, '.cache_5m_60d.json')  # 60天数据单独存

SYMS_FILE = os.path.join(HERE, 'fixed_symbols.json')
if os.path.exists(SYMS_FILE):
    with open(SYMS_FILE) as f:
        ALL_SYMS = json.load(f)
else:
    ALL_SYMS = []
SYMS = [s for s in ALL_SYMS if s.endswith('SWAP')][:410]

PAGES = 87         # 87页 × 100 = 8700根 ≈ 30天
PER_PAGE = 100
THREADS = 5
RATE_SLEEP = 0.30

lock = threading.Lock()
session = requests.Session()
session.proxies = {'http': PROXY, 'https': PROXY}
session.headers.update({'User-Agent': 'quant-backtest/1.0', 'Accept': 'application/json'})

coin_cache = {}
cache_lock = threading.Lock()
last_flush = [time.time()]


def fetch_page(sym, after_ts):
    url = f"https://www.okx.com/api/v5/market/history-candles?instId={sym}&bar=5m&limit={PER_PAGE}"
    if after_ts:
        url += f"&after={after_ts}"
    try:
        r = session.get(url, timeout=10)  # 10秒超时
        if r.status_code == 429:
            return '429'  # 限流标记，让worker退避
        if r.status_code != 200:
            return None
        j = r.json()
        if j.get('code') != '0':
            return None
        data = j.get('data', [])
        return [[int(row[0]), float(row[1]), float(row[2]), float(row[3]), float(row[4])] for row in data]
    except Exception:
        return None


def worker(sym):
    all_rows = []
    after_ts = ''
    fetched_pages = 0
    fail_count = 0
    max_fail = PAGES * 2
    backoff = 1.0  # 429退避时间
    while fetched_pages < PAGES and fail_count < max_fail:
        rows = fetch_page(sym, after_ts)
        if rows == '429':
            time.sleep(backoff)
            backoff = min(backoff * 2, 10)  # 指数退避，最大10秒
            fail_count += 1
            continue
        if not rows:
            fail_count += 1
            time.sleep(0.5)
            continue
        backoff = 1.0  # 成功后重置退避
        fail_count = 0
        all_rows.extend(rows)
        after_ts = str(rows[-1][0])
        fetched_pages += 1
        time.sleep(RATE_SLEEP)
        if len(all_rows) >= PAGES * PER_PAGE:
            break

    seen = set()
    uniq = []
    for r in sorted(all_rows, key=lambda x: x[0]):
        if r[0] not in seen:
            seen.add(r[0])
            uniq.append(r)

    if uniq:
        with cache_lock:
            coin_cache[sym] = {
                'ts': [r[0] for r in uniq],
                'o': [r[1] for r in uniq],
                'h': [r[2] for r in uniq],
                'l': [r[3] for r in uniq],
                'c': [r[4] for r in uniq],
            }
            t = time.time()
            if t - last_flush[0] > 15:
                with open(OUT, 'w') as f:
                    json.dump({'candles': coin_cache}, f)
                last_flush[0] = t
    with lock:
        print(f"[进度] {sym} 拉到 {len(uniq)}根")


def main():
    print(f"开始拉取 {len(SYMS)}币 × {PAGES}页 = {PAGES*PER_PAGE}根5m (~{PAGES*PER_PAGE*5/1440:.0f}天)")
    t0 = time.time()
    sem = threading.Semaphore(THREADS)
    threads = []

    def run(s):
        sem.acquire()
        try:
            worker(s)
        finally:
            sem.release()

    for sym in SYMS:
        t = threading.Thread(target=run, args=(sym,))
        t.start()
        threads.append(t)
        if len(threads) % THREADS == 0:
            time.sleep(0.3)

    for t in threads:
        t.join()

    with open(OUT, 'w') as f:
        json.dump({'candles': coin_cache}, f)
    elapsed = time.time() - t0
    total = sum(len(v['c']) for v in coin_cache.values())
    print(f"完成! {len(coin_cache)}币 {total}根 用时{elapsed/60:.1f}分")


if __name__ == '__main__':
    main()
