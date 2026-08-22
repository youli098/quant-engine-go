# -*- coding: utf-8 -*-
"""
OKX全币种5M历史数据拉取脚本（令牌桶限流版）
用法: python scripts/fetch_okx_full.py
"""

import json
import os
import sys
import time
import threading
from concurrent.futures import ThreadPoolExecutor, as_completed

try:
    import requests
except ImportError:
    print("缺少 requests: pip install requests")
    sys.exit(1)

HERE = os.path.dirname(os.path.abspath(__file__))
CFG = json.load(open(os.path.join(HERE, "..", "config.json"), encoding="utf-8"))
PROXY = {"http": CFG.get("proxy"), "https": CFG.get("proxy")} if CFG.get("proxy") else None
BASE = "https://www.okx.com"

# 令牌桶限流器（N秒R个请求）
class RateLimiter:
    def __init__(self, rate=12, period=1.0):
        """每秒rate个令牌"""
        self.rate = rate
        self.period = period
        self.tokens = rate
        self.last = time.monotonic()
        self.lock = threading.Lock()

    def acquire(self):
        while True:
            with self.lock:
                now = time.monotonic()
                elapsed = now - self.last
                self.tokens = min(self.rate, self.tokens + elapsed * self.rate / self.period)
                self.last = now
                if self.tokens >= 1:
                    self.tokens -= 1
                    return
            time.sleep(0.01)

_limiter = RateLimiter(rate=10, period=1.0)  # 10 req/s


def api_get(path, retry=4):
    """限流GET，自动重试"""
    for attempt in range(retry):
        _limiter.acquire()
        try:
            r = requests.get(BASE + path, proxies=PROXY, timeout=15)
            j = r.json()
            code = j.get("code")
            if code == "0":
                return j.get("data") or []
            if code == "50011":  # 限流
                time.sleep(0.5 * (attempt + 1))
                continue
            return []
        except Exception as e:
            time.sleep(0.3 * (attempt + 1))
    return []


def get_all_swap_symbols():
    """获取所有USDT-SWAP合约"""
    data = api_get("/api/v5/public/instruments?instType=SWAP&uly=USDT-USDT")
    if not data:
        data = api_get("/api/v5/public/instruments?instType=SWAP&uly=USDT")
    if not data:
        data = api_get("/api/v5/public/instruments?instType=SWAP")

    syms = []
    seen = set()
    for item in data:
        inst = item.get("instId", "")
        if "-USDT-SWAP" in inst and inst not in seen:
            if item.get("state") == "live":
                syms.append(inst)
                seen.add(inst)

    syms.sort()
    print(f"OKX USDT-SWAP: {len(syms)} 个币")
    return syms


def fetch_candles(symbol, target):
    """拉取单个币的5m数据，返回 {ts,o,h,l,c} 或 None"""
    # 拉最新300根
    rows = api_get(f"/api/v5/market/candles?instId={symbol}&bar=5m&limit=300")
    if not rows or len(rows) < 5:
        return None

    seen = {r[0]: r for r in rows}
    oldest = min(int(r[0]) for r in rows)

    # 分页往前拉
    max_pages = 200  # 安全上限：200页×100根=20000根
    for _ in range(max_pages):
        if len(seen) >= target:
            break
        page = api_get(f"/api/v5/market/history-candles?instId={symbol}&bar=5m&after={oldest}&limit=100")
        if not page:
            break
        before = len(seen)
        for r in page:
            seen[r[0]] = r
        new_oldest = min(int(r[0]) for r in page)
        if new_oldest == oldest:
            break
        oldest = new_oldest

    ordered = sorted(seen.values(), key=lambda r: int(r[0]))
    return {
        "ts": [int(r[0]) for r in ordered],
        "o": [float(r[1]) for r in ordered],
        "h": [float(r[2]) for r in ordered],
        "l": [float(r[3]) for r in ordered],
        "c": [float(r[4]) for r in ordered],
    }


def main():
    TARGET = 17280   # 60天
    MIN_CANDLES = 3500
    WORKERS = 10

    print(f"=== OKX全币种5m拉取 ===")
    print(f"目标{TARGET}根, 最小{MIN_CANDLES}, 并发{WORKERS}")

    symbols = get_all_swap_symbols()
    if not symbols:
        sys.exit(1)

    out_path = os.path.join(HERE, ".cache_5m_60d.json")
    candles = {}
    done = [0]
    lock = threading.Lock()

    def task(sym):
        return sym, fetch_candles(sym, TARGET)

    t0 = time.time()
    with ThreadPoolExecutor(max_workers=WORKERS) as ex:
        futures = [ex.submit(task, s) for s in symbols]
        for fut in as_completed(futures):
            sym, data = fut.result()
            with lock:
                done[0] += 1
                if data and len(data["c"]) >= MIN_CANDLES:
                    candles[sym] = data
                if done[0] % 20 == 0 or done[0] == len(symbols):
                    n = len(candles)
                    dt = time.time() - t0
                    eta = dt / done[0] * (len(symbols) - done[0])
                    print(f"  {done[0]}/{len(symbols)} 收{n}币 ({dt:.0f}s, 剩余~{eta:.0f}s)", flush=True)

    json.dump({"candles": candles, "bar": "5m", "ts": int(time.time())}, open(out_path, "w"))
    lens = sorted(len(v["c"]) for v in candles.values())
    print(f"\n完成: {out_path}")
    print(f"币种: {len(candles)}, K线中位: {lens[len(lens)//2] if lens else 0}")


if __name__ == "__main__":
    main()
