# -*- coding: utf-8 -*-
"""A/B 对比两个 ML 模型在同缓存、同 OOS 窗口、同回测逻辑下的表现.
用法:
  MOM_DIMS 由每个模型自带(脚本内按 MODELS 列表切换 mv.MOM_DIMS), 无需全局设.
  MODELS="model_v6.txt:0,model_v6_mom46.txt:5" python compare_oos.py
  冒号后为该模型的特征维数(0=MOM_DIMS=0->41维, 5=MOM_DIMS=5->46维).
复用 ml_train_v6 的 feat41 + backtest_oos, 保证与生产回测零分歧.
"""
import os, sys, json, time
import numpy as np
import lightgbm as lgb
import importlib.util

BASE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location('mlv6', os.path.join(BASE, 'ml_train_v6.py'))
mv = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mv)

CACHE_5M = mv.CACHE_5M
CACHE_1H = mv.CACHE_1H
CACHE_4H = mv.CACHE_4H
TRAIN_DAYS = mv.TRAIN_DAYS
VAL_DAYS = mv.VAL_DAYS

# [2026-09-04] 默认指向当前生产 46 维(mom46). 三段式: model:mom:struct (struct=STRUCT_DIMS)
MODELS = os.environ.get('MODELS', 'model_v6_mom46.txt:5:0')
OUT_DIR = mv.OUT_DIR


def load_cache():
    raw5m = json.load(open(CACHE_5M, encoding='utf-8'))['candles']
    c1h = json.load(open(CACHE_1H, encoding='utf-8'))['candles'] if os.path.exists(CACHE_1H) else {}
    c4h = json.load(open(CACHE_4H, encoding='utf-8'))['candles'] if os.path.exists(CACHE_4H) else {}
    c1h = {s: mv.bars_to_cols(v) for s, v in c1h.items()}
    c4h = {s: mv.bars_to_cols(v) for s, v in c4h.items()}
    return raw5m, c1h, c4h


class Proba:
    def __init__(self, booster):
        self.b = booster
    def predict_proba(self, X):
        raw = np.asarray(self.b.predict(X, raw_score=True), dtype=float)
        raw -= raw.max(1, keepdims=True)
        e = np.exp(raw)
        return e / e.sum(1, keepdims=True)


def main():
    candles5m, candles1H, candles4H = load_cache()
    # OOS 窗口: [50d,60d)
    all_ts = [candles5m[s]['ts'][0] for s in candles5m if len(candles5m[s].get('ts', [])) > 100]
    g_start = min(all_ts)
    OOS_START = g_start + int((TRAIN_DAYS + VAL_DAYS) * 86400000)
    OOS_END = g_start + int((TRAIN_DAYS + VAL_DAYS + 10) * 86400000)
    from datetime import datetime
    print(f"OOS 窗口: {datetime.fromtimestamp(OOS_START/1000)} -> {datetime.fromtimestamp(OOS_END/1000)}")

    model_specs = []
    for part in MODELS.split(','):
        bits = part.strip().split(':')
        p = bits[0]
        mom = int(bits[1]) if len(bits) > 1 else 0
        st = int(bits[2]) if len(bits) > 2 else 0  # [2026-09-04] STRUCT_DIMS(可选)
        fu = int(bits[3]) if len(bits) > 3 else 0  # [2026-09-04] FUND_DIMS(可选)
        oid = int(bits[4]) if len(bits) > 4 else 0  # [2026-09-04] OI_DIMS(可选)
        model_specs.append((os.path.join(OUT_DIR, p), mom, st, fu, oid))

    results = {}
    mv.init_fund(candles5m)  # [2026-09-04] funding+BTC背景+OI 数据源
    for mpath, mom, st, fu, oid in model_specs:
        mv.MOM_DIMS = mom
        mv.STRUCT_DIMS = st
        mv.FUND_DIMS = fu
        mv.OI_DIMS = oid
        print(f"\n### 评估 {os.path.basename(mpath)} (MOM={mom}, STRUCT={st}, FUND={fu}, OI={oid}, 维数={35+6+mom+st+fu+oid}) ###")
        booster = lgb.Booster(model_file=mpath)
        proba = Proba(booster)
        all_tr = []
        coins_with_trades = 0
        for sym in sorted(candles5m.keys()):
            c = candles5m[sym]
            ts = np.array(c['ts'], int)
            n = len(ts)
            if n < 200:
                continue
            mask = (ts >= OOS_START) & (ts < OOS_END)
            vi = np.where(mask)[0]
            if len(vi) < 80:
                continue
            seg = {}
            for k, v in c.items():
                arr = np.asarray(v)
                if arr.ndim == 0:
                    continue
                seg[k] = arr[vi[0]:vi[-1] + 1].tolist()
            cl = np.array(seg['c'], float); h = np.array(seg['h'], float); l = np.array(seg['l'], float)
            ap = mv.calc_atr_pct(h, l, cl, 14)
            feat = mv.feat41(seg, candles1H.get(sym), candles4H.get(sym), sym=sym)
            if feat is None or len(feat) == 0:
                continue
            tr = mv.backtest_oos(cl, h, l, feat, ap, proba.predict_proba, 0, len(feat), sym,
                                 c4h=candles4H.get(sym), ts=seg.get('ts'))
            if len(tr) >= 1:
                coins_with_trades += 1
                all_tr.extend(tr)
        # 聚合
        pn = [t[2] for t in all_tr]
        wins = [p for p in pn if p > 0]; loss = [p for p in pn if p < 0]
        pf = abs(sum(wins) / sum(loss)) if loss and sum(loss) != 0 else 9.9
        ev = float(np.mean(pn)) if pn else 0.0
        wr = len(wins) / len(pn) * 100 if pn else 0.0
        shorts = [t for t in all_tr if t[1] == 'sell']
        spn = [t[2] for t in shorts]
        swr = len([p for p in spn if p > 0]) / len(spn) * 100 if spn else 0.0
        longs = [t for t in all_tr if t[1] == 'buy']
        lpn = [t[2] for t in longs]
        lwr = len([p for p in lpn if p > 0]) / len(lpn) * 100 if lpn else 0.0
        results[os.path.basename(mpath)] = dict(
            n=len(pn), coins=coins_with_trades, pf=pf, ev=ev, wr=wr,
            shorts=len(shorts), swr=swr, longs=len(longs), lwr=lwr,
            all_tr=all_tr)

    # 打印对比表
    print("\n" + "=" * 78)
    print("A/B 对比 (同缓存 / 同 OOS / 同回测逻辑)")
    print("=" * 78)
    hdr = f"{'模型':<24}{'交易':>7}{'币数':>6}{'PF':>8}{'EV/笔':>9}{'WR%':>8}{'空笔':>7}{'空WR%':>8}{'多笔':>7}{'多WR%':>8}"
    print(hdr)
    print("-" * 78)
    for name, r in results.items():
        print(f"{name:<24}{r['n']:>7}{r['coins']:>6}{r['pf']:>8.3f}{r['ev']:>9.3f}"
              f"{r['wr']:>8.1f}{r['shorts']:>7}{r['swr']:>8.1f}{r['longs']:>7}{r['lwr']:>8.1f}")

    # Regime 诊断: 上涨趋势中误开空
    print("\n" + "-" * 78)
    print("Regime 诊断: SHORT 交易按入场时 4H 动量(f[44]) 分箱")
    print("-" * 78)
    print(f"{'模型':<24}{'4H上行>1%':>14}{'空WR%':>8}{'4H下行<-1%':>14}{'空WR%':>8}")
    for name, r in results.items():
        up = [t for t in r['all_tr'] if t[1] == 'sell' and len(t) > 3 and t[3] > 1.0]
        dn = [t for t in r['all_tr'] if t[1] == 'sell' and len(t) > 3 and t[3] < -1.0]
        upwr = len([t for t in up if t[2] > 0]) / len(up) * 100 if up else 0.0
        dnwr = len([t for t in dn if t[2] > 0]) / len(dn) * 100 if dn else 0.0
        print(f"{name:<24}{len(up):>14}{upwr:>8.1f}{len(dn):>14}{dnwr:>8.1f}")


if __name__ == '__main__':
    main()
