# -*- coding: utf-8 -*-
# 拉取 funding-rate-history 历史(每8h一期, 60天≈180期), 对齐现有155币回测宇宙.
# 走 curl 子进程(urllib 在代理下被 OKX 拒 400). 输出 .cache_funding_60d.json: {sym: [[ts_ms, rate], ...]}
import os, sys, json, time, subprocess
from concurrent.futures import ThreadPoolExecutor

_BASE = os.path.dirname(os.path.abspath(__file__))
PROXY = "http://127.0.0.1:7890"
CACHE_5M = os.path.join(_BASE, ".cache_5m_v.json")
OUT = os.path.join(_BASE, ".cache_funding_60d.json")
PAGES = 2
LIMIT = 100

def load_syms():
    d = json.load(open(CACHE_5M))['candles']
    return sorted([s for s in d if isinstance(d[s], dict) and 'c' in d[s]])

def curl_json(url):
    p = subprocess.run(["curl", "-s", "--max-time", "20", "-x", PROXY, url],
                      capture_output=True, text=True, timeout=40)
    if p.returncode != 0 or not p.stdout.strip():
        return None
    try:
        return json.loads(p.stdout)
    except Exception:
        return None

def fetch_one(sym):
    rows = []
    before = None
    for _ in range(PAGES):
        url = "https://www.okx.com/api/v5/public/funding-rate-history?instId=%s&limit=%d" % (sym, LIMIT)
        if before:
            url += "&before=%d" % before
        j = curl_json(url)
        if not j or j.get("code") != "0":
            break
        data = j.get("data", [])
        if not data:
            break
        for x in data:
            rows.append([int(x["fundingTime"]), float(x["fundingRate"])])
        before = int(data[-1]["fundingTime"])
        if len(rows) >= 180:
            break
    rows.sort()
    return sym, rows

def main():
    syms = load_syms()
    print("币数=%d  拉 funding(curl, 每8h一期, %d页/币)" % (len(syms), PAGES), flush=True)
    out = {}
    t0 = time.time()
    with ThreadPoolExecutor(max_workers=8) as ex:
        for i, (sym, rows) in enumerate(ex.map(fetch_one, syms)):
            out[sym] = rows
            if (i+1) % 30 == 0:
                print("  %d/%d  已用%.1fs" % (i+1, len(syms), time.time()-t0), flush=True)
    json.dump(out, open(OUT, "w"))
    tot = sum(len(v) for v in out.values())
    print("完成: %d币 共%d条费率记录 -> %s (%.1fs)" % (len(out), tot, OUT, time.time()-t0), flush=True)

if __name__ == "__main__":
    main()
