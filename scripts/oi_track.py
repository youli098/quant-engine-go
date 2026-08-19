#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
OI/多空比 因子离线跟踪回测器 (测量期专用, 零资金风险)
不启动引擎/不开仓/不写trades.db, 纯拉 OKX 公开 API。

原理(快照法, 非历史K线重跑):
  每轮拉全市场 SWAP 的 OI(持仓量) + lsr(多空比) + 当前价格。
  算 OI 较上一轮增幅, 标记 OI暴增(>TH_UP%) / OI骤降(<TH_DOWN%)。
  标记瞬间记录基准价, 跟踪未来 30/60/120 分钟该币实际涨跌幅。
  跑数天后统计:
    - OI暴增后做空(赌回归): 30/60/120min 后价格跌幅分布 + 胜率
    - OI暴增后做多(追涨):   同上涨幅分布
    - OI骤降后做多:          同理
    - lsr 极端(>LSDR / <LSDL) 后的方向性

用法:
  python oi_track.py --test        # 单币验证 API + 代理 + 字段(几秒退出)
  python oi_track.py               # 后台持续采集(每~60s一轮, 写 CSV + 跟踪结果)
  python oi_track.py --report      # 不采集, 直接读已有 CSV 出统计报告
"""
import requests, json, time, csv, sys, os
from datetime import datetime

PROXY = {"http": "http://127.0.0.1:7890", "https": "http://127.0.0.1:7890"}
BASE = "https://www.okx.com"
OUT_DIR = os.path.dirname(os.path.abspath(__file__))
OI_CSV = os.path.join(OUT_DIR, "oi_track_snapshot.csv")
RESULT_CSV = os.path.join(OUT_DIR, "oi_track_result.csv")

TH_UP = 8.0      # OI 增幅>8% 标记暴增
TH_DOWN = -8.0   # OI 增幅<-8% 标记骤降
LSDR = 1.5       # 多空比>1.5 多头拥挤
LSDL = 0.67      # 多空比<0.67 空头拥挤
ROUND_SLEEP = 1.0  # 每轮间隔(秒), 避免限频
TRACK_MINS = [30, 60, 120]  # 跟踪窗口(分钟)

def get(path, retries=3):
    for _ in range(retries):
        try:
            r = requests.get(BASE + path, proxies=PROXY, timeout=10)
            return r.json()
        except Exception as e:
            time.sleep(0.5)
    return {"code": "-1", "data": [], "msg": "all retries failed"}

def load_symbols():
    d = get("/api/v5/public/instruments?instType=SWAP")
    return [x["instId"] for x in d.get("data", [])]

def oi_of(sym):
    """返回 (oi, ts_ms) 或 None。open-interest 接口直接传 instId"""
    d = get(f"/api/v5/public/open-interest?instType=SWAP&instId={sym}")
    if d.get("code") != "0" or not d.get("data"):
        return None
    x = d["data"][0]
    return float(x["oi"]), int(x["ts"])

def lsr_of(sym):
    """多空比 API 用 ccy 参数"""
    ccy = sym.split("-")[0]
    d = get(f"/api/v5/rubik/stat/contracts/long-short-account-ratio?ccy={ccy}&period=5m")
    if d.get("code") != "0" or not d.get("data"):
        return None
    # 返回 [[ts, ratio], ...], 取最新一条
    arr = d["data"]
    try:
        return float(arr[0][1])
    except (IndexError, ValueError, TypeError):
        return None

def price_of(sym):
    d = get(f"/api/v5/market/ticker?instId={sym}")
    if d.get("code") != "0" or not d.get("data"):
        return None
    return float(d["data"][0]["last"])

def write_snapshot(rows):
    with open(OI_CSV, "a", newline="", encoding="utf-8") as f:
        w = csv.writer(f)
        for r in rows:
            w.writerow(r)

def load_last_oi(sym):
    """从 CSV 读上一轮该币 OI(最后一行)"""
    if not os.path.exists(OI_CSV):
        return None
    last = None
    with open(OI_CSV, "r", encoding="utf-8") as f:
        for row in csv.reader(f):
            if len(row) >= 6 and row[0] == sym:
                last = row
    if last is None:
        return None
    try:
        return float(last[3]), int(last[1])
    except (ValueError, IndexError):
        return None

def append_result(sym, tag, base_price, ts):
    """标记一个事件, 写入待跟踪队列(CSV)"""
    with open(RESULT_CSV, "a", newline="", encoding="utf-8") as f:
        w = csv.writer(f)
        w.writerow([sym, tag, base_price, ts] + ["" for _ in TRACK_MINS])

def update_results(prices_now):
    """用当前价格回填已标记但未完成的跟踪事件"""
    if not os.path.exists(RESULT_CSV):
        return 0
    rows = []
    with open(RESULT_CSV, "r", encoding="utf-8") as f:
        rows = list(csv.reader(f))
    changed = 0
    for i, row in enumerate(rows):
        if len(row) < 4:
            continue
        sym, tag, base_s, ts_s = row[0], row[1], row[2], row[3]
        if not base_s or base_s == "None":
            continue
        base = float(base_s)
        ts = int(ts_s)
        now_p = prices_now.get(sym)
        if now_p is None:
            continue
        for j, m in enumerate(TRACK_MINS):
            col = 4 + j
            if col < len(row) and row[col]:
                continue  # 已填
            if time.time() * 1000 - ts >= m * 60 * 1000:
                pct = (now_p / base - 1) * 100
                row[col] = f"{pct:.2f}"
                changed += 1
    if changed:
        with open(RESULT_CSV, "w", newline="", encoding="utf-8") as f:
            csv.writer(f).writerows(rows)
    return changed

def report():
    if not os.path.exists(RESULT_CSV):
        print("无结果文件")
        return
    rows = list(csv.reader(open(RESULT_CSV, encoding="utf-8")))
    buckets = {}  # tag -> {window: [pcts]}
    for row in rows:
        if len(row) < 4:
            continue
        tag = row[1]
        for j, m in enumerate(TRACK_MINS):
            col = 4 + j
            if col < len(row) and row[col]:
                try:
                    p = float(row[col])
                except ValueError:
                    continue
                buckets.setdefault(tag, {}).setdefault(m, []).append(p)
    print(f"{'标签':<16}{'窗口':>6} {'样本':>6} {'胜率%':>7} {'均涨跌%':>9} {'中位%':>9}")
    for tag in sorted(buckets):
        for m in TRACK_MINS:
            ps = buckets[tag].get(m, [])
            if not ps:
                continue
            win = sum(1 for p in ps if (p > 0) == (tag.endswith("多") or "做多" in tag))
            # 胜率定义: 做空标签=>跌为正(赚); 做多标签=>涨为正
            if "做空" in tag or "空" in tag:
                win = sum(1 for p in ps if p < 0)
                direction = "做空赚(跌)"
            else:
                win = sum(1 for p in ps if p > 0)
                direction = "做多赚(涨)"
            avg = sum(ps) / len(ps)
            med = sorted(ps)[len(ps) // 2]
            print(f"{tag:<16}{str(m)+'m':>6} {len(ps):>6} {win/len(ps)*100:>6.1f} {avg:>9.2f} {med:>9.2f}")
    print("\n说明: 做空标签=价格跌为正期望; 做多标签=价格涨为正期望")

def main():
    if "--report" in sys.argv:
        report()
        return
    if "--test" in sys.argv:
        syms = load_symbols()[:3]
        for s in syms:
            oi = oi_of(s); lsr = lsr_of(s); px = price_of(s)
            print(f"{s}: oi={oi} lsr={lsr} price={px}")
        return
    syms = load_symbols()
    print(f"监控 {len(syms)} 个 SWAP 合约, 每 {ROUND_SLEEP}s 一轮")
    # 写 CSV 头
    if not os.path.exists(OI_CSV):
        with open(OI_CSV, "w", newline="", encoding="utf-8") as f:
            csv.writer(f).writerow(["symbol", "ts", "price", "oi", "lsr", "oi_delta%"])
    if not os.path.exists(RESULT_CSV):
        with open(RESULT_CSV, "w", newline="", encoding="utf-8") as f:
            csv.writer(f).writerow(["symbol", "tag", "base_price", "ts"] + [f"{m}min_pct" for m in TRACK_MINS])
    while True:
        t0 = time.time()
        prices = {}
        snap_rows = []
        for sym in syms:
            oi = oi_of(sym); px = price_of(sym); lsr = lsr_of(sym)
            if oi is None or px is None:
                time.sleep(0.05)
                continue
            prices[sym] = px
            prev = load_last_oi(sym)
            delta = (oi / prev[0] - 1) * 100 if prev else 0.0
            snap_rows.append([sym, int(time.time()*1000), px, oi, lsr if lsr else 0, f"{delta:.2f}"])
            # 标记事件
            if prev and abs(delta) >= 8.0:
                tag = f"OI暴增做空" if delta > 0 else "OI骤降做多"
                append_result(sym, tag, px, int(time.time()*1000))
            if lsr and (lsr > LSDR or lsr < LSDL):
                tag = f"lsr多头拥挤做空" if lsr > LSDR else "lsr空头拥挤做多"
                append_result(sym, tag, px, int(time.time()*1000))
            time.sleep(0.05)
        write_snapshot(snap_rows)
        update_results(prices)
        print(f"[{datetime.now().strftime('%H:%M:%S')}] 本轮 {len(snap_rows)} 币, 耗时 {time.time()-t0:.1f}s", flush=True)
        elapsed = time.time() - t0
        if elapsed < ROUND_SLEEP:
            time.sleep(ROUND_SLEEP - elapsed)

if __name__ == "__main__":
    main()
