#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
OI 因子批量回测 (今天出结果版)
用 OKX 历史接口: OI序列(硬限100条=8.3h) + K线(300条=25h)
重跑 "OI暴增/骤降 -> 做空/做多" 信号, 统计后续涨跌分布.

信号定义:
  OI暴增(>TH_UP%): 多头拥挤追涨 -> 做空赌回归(跌为正) / 做多接刀(跌为负)
  OI骤降(<-TH_DOWN%): 多头平仓/空头建仓 -> 做多赌反弹(涨为正) / 做空(涨为负)

对每个事件记录基准价, 跟踪 +30/+60/+120min(=6/12/24根5m) 后实际涨跌幅.
聚合所有币的所有事件, 出胜率+均值+中位.

用法:
  python oi_backtest_batch.py --test    # 单币验证
  python oi_backtest_batch.py            # 全市场批量(耗时~2-3分钟)
"""
import requests, json, time, sys, os
from datetime import datetime

PROXY = {"http": "http://127.0.0.1:7890", "https": "http://127.0.0.1:7890"}
BASE = "https://www.okx.com"

TH_UP = 8.0       # OI 暴增阈值(相对N根前)
TH_DOWN = -8.0    # OI 骤降阈值
LOOKBACK = 12     # 相对前 12 根 5m = 1小时前的 OI 算增幅(5m粒度相邻无跳变, 必须用跨窗口)
FWD_BARS = [6, 12, 24]  # 30/60/120 min (5m根数)

def get(path, retries=3):
    for _ in range(retries):
        try:
            r = requests.get(BASE + path, proxies=PROXY, timeout=10)
            return r.json()
        except Exception:
            time.sleep(0.5)
    return {"code": "-1", "data": [], "msg": "fail"}

def load_symbols():
    # 优先用本地缓存币列表(避免 instruments 接口慢/超时)
    cache = os.path.join(os.path.dirname(os.path.abspath(__file__)), "fixed_symbols.json")
    if os.path.exists(cache):
        try:
            import json
            with open(cache, "r", encoding="utf-8") as f:
                data = json.load(f)
                if isinstance(data, list) and data:
                    return [x for x in data if x.endswith("SWAP")]
        except Exception:
            pass
    d = get("/api/v5/public/instruments?instType=SWAP")
    return [x["instId"] for x in d.get("data", [])]

def oi_hist(sym):
    d = get(f"/api/v5/rubik/stat/contracts/open-interest-history?instId={sym}&period=5m&limit=100")
    if d.get("code") != "0" or not d.get("data"):
        return {}
    # 返回 [[ts, oi, oiCcy, oiUsd], ...]  ts降序
    out = {}
    for row in d["data"]:
        try:
            out[int(row[0])] = float(row[1])
        except (ValueError, IndexError, TypeError):
            pass
    return out

def kline(sym):
    d = get(f"/api/v5/market/history-candles?instId={sym}&bar=5m&limit=300")
    if d.get("code") != "0" or not d.get("data"):
        return {}
    # 返回 [[ts, o, h, l, c, vol, ...], ...] ts降序
    out = {}
    for row in d["data"]:
        try:
            out[int(row[0])] = float(row[4])  # close
        except (ValueError, IndexError, TypeError):
            pass
    return out

def run_backtest(syms):
    # 桶: tag -> {nbars: [pct_list]}
    buckets = {
        "OI暴增_做空(赌跌)": {b: [] for b in FWD_BARS},
        "OI暴增_做多(接刀)": {b: [] for b in FWD_BARS},
        "OI骤降_做多(赌涨)": {b: [] for b in FWD_BARS},
        "OI骤降_做空(赌跌)": {b: [] for b in FWD_BARS},
    }
    total_events = 0
    for si, sym in enumerate(syms):
        oi = oi_hist(sym)
        kl = kline(sym)
        if len(oi) < 10 or len(kl) < 30:
            continue
        # OI 按 ts 升序
        oi_ts = sorted(oi.keys())
        # 每个 OI 点找对应 K线收盘
        for idx, ts in enumerate(oi_ts):
            if idx < LOOKBACK:
                continue
            prev_oi = oi[oi_ts[idx-LOOKBACK]]
            cur_oi = oi[ts]
            if prev_oi <= 0:
                continue
            delta = (cur_oi / prev_oi - 1) * 100
            if delta < TH_UP and delta > TH_DOWN:
                continue  # 非暴增/骤降
            # 基准价 = 该 ts 的 K线收盘
            base = kl.get(ts)
            if base is None or base <= 0:
                # 找最近的前一个 K线 ts
                cand = [t for t in kl if t <= ts]
                if not cand:
                    continue
                base = kl[max(cand)]
            # 后续价: ts + nbars*5min
            event_bars = []
            for nb in FWD_BARS:
                fwd_ts = ts + nb * 5 * 60 * 1000
                fut = [t for t in kl if t >= fwd_ts]
                if not fut:
                    event_bars.append(None)
                else:
                    event_bars.append(kl[min(fut)])
            if all(b is None for b in event_bars):
                continue
            total_events += 1
            is_spike = delta > TH_UP
            for j, nb in enumerate(FWD_BARS):
                fp = event_bars[j]
                if fp is None:
                    continue
                pct = (fp / base - 1) * 100
                if is_spike:
                    buckets["OI暴增_做空(赌跌)"][nb].append(pct)
                    buckets["OI暴增_做多(接刀)"][nb].append(pct)
                else:
                    buckets["OI骤降_做多(赌涨)"][nb].append(pct)
                    buckets["OI骤降_做空(赌跌)"][nb].append(pct)
            time.sleep(0.03)  # 防 OKX 限频(447币×2接口无sleep会卡死)
        if (si + 1) % 50 == 0:
            print(f"  进度 {si+1}/{len(syms)} 币, 事件 {total_events}", flush=True)
    return buckets, total_events

def report(buckets, total_events):
    print(f"\n=== OI 因子批量回测 (窗口: OI历史100条≈8.3h + K线300条≈25h) ===")
    print(f"总事件数: {total_events}\n")
    print(f"{'信号':<18}{'窗口':>6} {'样本':>6} {'做空胜率%':>9} {'做多胜率%':>9} {'均涨跌%':>9} {'中位%':>8}")
    for tag in buckets:
        for nb in FWD_BARS:
            ps = buckets[tag][nb]
            if not ps:
                continue
            avg = sum(ps) / len(ps)
            med = sorted(ps)[len(ps)//2]
            if "做空" in tag:
                win = sum(1 for p in ps if p < 0)  # 跌=赚
            else:
                win = sum(1 for p in ps if p > 0)  # 涨=赚
            print(f"{tag:<18}{str(nb*5)+'m':>6} {len(ps):>6} {win/len(ps)*100:>8.1f} {100-win/len(ps)*100:>8.1f} {avg:>9.2f} {med:>8.2f}")
    print("\n解读: 做空胜率=事件后价格跌的比例(做空赚); 做多胜率=涨的比例.")
    print("若 OI暴增_做空 胜率>50% 且均涨跌<0 => OI暴增后做空有效(均值回归).")
    print("若 OI暴增_做多 胜率<50% => 印证'追涨接刀'不该做多.")

def main():
    if "--test" in sys.argv:
        syms = load_symbols()[:2]
        for s in syms:
            oi = oi_hist(s)
            kl = kline(s)
            print(f"{s}: OI条数={len(oi)} K线条数={len(kl)}")
            if oi:
                ts0 = min(oi)
                print(f"  OI样本: {oi[ts0]:.0f} @ {datetime.fromtimestamp(ts0/1000)}")
        return
    syms = load_symbols()
    print(f"批量回测 {len(syms)} 个 SWAP 合约...")
    buckets, total = run_backtest(syms)
    report(buckets, total)

if __name__ == "__main__":
    main()
