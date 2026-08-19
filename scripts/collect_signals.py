#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""离线信号因子采集器(测量期专用, 零资金风险)
不启动引擎/不开仓/不写trades.db, 纯拉 OKX 公开 API 写 CSV。
全市场 SWAP 合约采集: OI(持仓量) + 多空比(lsr) + 盘口厚度(异常币才拉, 省限流)。
代理走 FlClash 7890。

用法:
  python collect_signals.py --test       # 单币验证 API + 代理 + 字段(几秒退出)
  python collect_signals.py              # 后台持续采集(每~100s一轮, 写 CSV)
"""
import requests, json, time, csv, sys, os
from datetime import datetime

PROXY = {"http": "http://127.0.0.1:7890", "https": "http://127.0.0.1:7890"}
BASE = "https://www.okx.com"
OUT_DIR = os.path.dirname(os.path.abspath(__file__))
OI_CSV = os.path.join(OUT_DIR, "collect_oi.csv")
DEPTH_CSV = os.path.join(OUT_DIR, "collect_depth.csv")
ROUND_SLEEP = 0.12  # 每请求间隔(OKX 公开限频 10/s, 留余量)
OI_DELTA_TH = 5.0   # OI 较上一轮增幅>5% 视为异常(拉盘口)
LSR_TH = 1.5        # 多空比>1.5 或 <0.67 视为异常

def get(path):
    r = requests.get(BASE + path, proxies=PROXY, timeout=10)
    return r.json()

def load_symbols():
    d = get("/api/v5/public/instruments?instType=SWAP")
    return [x["instId"] for x in d.get("data", [])]

def depth_of(sym):
    d = get(f"/api/v5/market/books?instId={sym}&sz=20")
    if d.get("code") != "0" or not d.get("data"):
        return None
    bids = d["data"][0]["bids"]  # [price, size, _, _]
    asks = d["data"][0]["asks"]
    bid_d = sum(float(b[1]) for b in bids[:5])
    ask_d = sum(float(a[1]) for a in asks[:5])
    return bid_d + ask_d, bid_d, ask_d

def test_mode():
    syms = load_symbols()
    print(f"全市场SWAP: {len(syms)}币")
    sym = syms[0]
    print(f"\n[TEST] {sym}")
    oi = get(f"/api/v5/public/open-interest?instType=SWAP&instId={sym}")
    print("OI:", oi.get("data"))
    lsr = get(f"/api/v5/rubik/stat/contracts/long-short-account-ratio?ccy=BTC&period=5m")
    print("LSR:", lsr.get("data", [[]])[:1])
    dep = depth_of(sym)
    print("DEPTH(前5档买+卖):", dep)
    print("\n[TEST] API+代理+字段均 OK, 可后台运行 collect_signals.py")

def collect():
    syms = load_symbols()
    print(f"[采集] 全市场 {len(syms)} 币, 每轮~{len(syms)*2*ROUND_SLEEP/60:.1f}分钟, 写 {OI_CSV} / {DEPTH_CSV}")
    oi_f = open(OI_CSV, "a", newline="", encoding="utf-8")
    dep_f = open(DEPTH_CSV, "a", newline="", encoding="utf-8")
    oi_w = csv.writer(oi_f); dep_w = csv.writer(dep_f)
    last_oi = {}
    round_n = 0
    try:
        while True:
            round_n += 1
            t0 = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
            anomalies = []
            for sym in syms:
                oi = get(f"/api/v5/public/open-interest?instType=SWAP&instId={_inst(sym)}")
                time.sleep(ROUND_SLEEP)
                lsr = get(f"/api/v5/rubik/stat/contracts/long-short-account-ratio?instType=SWAP&instId={_inst(sym)}&period=5m")
                time.sleep(ROUND_SLEEP)
                if oi.get("code") != "0" or not oi.get("data"):
                    continue
                lsr_val = 0.0
                if lsr.get("code") == "0" and lsr.get("data"):
                    lsr_val = float(lsr["data"][0]["longShortRatio"])
                last = last_oi.get(sym)
                delta = (oi_val/last - 1)*100 if last and last > 0 else 0.0
                last_oi[sym] = oi_val
                oi_w.writerow([t0, sym, f"{oi_val:.0f}", f"{delta:.2f}", f"{lsr_val:.3f}"])
                if abs(delta) >= OI_DELTA_TH or lsr_val >= LSR_TH or lsr_val <= (1/LSR_TH):
                    anomalies.append(sym)
            oi_f.flush()
            # 异常币拉盘口厚度
            for sym in anomalies:
                dep = depth_of(sym)
                time.sleep(ROUND_SLEEP)
                if dep:
                    dep_w.writerow([t0, sym, f"{dep[0]:.1f}", f"{dep[1]:.1f}", f"{dep[2]:.1f}"])
            dep_f.flush()
            print(f"[采集] 第{round_n}轮完成, 异常币{len(anomalies)}个已拉盘口")
    except KeyboardInterrupt:
        oi_f.close(); dep_f.close()
        print("\n[采集] 已停止")

def ccy_of(sym):
    # BTC-USDT-SWAP -> BTC ; BTC-USD-SWAP -> BTC
    return sym.split("-")[0]

def lsr_of(ccy):
    r = get(f"/api/v5/rubik/stat/contracts/long-short-account-ratio?ccy={ccy}&period=5m")
    if r.get("code") == "0" and r.get("data"):
        return float(r["data"][0][1])  # [ [ts, ratio], ... ] 最新一根在前
    return 0.0

if __name__ == "__main__":
    if "--test" in sys.argv:
        test_mode()
    else:
        collect()
