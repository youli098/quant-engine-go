#!/usr/bin/env python3
# 拉取157币的OI日线(1D周期, 覆盖~100天), 存 .cache_oi_daily.json
# OKX rubik接口: /api/v5/rubik/stat/contracts/open-interest-history?instId=X&period=1D
# 硬限100条/次, 1D周期=100天够用。走代理127.0.0.1:7890。
import json, subprocess, sys, time, os

PROXY = "http://127.0.0.1:7890"
SRC = "scripts/.cache_funding_60d.json"  # 复用157币列表
OUT = "scripts/.cache_oi_daily.json"

def load_syms():
    d = json.load(open(SRC))
    return list(d.keys())

def fetch_oi(sym):
    url = f"https://www.okx.com/api/v5/rubik/stat/contracts/open-interest-history?instId={sym}&period=1D"
    try:
        out = subprocess.run(["curl","-s","--max-time","25","-x",PROXY,url],
                             capture_output=True, text=True, timeout=30)
        d = json.loads(out.stdout)
        if d.get("code") != "0":
            return None
        data = d.get("data", [])
        # 数据格式: [ts_ms, oi_contracts, oi_contracts_str, oi_usd]
        arr = [[int(p[0]), float(p[1])] for p in data]
        return arr
    except Exception as e:
        print(f"  ERR {sym}: {e}")
        return None

def main():
    syms = load_syms()
    print(f"目标币数: {len(syms)}")
    result = {}
    done = 0
    for i, sym in enumerate(syms):
        arr = fetch_oi(sym)
        if arr:
            result[sym] = arr
            done += 1
        if (i+1) % 20 == 0 or i == len(syms)-1:
            print(f"  [{i+1}/{len(syms)}] 成功 {done}")
        time.sleep(0.15)  # 限流保护
    json.dump(result, open(OUT, "w"))
    print(f"完成: {done}/{len(syms)} 币, 存 {OUT}")

if __name__ == "__main__":
    main()
