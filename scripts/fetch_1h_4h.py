#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
拉取 1H/4H K线缓存 (41维多周期特征 f[35..40] 依赖)
- 用 /market/candles (最近数据, 300根/页): 1H 6页≈1800根(75天), 4H 3页≈900根
- 全程约 3-5 分钟 (410币×~7页, 5线程), 远快于 history-candles 全量翻页
- 输出: .cache_1H_60d.json / .cache_4H_60d.json (对接 ml_train_v6.py 硬校验)
- 安全: 先写 .tmp 再 os.replace; 拉取成功率<90%时保留旧缓存不覆盖
"""
import json, os, sys, time, threading, requests
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE = os.path.dirname(os.path.abspath(__file__))
PROXY = "http://127.0.0.1:7890"
OUT_1H = os.path.join(HERE, '.cache_1H_60d.json')
OUT_4H = os.path.join(HERE, '.cache_4H_60d.json')

# 币种列表: 优先 fixed_symbols.json, 否则用 5m 缓存的 keys (与 fetch_5m_extended 一致)
SYMS_FILE = os.path.join(HERE, 'fixed_symbols.json')
if os.path.exists(SYMS_FILE):
    with open(SYMS_FILE, encoding='utf-8') as f:
        ALL_SYMS = json.load(f)
else:
    c5 = os.path.join(HERE, '.cache_5m_60d.json')
    if os.path.exists(c5):
        with open(c5, encoding='utf-8') as f:
            ALL_SYMS = list(json.load(f)['candles'].keys())
    else:
        ALL_SYMS = []
SYMS = [s for s in ALL_SYMS if s.endswith('SWAP')][:410]

PAGES = {'1H': 6, '4H': 3}   # 300根/页: 1H 1800根≈75天, 4H 900根≈150天
PER_PAGE = 300
THREADS = 5
RATE_SLEEP = 0.30

session = requests.Session()
session.proxies = {'http': PROXY, 'https': PROXY}
session.headers.update({'User-Agent': 'quant-backtest/1.0', 'Accept': 'application/json'})

lock = threading.Lock()


def fetch_recent(sym, bar, pages):
    """用 /market/candles 拉最近K线 (最新在前, after=向更早翻页)"""
    all_c, seen = [], set()
    after_ts = ''
    for _ in range(pages):
        url = f"https://www.okx.com/api/v5/market/candles?instId={sym}&bar={bar}&limit={PER_PAGE}"
        if after_ts:
            url += f"&after={after_ts}"
        rows = None
        for attempt in range(5):
            try:
                r = session.get(url, timeout=15)
                if r.status_code == 429:
                    time.sleep(1.5 * (attempt + 1))
                    continue
                if r.status_code != 200:
                    break
                j = r.json()
                if j.get('code') != '0':
                    break
                rows = j.get('data', [])
                break
            except Exception:
                time.sleep(1)
        if not rows:
            break
        new = 0
        for row in rows:
            ts = int(row[0])
            if ts in seen:
                continue
            seen.add(ts)
            all_c.append({
                'ts': ts,
                'o': float(row[1]), 'h': float(row[2]),
                'l': float(row[3]), 'c': float(row[4]),
                'vol': float(row[5]) if row[5] else 0,
                'volCcy': float(row[6]) if row[6] else 0,
            })
            new += 1
        if new == 0 or len(rows) < PER_PAGE:
            break
        after_ts = str(min(int(x[0]) for x in rows))
        time.sleep(RATE_SLEEP)
    all_c.sort(key=lambda x: x['ts'])
    return all_c


def save(candles, out_path):
    tmp = out_path + '.tmp'
    with open(tmp, 'w', encoding='utf-8') as f:
        json.dump({'candles': candles}, f, ensure_ascii=False)
    os.replace(tmp, out_path)


def main():
    print("=" * 60)
    print(f"1H/4H 缓存刷新 (41维多周期) | 币种: {len(SYMS)}")
    print("=" * 60)
    if not SYMS:
        print("错误: 无币种列表 (缺 fixed_symbols.json 且缺 5m 缓存)")
        sys.exit(1)

    out = {'1H': {}, '4H': {}}
    tasks = [(s, b) for s in SYMS for b in ('1H', '4H')]
    done = 0
    with ThreadPoolExecutor(max_workers=THREADS) as ex:
        futs = {ex.submit(fetch_recent, s, b, PAGES[b]): (s, b) for s, b in tasks}
        for fut in as_completed(futs):
            s, b = futs[fut]
            try:
                c = fut.result()
                if c:
                    with lock:
                        out[b][s] = c
            except Exception:
                pass
            done += 1
            if done % 100 == 0:
                print(f"  [{done}/{len(tasks)}] 1H={len(out['1H'])}币 4H={len(out['4H'])}币")

    ok = True
    for b, path in (('1H', OUT_1H), ('4H', OUT_4H)):
        n = len(out[b])
        if n < len(SYMS) * 0.9:
            print(f"警告: {b} 仅 {n}/{len(SYMS)} 币拉到 (<90%), 保留旧缓存不覆盖")
            if n == 0:
                ok = False
            continue
        save(out[b], path)
        mx = max(max(x['ts'] for x in c) for c in out[b].values())
        age_h = (time.time() * 1000 - mx) / 3600000
        print(f"  {b}: {n}币 → {path} | 最新bar距今 {age_h:.1f}h")
    if not ok:
        sys.exit(2)
    print("完成!")


if __name__ == '__main__':
    main()
