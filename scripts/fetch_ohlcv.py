"""统一 K 线拉取器：保留成交量 + 支持多周期 + 可续传。

相比旧的 fetch_5m_big.py 的三个关键差异：
  1. 保留成交量 —— 旧脚本只取 row[0:5] 把 vol/volCcyQuote 丢了，
     导致量价类策略（放量突破、量价背离）压根无法回测。
     这里存 volCcyQuote（USDT 成交额），跨币可比，不受 ctVal 影响。
  2. 过滤未收盘 bar —— OKX 返回的 confirm=0 表示该 bar 还在形成中，
     它的 close/high/low 都会继续变。回测用它等于读未来数据。
  3. 可续传 —— 已在缓存里且根数达标的币直接跳过，中断后重跑不浪费配额。

用法:
    python fetch_ohlcv.py --bar 15m --pages 87        # 15m × 8700根 ≈ 90天
    python fetch_ohlcv.py --bar 5m  --pages 87        # 5m  × 8700根 ≈ 30天
    python fetch_ohlcv.py --bar 15m --bench 10        # 先测 10 币估算总耗时

OKX history-candles 限流：20次/2秒/IP。这里用令牌桶控在 ~14 req/s，
配合 429 指数退避；线程数默认 24（受限流约束，再高也没用）。
"""
import argparse
import json
import os
import sys
import threading
import time
from collections import deque

import requests

HERE = os.path.dirname(os.path.abspath(__file__))
PROXY = "http://127.0.0.1:7890"
PER_PAGE = 100

# ── 令牌桶：全局限速，所有线程共用 ──
# OKX history-candles 官方限流 20次/2秒/IP = 10 req/s 硬上限，无法突破。
# 实测设 14 会持续 429（8币拉了 248 次 429），退避反而拖慢总吞吐。
# 设 9.0 留一点余量：实测有效吞吐 ~9 页/s，429 接近 0。
_bucket_lock = threading.Lock()
_stamps = deque()
RATE_PER_SEC = 9.0


def throttle():
    """阻塞到可以安全发下一个请求。"""
    while True:
        with _bucket_lock:
            now = time.time()
            while _stamps and now - _stamps[0] > 1.0:
                _stamps.popleft()
            if len(_stamps) < RATE_PER_SEC:
                _stamps.append(now)
                return
            wait = 1.0 - (now - _stamps[0])
        time.sleep(max(wait, 0.01))


session = requests.Session()
session.proxies = {"http": PROXY, "https": PROXY}
session.headers.update({"User-Agent": "quant-backtest/1.0", "Accept": "application/json"})

cache = {}
cache_lock = threading.Lock()
stats = {"pages": 0, "429": 0, "err": 0, "done": 0}
stats_lock = threading.Lock()
last_flush = [time.time()]


def fetch_page(sym, bar, after_ts):
    """一页 100 根。返回 [[ts,o,h,l,c,volUSDT], ...] 或 '429' / None。"""
    url = (f"https://www.okx.com/api/v5/market/history-candles"
           f"?instId={sym}&bar={bar}&limit={PER_PAGE}")
    if after_ts:
        url += f"&after={after_ts}"
    throttle()
    try:
        r = session.get(url, timeout=12)
        if r.status_code == 429:
            return "429"
        if r.status_code != 200:
            return None
        j = r.json()
        if j.get("code") != "0":
            return None
        out = []
        for row in j.get("data", []):
            # row = [ts, o, h, l, c, vol(张), volCcy(币), volCcyQuote(USDT), confirm]
            if len(row) >= 9 and row[8] != "1":
                continue                      # 未收盘，丢弃（否则读到未来数据）
            out.append([int(row[0]), float(row[1]), float(row[2]),
                        float(row[3]), float(row[4]),
                        float(row[7]) if len(row) > 7 and row[7] else 0.0])
        return out
    except Exception:
        return None


def dedup_sort(rows):
    """按 ts 去重并升序。翻页时 after 边界那根会重复出现，必须去掉。"""
    seen = set()
    out = []
    for r in sorted(rows, key=lambda x: x[0]):
        if r[0] not in seen:
            seen.add(r[0])
            out.append(r)
    return out


def worker(sym, bar, pages, out_path):
    rows = []
    after = ""
    got_pages = 0
    fails = 0
    backoff = 0.5
    while got_pages < pages and fails < 12:
        page = fetch_page(sym, bar, after)
        if page == "429":
            with stats_lock:
                stats["429"] += 1
            time.sleep(backoff)
            backoff = min(backoff * 2, 8)
            continue
        if page is None:
            fails += 1
            with stats_lock:
                stats["err"] += 1
            time.sleep(0.3)
            continue
        if not page:
            break                             # 没有更早数据了
        backoff = 0.5
        fails = 0
        rows.extend(page)
        after = str(page[-1][0])
        got_pages += 1
        with stats_lock:
            stats["pages"] += 1

    uniq = dedup_sort(rows)
    if uniq:
        with cache_lock:
            cache[sym] = {
                "ts": [r[0] for r in uniq], "o": [r[1] for r in uniq],
                "h": [r[2] for r in uniq], "l": [r[3] for r in uniq],
                "c": [r[4] for r in uniq], "v": [r[5] for r in uniq],
            }
            if time.time() - last_flush[0] > 20:
                flush(out_path)
                last_flush[0] = time.time()
    with stats_lock:
        stats["done"] += 1


def flush(path):
    """原子写入。Windows 下 os.replace 会在目标被其他进程打开时抛 WinError 5，
    所以带重试；仍失败就保留 .tmp 并告警，绝不静默丢数据。"""
    tmp = f"{path}.{os.getpid()}.tmp"
    with open(tmp, "w") as f:
        json.dump({"candles": cache}, f)
    for i in range(5):
        try:
            os.replace(tmp, path)
            return
        except OSError as e:
            if i == 4:
                print(f"  [警告] 落盘失败({e.__class__.__name__})，数据留在 {tmp}", flush=True)
                return
            time.sleep(0.5 * (i + 1))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bar", default="15m", help="1m / 5m / 15m / 1H / 4H")
    ap.add_argument("--pages", type=int, default=87, help="页数 × 100 = 根数")
    ap.add_argument("--coins", type=int, default=410)
    ap.add_argument("--threads", type=int, default=24)
    ap.add_argument("--bench", type=int, default=0, help="只跑 N 币做基准测速")
    ap.add_argument("--out", default="", help="输出路径（默认 .cache_{bar}_v.json）")
    a = ap.parse_args()

    syms_file = os.path.join(HERE, "fixed_symbols.json")
    all_syms = json.load(open(syms_file)) if os.path.exists(syms_file) else []
    syms = [s for s in all_syms if s.endswith("SWAP")][:a.coins]
    out_path = a.out or os.path.join(HERE, f".cache_{a.bar}_v.json")

    # 续传：已达标的币跳过
    if os.path.exists(out_path):
        try:
            old = json.load(open(out_path, encoding="utf-8")).get("candles", {})
            need = a.pages * PER_PAGE * 0.9
            cache.update({k: v for k, v in old.items() if len(v.get("c", [])) >= need})
            syms = [s for s in syms if s not in cache]
            print(f"续传：已有 {len(cache)} 币达标，还需拉 {len(syms)} 币")
        except Exception:
            pass

    if a.bench:
        syms = syms[:a.bench]

    bar_min = {"1m": 1, "5m": 5, "15m": 15, "1H": 60, "4H": 240}.get(a.bar, 5)
    days = a.pages * PER_PAGE * bar_min / 1440
    print(f"拉取 {len(syms)} 币 × {a.pages}页 = {a.pages * PER_PAGE}根 {a.bar} "
          f"(~{days:.0f}天) · {a.threads} 线程 · 限速 {RATE_PER_SEC:.0f} req/s")
    if not syms:
        print("无需拉取")
        return 0

    t0 = time.time()
    sem = threading.Semaphore(a.threads)
    threads = []

    def run(s):
        sem.acquire()
        try:
            worker(s, a.bar, a.pages, out_path)
        finally:
            sem.release()

    for sym in syms:
        t = threading.Thread(target=run, args=(sym,), daemon=True)
        t.start()
        threads.append(t)

    # 进度打印
    total = len(syms)
    while any(t.is_alive() for t in threads):
        time.sleep(10)
        with stats_lock:
            d, p, e, r429 = stats["done"], stats["pages"], stats["err"], stats["429"]
        el = time.time() - t0
        rate = p / el if el > 0 else 0
        eta = (total - d) * (el / d) / 60 if d else 0
        print(f"  [{el / 60:5.1f}分] {d}/{total}币  {p}页  {rate:.1f}页/s  "
              f"429×{r429} 错误×{e}  ETA {eta:.0f}分", flush=True)

    for t in threads:
        t.join()
    with cache_lock:                          # 与 worker 内的落盘互斥
        flush(out_path)

    el = time.time() - t0
    bars = sum(len(v["c"]) for v in cache.values())
    with_vol = sum(1 for v in cache.values() if any(x > 0 for x in v["v"][:50]))
    print(f"\n完成: {len(cache)}币 {bars:,}根 用时{el / 60:.1f}分 → {os.path.basename(out_path)}")
    print(f"  有成交量数据的币: {with_vol}/{len(cache)}")
    if a.bench:
        per_coin = el / max(len(syms), 1)
        print(f"\n基准: {per_coin:.1f}s/币 → 410币预计 {per_coin * 410 / 60:.0f}分")
    return 0


if __name__ == "__main__":
    sys.exit(main())
