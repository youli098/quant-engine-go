#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""一次性全市场快照 + trades.db 交叉分析 (今天出结果, 并发提速)
1. 并发拉全市场 447 SWAP 币: 盘口厚度(前5档买+卖) + OI + lsr(多空比)
2. 读 trades.db 已平仓单, 按 symbol 聚合盈亏
3. 交叉: 亏损单 vs 盈利单 的 盘口厚度/OI/lsr 分布差异
"""
import requests, sqlite3, time, os
from concurrent.futures import ThreadPoolExecutor, as_completed
from collections import defaultdict

PROXY = {"http": "http://127.0.0.1:7890", "https": "http://127.0.0.1:7890"}
BASE = "https://www.okx.com"
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DB = os.path.join(ROOT, "trades.db")

def get(path):
    try:
        r = requests.get(BASE + path, proxies=PROXY, timeout=8)
        return r.json()
    except:
        return {}

def fetch(sym):
    ccy = sym.split("-")[0]
    # 盘口
    try:
        d = get(f"/api/v5/market/books?instId={sym}&sz=20")
        if d.get("code") == "0" and d.get("data"):
            bids = d["data"][0]["bids"]; asks = d["data"][0]["asks"]
            depth = sum(float(b[1]) for b in bids[:5]) + sum(float(a[1]) for a in asks[:5])
        else:
            depth = -1.0
    except:
        depth = -1.0
    # OI
    try:
        oi = get(f"/api/v5/public/open-interest?instType=SWAP&instId={sym}")
        oi_val = float(oi["data"][0]["oi"]) if oi.get("code")=="0" and oi.get("data") else -1.0
    except:
        oi_val = -1.0
    # lsr
    try:
        ls = get(f"/api/v5/rubik/stat/contracts/long-short-account-ratio?ccy={ccy}&period=5m")
        lsr = float(ls["data"][0][1]) if ls.get("code")=="0" and ls.get("data") else -1.0
    except:
        lsr = -1.0
    return sym, (depth, oi_val, lsr)

def main():
    t0 = time.time()
    print("[1/3] 拉全市场 SWAP 列表...", flush=True)
    inst = get("/api/v5/public/instruments?instType=SWAP")
    syms = [x["instId"] for x in inst.get("data", [])]
    print(f"  {len(syms)} 币", flush=True)

    print("[2/3] 并发拉盘口厚度 + OI + lsr 快照(20线程)...", flush=True)
    snap = {}
    n_ok = 0
    with ThreadPoolExecutor(max_workers=20) as ex:
        futs = [ex.submit(fetch, s) for s in syms]
        done = 0
        for f in as_completed(futs):
            sym, v = f.result()
            snap[sym] = v
            if v[0] >= 0: n_ok += 1
            done += 1
            if done % 100 == 0:
                print(f"  {done}/{len(syms)} ...", flush=True)
    print(f"  快照完成: {n_ok} 币有盘口数据, 耗时 {time.time()-t0:.0f}s", flush=True)

    print("[3/3] 读 trades.db 交叉分析...", flush=True)
    if not os.path.exists(DB):
        print(f"  trades.db 不存在: {DB}"); return
    con = sqlite3.connect(DB); cur = con.cursor()
    cols = [r[1] for r in cur.execute("PRAGMA table_info(trades)")]
    print(f"  trades 列: {cols}", flush=True)
    sym_col = "symbol" if "symbol" in cols else cols[1]
    pnl_col = "pnl" if "pnl" in cols else ("pnl_pct" if "pnl_pct" in cols else None)
    if not pnl_col:
        print("  找不到盈亏列, 退出"); return
    rows = cur.execute(f"SELECT {sym_col}, {pnl_col} FROM trades WHERE {pnl_col} IS NOT NULL").fetchall()
    con.close()
    print(f"  已平仓 {len(rows)} 笔", flush=True)

    agg = defaultdict(lambda: [0.0, 0, 0])
    for sym, pnl in rows:
        try: p = float(pnl)
        except: continue
        agg[sym][0] += p
        if p > 0: agg[sym][1] += 1
        else: agg[sym][2] += 1

    loss_syms = [s for s in agg if agg[s][0] < 0 and s in snap and snap[s][0] >= 0]
    win_syms  = [s for s in agg if agg[s][0] > 0 and s in snap and snap[s][0] >= 0]
    print(f"\n  可交叉 symbol: 亏损 {len(loss_syms)} / 盈利 {len(win_syms)}", flush=True)

    def stat(lst, idx):
        vals = [snap[s][idx] for s in lst if snap[s][idx] > 0]
        if not vals: return (0,0,0,0)
        vals.sort(); n=len(vals); mean=sum(vals)/n
        return (n, mean, vals[n//2], vals[max(0,n//10)])

    print(f"\n{'维度':>10} | {'亏损均值':>12} | {'亏损中位':>12} | {'盈利均值':>12} | {'盈利中位':>12}")
    for name, idx in [("盘口厚度",0), ("OI",1), ("多空比",2)]:
        ln,lm,lmed,_ = stat(loss_syms, idx)
        wn,wm,wmed,_ = stat(win_syms, idx)
        print(f"{name:>10} | {lm:>12.2f} | {lmed:>12.2f} | {wm:>12.2f} | {wmed:>12.2f}")

    loss_sorted = sorted(loss_syms, key=lambda s: snap[s][0])[:10]
    print(f"\n  亏损单中盘口最薄的10个币:")
    for s in loss_sorted:
        d, oi, lsr = snap[s]
        net, w, l = agg[s]
        print(f"    {s:22} 厚度={d:8.1f} OI={oi:12.0f} lsr={lsr:.2f} 净盈亏={net:+.2f}({w}胜/{l}负)")

if __name__ == "__main__":
    main()
