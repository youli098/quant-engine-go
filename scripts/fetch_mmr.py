"""拉取每个币的 tier1 维持保证金率(mmr)并缓存。

为什么必须按币查、不能用默认值：
    mmr 跨币差 5 倍（BTC 0.40% / BCH 0.65% / DOGE 1% / BOME 2%），
    而强平距离 = 1/杠杆 - mmr。16x 下 mmr=0.4% 给 5.85% 强平距、
    mmr=2% 只给 4.25% —— 差的这 1.6 个百分点正好是止损宽度的量级。
    硬编码 0.02 会让低 mmr 币白白被压杠杆。

OKX 的 position-tiers 按 uly（去掉 -SWAP）查，公开接口无需签名。
结果写 .cache_mmr.json，键是完整 instId。
"""
import concurrent.futures as cf
import json
import os
import sys
import time
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, ".cache_mmr.json")
CACHE_5M = os.path.join(HERE, ".cache_5m_60d.json")

PROXY = "http://127.0.0.1:7890"
opener = urllib.request.build_opener(
    urllib.request.ProxyHandler({"http": PROXY, "https": PROXY}))


def fetch_one(inst_id):
    uly = inst_id.replace("-SWAP", "")
    url = ("https://www.okx.com/api/v5/public/position-tiers"
           f"?instType=SWAP&tdMode=isolated&uly={uly}")
    for attempt in range(3):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": "Mozilla/5.0"})
            d = json.load(opener.open(req, timeout=12))
            if d.get("code") == "0" and d.get("data"):
                mmr = float(d["data"][0].get("mmr") or 0)
                # maxLever 顺手取回来：股票类合约只有 5~20x，
                # 杠杆公式的第三道上限用得上
                mx = float(d["data"][0].get("maxLever") or 0)
                if mmr > 0:
                    return inst_id, mmr, mx
        except Exception:
            if attempt < 2:
                time.sleep(0.4)
    return inst_id, None, None


def main():
    symbols = sorted(json.load(open(CACHE_5M, encoding="utf-8"))["candles"].keys())
    print(f"待查 {len(symbols)} 个合约", flush=True)

    out, miss = {}, []
    t0 = time.time()
    with cf.ThreadPoolExecutor(max_workers=12) as ex:
        for i, (sym, mmr, mx) in enumerate(ex.map(fetch_one, symbols), 1):
            if mmr is None:
                miss.append(sym)
            else:
                out[sym] = {"mmr": mmr, "max_lever": mx}
            if i % 50 == 0:
                print(f"  {i}/{len(symbols)}  {time.time()-t0:.0f}s", flush=True)

    json.dump(out, open(OUT, "w", encoding="utf-8"))
    print(f"\n写入 {OUT}：{len(out)} 个，失败 {len(miss)}")

    from collections import Counter
    dist = Counter(round(v["mmr"] * 100, 2) for v in out.values())
    print("\nmmr 分布（%）：")
    for k in sorted(dist):
        print(f"  {k:>5.2f}%  {dist[k]:>4} 个")
    lv = Counter(int(v["max_lever"] or 0) for v in out.values())
    print("\n合约自身最大杠杆分布：")
    for k in sorted(lv):
        print(f"  {k:>3}x  {lv[k]:>4} 个")


if __name__ == "__main__":
    sys.exit(main())
