# -*- coding: utf-8 -*-
"""分析当前判据回测CSV，量化信号质量。

读 backtest_*.csv（当前 signal.go 判据 + ATR自适应SL/TP 的回测结果），
输出：总览、做多/做空对比、出场原因分布、三段Walk-Forward PF、门槛分组胜率。
"""
import csv
import os
import sys
from collections import defaultdict

import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
# 默认分析最大的那个CSV
DEFAULT = os.path.normpath(os.path.join(HERE, "..", "backtest_20260802_065416.csv"))
COST = 0.0909  # taker往返手续费% (signal.go注释)


def load(path):
    rows = []
    with open(path, encoding="utf-8") as f:
        r = csv.DictReader(f)
        for x in r:
            try:
                rows.append({
                    "sym": x["Symbol"],
                    "dir": x["Direction"],
                    "reason": x["Reason"],
                    "sl": float(x["SLPct"]),
                    "tp": float(x["TPPct"]),
                    "pnl": float(x["PnLPct"]),
                    "ts": int(x["EntryTs"]),
                })
            except (ValueError, KeyError):
                continue
    return rows


def metrics(pnls):
    pnls = np.asarray(pnls, float)
    n = len(pnls)
    if n == 0:
        return {"n": 0, "wr": 0, "avg": 0, "pf": 0, "sum": 0}
    wins = pnls[pnls > 0]
    losses = pnls[pnls < 0]
    gross_w = wins.sum()
    gross_l = -losses.sum()
    pf = gross_w / gross_l if gross_l > 0 else float("inf")
    return {
        "n": n,
        "wr": (len(wins) / n * 100) if n else 0,
        "avg": pnls.mean(),
        "pf": pf,
        "sum": pnls.sum(),
    }


def show(title, m):
    if m["n"] == 0:
        print(f"  {title:<18}无数据")
        return
    print(f"  {title:<18}笔数{m['n']:>6}  胜率{m['wr']:>5.1f}%  均值{m['avg']:+.3f}%  "
          f"PF{m['pf']:>5.2f}  总PnL{m['sum']:+.1f}%")


def main():
    path = sys.argv[1] if len(sys.argv) > 1 else DEFAULT
    if not os.path.exists(path):
        print(f"CSV不存在: {path}")
        return
    rows = load(path)
    print(f"分析: {os.path.basename(path)}  {len(rows)} 笔\n")

    all_pnl = [r["pnl"] for r in rows]
    short = [r["pnl"] for r in rows if r["dir"] == "sell"]
    long_ = [r["pnl"] for r in rows if r["dir"] == "buy"]

    print(f"{'='*72}")
    print(f"### 总览（成本已含在PnLPct内，taker往返{COST}%）###")
    show("全部", metrics(all_pnl))
    show("做空 sell", metrics(short))
    show("做多 buy", metrics(long_))

    # 出场原因
    print(f"\n{'='*72}")
    print(f"### 出场原因分布 ###")
    by_reason = defaultdict(list)
    for r in rows:
        by_reason[r["reason"]].append(r["pnl"])
    print(f"  {'原因':<10}{'笔数':>6}  {'占比':>6}  {'胜率':>6}  {'均值':>8}  {'PF':>6}")
    for reason in sorted(by_reason, key=lambda k: -len(by_reason[k])):
        m = metrics(by_reason[reason])
        if m["n"] == 0:
            continue
        print(f"  {reason:<10}{m['n']:>6}  {m['n']/len(rows)*100:>5.1f}%  {m['wr']:>5.1f}%  "
              f"{m['avg']:+7.3f}%  {m['pf']:>5.2f}")

    # 三段 Walk-Forward（按时间均分）
    print(f"\n{'='*72}")
    print(f"### 三段 Walk-Forward（按入场时间均分）###")
    rows_sorted = sorted(rows, key=lambda r: r["ts"])
    n = len(rows_sorted)
    seg = n // 3
    for i in range(3):
        s = i * seg
        e = (i + 1) * seg if i < 2 else n
        seg_rows = rows_sorted[s:e]
        m_all = metrics([r["pnl"] for r in seg_rows])
        m_s = metrics([r["pnl"] for r in seg_rows if r["dir"] == "sell"])
        m_l = metrics([r["pnl"] for r in seg_rows if r["dir"] == "buy"])
        print(f"  段{i+1} ({len(seg_rows)}笔): 全部PF{m_all['pf']:>5.2f} WR{m_all['wr']:>5.1f}%  "
              f"做空PF{m_s['pf']:>5.2f}  做多PF{m_l['pf']:>5.2f}")

    # SLPct 分组（看门槛对质量影响）
    print(f"\n{'='*72}")
    print(f"### 按SLPct分组（看止损宽度对质量的影响）###")
    print(f"  {'SLPct区间':<12}{'笔数':>6}  {'胜率':>6}  {'均值':>8}  {'PF':>6}")
    bins = [(0, 2), (2, 3), (3, 4), (4, 6), (6, 12)]
    for lo, hi in bins:
        grp = [r["pnl"] for r in rows if lo <= r["sl"] < hi]
        m = metrics(grp)
        if m["n"] == 0:
            continue
        print(f"  [{lo}-{hi})%   {m['n']:>6}  {m['wr']:>5.1f}%  {m['avg']:+7.3f}%  {m['pf']:>5.2f}")

    # 做多RSI<25 极端 vs 做空RSI>70 —— 用偏离度代理（CSV无RSI，用SLPct间接）
    # 改看：做多 vs 做空 的超时占比（超时=没到SL/TP，方向判断弱）
    print(f"\n{'='*72}")
    print(f"### 做多/做空 出场结构对比 ###")
    for d, lab in (("sell", "做空"), ("buy", "做多")):
        dr = [r for r in rows if r["dir"] == d]
        if not dr:
            continue
        tot = len(dr)
        tp = sum(1 for r in dr if "止盈" in r["reason"])
        sl = sum(1 for r in dr if "止损" in r["reason"])
        to = sum(1 for r in dr if "超时" in r["reason"])
        print(f"  {lab}: 止盈{tp/tot*100:.1f}%  止损{sl/tot*100:.1f}%  超时{to/tot*100:.1f}%  ({tot}笔)")

    print(f"\n（注：PF=总盈利/总亏损，>1才赚钱；胜率=盈利笔数占比）")


if __name__ == "__main__":
    main()
