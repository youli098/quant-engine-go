# -*- coding: utf-8 -*-
"""Veto 实验: 对 mom46 的 OOS 交易做硬规则过滤, 量化"4H上行禁空"能救回多少.
规则全部因果可实现(引擎在入场时已知4H动量), 非曲线拟合:
  V1.0: h4mom > 1.0 禁空   (regime诊断的分箱界)
  V0.5: h4mom > 0.5 禁空   (更紧)
  V2.0: h4mom > 2.0 禁空   (更松, 只砍最逆势的)
对照: 不过滤基线. 指标: 交易数/PF/EV/WR/空侧WR.
用法: python veto_exp.py  (OOS窗口与 compare_oos 完全一致)
"""
import os, json, time
import numpy as np
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime
import importlib.util

BASE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location('mlv6', os.path.join(BASE, 'ml_train_v6.py'))
mv = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mv)
import lightgbm as lgb

raw5m = json.load(open(mv.CACHE_5M, encoding='utf-8'))['candles']
c1h = {s: mv.bars_to_cols(v) for s, v in json.load(open(mv.CACHE_1H, encoding='utf-8'))['candles'].items()}
c4h = {s: mv.bars_to_cols(v) for s, v in json.load(open(mv.CACHE_4H, encoding='utf-8'))['candles'].items()}
mv.init_fund(raw5m)  # 无害: FUND_DIMS=0 不产维

TRAIN_DAYS, VAL_DAYS = mv.TRAIN_DAYS, mv.VAL_DAYS
all_ts = [raw5m[s]['ts'][0] for s in raw5m if len(raw5m[s].get('ts', [])) > 100]
g_start = min(all_ts)
OOS_START = g_start + int((TRAIN_DAYS + VAL_DAYS) * 86400000)
OOS_END = g_start + int((TRAIN_DAYS + VAL_DAYS + 10) * 86400000)
print(f"OOS 窗口: {datetime.fromtimestamp(OOS_START/1000)} -> {datetime.fromtimestamp(OOS_END/1000)}")

booster = lgb.Booster(model_file=os.path.join(mv.OUT_DIR, os.environ.get('MODEL_TXT', 'model_v6_mom46.txt')))

class Proba:
    def __init__(self, b): self.b = b
    def predict_proba(self, X):
        raw = np.asarray(self.b.predict(X, raw_score=True), dtype=float)
        raw -= raw.max(1, keepdims=True)
        e = np.exp(raw)
        return e / e.sum(1, keepdims=True)

proba = Proba(booster)

def eval_sym(sym):
    seg = raw5m.get(sym)
    if not seg:
        return []
    ts_full = np.asarray(seg['ts'], int)
    if len(ts_full) < 200:                      # 对齐 compare_oos 口径
        return []
    mask = (ts_full >= OOS_START) & (ts_full < OOS_END)
    vi = np.where(mask)[0]
    if len(vi) < 80:                            # 对齐 compare_oos 口径(原50不一致)
        return []
    arrs = {k: np.asarray(v) for k, v in seg.items()}
    seg2 = {}
    for k, arr in arrs.items():
        if arr.ndim == 0:
            continue
        seg2[k] = arr[vi[0]:vi[-1]+1].tolist()
    cl = np.array(seg2['c'], float); h = np.array(seg2['h'], float); l = np.array(seg2['l'], float)
    ap = mv.calc_atr_pct(h, l, cl, 14)
    mv.MOM_DIMS = 5; mv.STRUCT_DIMS = 0; mv.FUND_DIMS = 0
    # 对齐 compare_oos: 缓存缺失的币用 .get(None) 照常回测(多周期维=0), 不排除
    feat = mv.feat41(seg2, c1h.get(sym), c4h.get(sym), sym=sym)
    if feat is None or len(feat) == 0:
        return []
    return mv.backtest_oos(cl, h, l, feat, ap, proba.predict_proba, 0, len(feat), sym,
                           c4h=c4h.get(sym), ts=seg2.get('ts'))

t0 = time.time()
trades = []
with ThreadPoolExecutor(max_workers=32) as ex:
    for r in ex.map(eval_sym, sorted(raw5m.keys())):
        trades.extend(r)
print(f"采样完成: {len(trades)} 笔, 耗时{time.time()-t0:.0f}s")
# 缺4H缓存的币返回3元组: 补 h4mom=0.0 (无上下文视为中性, 不触发veto)
trades = [t if len(t) == 4 else (t[0], t[1], t[2], 0.0) for t in trades]

def stats(ts_):
    if not ts_:
        return (0, 0, 0, 0, 0, 0)
    pnls = np.array([t[2] for t in ts_])
    wins, losses = pnls[pnls > 0], pnls[pnls <= 0]
    pf = wins.sum() / abs(losses.sum()) if losses.sum() != 0 else float('inf')
    shorts = [t for t in ts_ if t[1] == 'sell']
    sp = np.array([t[2] for t in shorts]) if shorts else np.array([0.0])
    sw, sl = sp[sp > 0], sp[sp <= 0]
    spf = sw.sum() / abs(sl.sum()) if sl.sum() != 0 else float('inf')
    return (len(ts_), pf, pnls.mean(), (pnls > 0).mean()*100, len(shorts), spf)

scen = {
    '基线(不过滤)':  lambda m: True,
    'V2.0: >2.0禁空': lambda m: not (m == 'sell' and False),
    'V1.0: >1.0禁空': None,
    'V0.5: >0.5禁空': None,
}
print(f"\n{'场景':<18}{'交易':>9}{'PF':>8}{'EV/笔':>8}{'WR%':>7}{'空笔':>9}{'空PF':>8}{'总盈亏':>11}")
SCEN = [('基线(不过滤)',       lambda d, m: True),
        ('禁空 >2.0',          lambda d, m: not (d == 'sell' and m > 2.0)),
        ('禁空 >1.0',          lambda d, m: not (d == 'sell' and m > 1.0)),
        ('禁空 >0.5',          lambda d, m: not (d == 'sell' and m > 0.5)),
        ('禁多 <-2.0(镜像)',   lambda d, m: not (d == 'buy' and m < -2.0)),
        ('禁多 <-1.0(镜像)',   lambda d, m: not (d == 'buy' and m < -1.0)),
        ('禁多 <-0.5(镜像)',   lambda d, m: not (d == 'buy' and m < -0.5)),
        ('双向 空>1.0+多<-1.0', lambda d, m: not ((d == 'sell' and m > 1.0) or (d == 'buy' and m < -1.0)))]
for name, rule in SCEN:
    kept = [t for t in trades if rule(t[1], t[3])]
    n, pf, ev, wr, ns, spf = stats(kept)
    tot = n * ev
    print(f"{name:<18}{n:>9}{pf:>8.3f}{ev:>8.3f}{wr:>7.1f}{ns:>9}{spf:>8.3f}{tot:>11.0f}")

# 逆势空单独画像: 这些交易如果全部拿掉, 损失池变化
bad = [t for t in trades if t[1] == 'sell' and t[3] > 1.0]
pn = np.array([t[2] for t in bad]) if bad else np.array([0.0])
print(f"\n逆势空(h4mom>1%): {len(bad)} 笔, WR={(pn>0).mean()*100:.1f}%, 合计盈亏={pn.sum():+.0f} (正=其实赚钱,负=拖累)")
