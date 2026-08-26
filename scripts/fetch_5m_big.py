# -*- coding: utf-8 -*-
"""
拉取5m K线历史（覆盖约60天）—— 代理 + 10线程 + 超时保护 + 增量拉取
OKX history-candles 每页100根，按after翻页
目标：173页 × 100 = 17300根5m ≈ 60天

[2026-08-26 重写]
- 增量拉取: 加载已有缓存, 只追加新K线 (不重复拉)
- 动态页数: 自动翻到60天数据
- 断点续传: 每15秒写盘, 中断后可恢复
- 代理超时: 15秒 (原10秒太短)
"""
import json, os, sys, time, threading, requests

HERE = os.path.dirname(os.path.abspath(__file__))
PROXY = "http://127.0.0.1:7890"
OUT = os.path.join(HERE, '.cache_5m_60d.json')

SYMS_FILE = os.path.join(HERE, 'fixed_symbols.json')
if os.path.exists(SYMS_FILE):
    with open(SYMS_FILE) as f:
        ALL_SYMS = json.load(f)
else:
    ALL_SYMS = []
SYMS = [s for s in ALL_SYMS if s.endswith('SWAP')][:410]

# 如果 fixed_symbols.json 不存在, 用已有缓存的币种列表兜底
if not SYMS and os.path.exists(OUT):
    try:
        with open(OUT, encoding='utf-8') as f:
            d = json.load(f)
        SYMS = sorted(d.get('candles', {}).keys())
        if SYMS:
            print(f"[兜底] 使用缓存的 {len(SYMS)} 币种列表")
    except:
        pass

# 最终兜底: 从OKX拉全量SWAP合约(约418个), 保证训练币池完整
if not SYMS:
    print("[兜底] 从OKX拉全量SWAP合约列表...")
    try:
        import urllib.request
        req = urllib.request.Request(
            "https://www.okx.com/api/v5/public/instruments?instType=SWAP",
            headers={"User-Agent": "Mozilla/5.0"}
        )
        with urllib.request.urlopen(req, timeout=30) as resp:
            data = json.loads(resp.read())
        for inst in data.get("data", []):
            if inst.get("instId", "").endswith("-USDT-SWAP"):
                SYMS.append(inst["instId"])
        SYMS = sorted(set(SYMS))
        print(f"[兜底] OKX全量USDT-SWAP: {len(SYMS)}个")
    except Exception as e:
        print(f"[兜底] 拉取失败: {e}")

PAGES = 173       # 173页 × 100 = 17300根 ≈ 60天
PER_PAGE = 100
THREADS = 10
RATE_SLEEP = 0.15
TARGET_DAYS = 60

lock = threading.Lock()
session = requests.Session()
session.proxies = {'http': PROXY, 'https': PROXY}
session.headers.update({'User-Agent': 'quant-backtest/1.0', 'Accept': 'application/json'})

coin_cache = {}
cache_lock = threading.Lock()
last_flush = [time.time()]


def load_existing():
    """加载已有缓存, 返回 (candles_dict, 是否已有数据)"""
    if not os.path.exists(OUT):
        return {}, False
    try:
        with open(OUT, encoding='utf-8') as f:
            d = json.load(f)
        candles = d.get('candles', {})
        # 格式转换: 确保是 {sym: {ts:[], o:[], h:[], l:[], c:[]}}
        return candles, True
    except:
        return {}, False


def fetch_page(sym, after_ts):
    url = f"https://www.okx.com/api/v5/market/history-candles?instId={sym}&bar=5m&limit={PER_PAGE}"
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
        return [[int(row[0]), float(row[1]), float(row[2]), float(row[3]), float(row[4])] for row in data]
    except Exception:
        return None


def worker(sym):
    # 增量: 如果缓存已有该币, 从最新时间戳之后拉取
    existing = coin_cache.get(sym, {})
    existing_ts = existing.get('ts', [])
    if existing_ts:
        after_ts = str(existing_ts[-1])
        mode = '增量'
        # 增量模式: 只拉 5 页 (约 500 根, 覆盖新增部分)
        max_pages = 5
    else:
        after_ts = ''
        mode = '全量'
        max_pages = PAGES

    all_rows = []
    fetched_pages = 0
    fail_count = 0
    max_fail = 20
    backoff = 1.0
    while fetched_pages < max_pages and fail_count < max_fail:
        rows = fetch_page(sym, after_ts)
        if rows == '429':
            time.sleep(backoff)
            backoff = min(backoff * 2, 10)
            fail_count += 1
            continue
        if not rows:
            fail_count += 1
            time.sleep(0.5)
            continue
        backoff = 1.0
        fail_count = 0
        # 增量模式: 只保留新时间戳
        if mode == '增量' and existing_ts:
            new_rows = [r for r in rows if r[0] > existing_ts[-1]]
            if not new_rows:
                break  # 没有新数据
            all_rows.extend(new_rows)
        else:
            all_rows.extend(rows)
        after_ts = str(rows[-1][0])
        fetched_pages += 1
        time.sleep(RATE_SLEEP)
        if len(all_rows) >= max_pages * PER_PAGE:
            break

    if not all_rows and not existing_ts:
        return  # 新币且拉不到, 跳过

    # 合并新旧数据, 去重, 按时间排序
    if existing_ts:
        all_rows.extend([[t, o, h, l, c] for t, o, h, l, c in zip(
            existing_ts, existing.get('o', []), existing.get('h', []),
            existing.get('l', []), existing.get('c', []))])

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
        n_new = len(all_rows) if not existing_ts else len(uniq) - len(existing_ts)
        print(f"[{mode}] {sym} {len(uniq)}根 (+{max(0, n_new)}新)")


def main():
    global coin_cache
    existing_candles, has_cache = load_existing()
    coin_cache = existing_candles

    if has_cache:
        # 统计已有数据
        total_klines = sum(len(v.get('ts', [])) for v in coin_cache.values())
        print(f"加载缓存: {len(coin_cache)}币, {total_klines}根K线")
        # 检查最新时间
        latest_ts = 0
        for v in coin_cache.values():
            if v.get('ts'):
                latest_ts = max(latest_ts, v['ts'][-1])
        if latest_ts:
            from datetime import datetime
            age_hours = (time.time() * 1000 - latest_ts) / 3600000
            print(f"最新K线: {datetime.fromtimestamp(latest_ts/1000).strftime('%Y-%m-%d %H:%M')} ({age_hours:.1f}小时前)")

    print(f"\n开始拉取 {len(SYMS)}币 × {PAGES}页 = {PAGES*PER_PAGE}根5m (~{PAGES*PER_PAGE*5/1440:.0f}天)")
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
    print(f"\n完成! {len(coin_cache)}币 {total}根 用时{elapsed/60:.1f}分")


if __name__ == '__main__':
    main()
