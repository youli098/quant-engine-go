"""把细周期缓存聚合成粗周期，保留成交量。

为什么不用已有的 .cache_1H/.cache_4h：
  .cache_1H.json    只 78 币（远低于 120 币的可靠下限）
  .cache_4h_ts.json 384 币但只 300 根（50 天）
  两者都没有成交量字段 → 量价策略在 1H/4H 上同样测不了

从 .cache_15m_v.json（410 币 × 3999 根 × 42 天 × 含成交量）聚合：
  1H = 4 根 15m   → ~999 根
  4H = 16 根 15m  → ~249 根

聚合规则（与 mr_indicators.agg 一致，再加成交量求和）：
  open=首根  high=最大  low=最小  close=末根  vol=求和  ts=首根
不足一个完整窗口的尾巴丢弃 —— 半根的 high/low 不完整，会污染突破类信号。

用法:
    python agg_cache.py --src .cache_15m_v.json --factor 4  --out .cache_1H_v.json
    python agg_cache.py --src .cache_15m_v.json --factor 16 --out .cache_4H_v.json
"""
import argparse
import json
import os
import sys

import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))


def agg_one(v, factor):
    """单个币聚合。返回 dict 或 None（数据不足一个窗口）。"""
    c = np.asarray(v["c"], np.float64)
    n = (len(c) // factor) * factor
    if n < factor:
        return None
    o = np.asarray(v["o"], np.float64)[:n].reshape(-1, factor)
    h = np.asarray(v["h"], np.float64)[:n].reshape(-1, factor)
    l = np.asarray(v["l"], np.float64)[:n].reshape(-1, factor)
    cc = c[:n].reshape(-1, factor)
    out = {
        "o": o[:, 0].tolist(),
        "h": h.max(axis=1).tolist(),
        "l": l.min(axis=1).tolist(),
        "c": cc[:, -1].tolist(),
    }
    if "ts" in v:
        out["ts"] = np.asarray(v["ts"], np.int64)[:n].reshape(-1, factor)[:, 0].tolist()
    if "v" in v:
        out["v"] = np.asarray(v["v"], np.float64)[:n].reshape(-1, factor).sum(axis=1).tolist()
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--src", required=True)
    ap.add_argument("--factor", type=int, required=True, help="聚合倍数（15m→1H 是 4）")
    ap.add_argument("--out", required=True)
    a = ap.parse_args()

    src = a.src if os.path.isabs(a.src) else os.path.join(HERE, a.src)
    out = a.out if os.path.isabs(a.out) else os.path.join(HERE, a.out)
    if not os.path.exists(src):
        print(f"源缓存不存在: {src}")
        return 1

    raw = json.load(open(src, encoding="utf-8"))["candles"]
    res = {}
    for sym, v in raw.items():
        g = agg_one(v, a.factor)
        if g and len(g["c"]) >= 100:          # 太短的币直接丢，回测没意义
            res[sym] = g

    tmp = f"{out}.{os.getpid()}.tmp"
    with open(tmp, "w") as f:
        json.dump({"candles": res}, f)
    os.replace(tmp, out)

    lens = sorted(len(v["c"]) for v in res.values())
    has_v = sum(1 for v in res.values() if "v" in v and any(x > 0 for x in v["v"][:50]))
    print(f"{len(raw)} 币 → {len(res)} 币  根数中位={lens[len(lens) // 2]} "
          f"(min={lens[0]} max={lens[-1]})  含成交量={has_v}/{len(res)}")
    print(f"→ {os.path.basename(out)}  {os.path.getsize(out) / 1e6:.0f}MB")
    return 0


if __name__ == "__main__":
    sys.exit(main())
