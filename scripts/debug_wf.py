#!/usr/bin/env python3
"""快速验证: 新模型在随机窗口的概率分布 + 信号量"""
import json, os, numpy as np, lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')

def _ema(s, p):
    s = np.asarray(s, float); n = len(s); out = np.zeros(n)
    if n < p: return out
    k = 2.0 / (p + 1); out[p-1] = np.mean(s[:p])
    for i in range(p, n): out[i] = s[i] * k + out[i-1] * (1 - k)
    return out

def calc_rsi(c, p=14):
    n = len(c); r = np.full(n, 50.0)
    if n < p + 1: return r
    ag = al = 0.0
    for i in range(1, p + 1):
        d = c[i] - c[i-1]
        if d > 0: ag += d
        else: al -= d
    ag /= p; al /= p
    if al == 0: r[p] = 100.0
    else: r[p] = 100 - 100 / (1 + ag / al)
    for i in range(p + 1, n):
        d = c[i] - c[i-1]
        g, l = (d, 0.0) if d > 0 else (0.0, -d)
        ag = (ag * 13 + g) / 14; al = (al * 13 + l) / 14
        r[i] = 100.0 if al == 0 else 100 - 100 / (1 + ag / al)
    return r

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p + 1, n): a[i] = (a[i-1] * (p-1) + tr[i]) / p
    return np.where(c > 0, a / c * 100, 0)

def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    cl = np.array(c['c'], float); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    e12 = _ema(cl, 12); e20 = _ema(cl, 20); e26 = _ema(cl, 26); e50 = _ema(cl, 50); e80 = _ema(cl, 80)
    r14 = calc_rsi(cl, 14); ap = atr_pct(h, l, cl, 14)
    dif = e12 - e26; dea = _ema(dif, 9); hist = 2 * (dif - dea)
    basis = np.convolve(cl, np.ones(20) / 20, mode='same')
    std = np.array([np.std(cl[max(0, i-19):i+1]) for i in range(n)])
    bm = basis; bs = std
    f = np.zeros((n, 35))
    f[:, 0] = np.where(e20 > 1e-10, (cl - e20) / np.where(e20 > 1e-10, e20, 1) * 100, 0)
    f[:, 1] = np.where(e50 > 1e-10, (cl - e50) / np.where(e50 > 1e-10, e50, 1) * 100, 0)
    f[:, 2] = np.where(e80 > 1e-10, (cl - e80) / np.where(e80 > 1e-10, e80, 1) * 100, 0)
    f[:, 3] = np.where(e50 > 1e-10, (e20 - e50) / np.where(e50 > 1e-10, e50, 1) * 100, 0)
    f[:, 4] = np.where(e80 > 1e-10, (e50 - e80) / np.where(e80 > 1e-10, e80, 1) * 100, 0)
    f[:, 5] = r14; f[:, 6] = ap; f[:, 7] = dif; f[:, 8] = dea; f[:, 9] = hist
    f[:, 10] = np.where(bm > 1e-10, (bm - 2 * bs) / np.where(bm > 1e-10, bm, 1) * 100, 0)
    f[:, 11] = np.where(bs > 1e-10, (cl - (bm - 2 * bs)) / (4 * np.where(bs > 1e-10, bs, 1)) * 100 - 50, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:] - cl[:-p]) / np.where(cl[:-p] > 1e-10, cl[:-p], 1) * 100
        f[:, 12 + pi] = ret
    f[:, 18] = np.where(cl > 1e-10, (h - l) / np.where(cl > 1e-10, cl, 1) * 100, 0)
    f[:, 19] = np.where((h - l) > 1e-10, (cl - o) / np.where((h - l) > 1e-10, (h - l), 1) * 100, 0)
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (cl[p:] - cl[:-p]) / np.where(cl[:-p] > 1e-10, cl[:-p], 1) * 100
        f[:, 20 + pi] = mom
    logret = np.diff(np.log(cl + 1e-10))
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n):
            vol[i] = np.std(logret[i-p:i]) * 100 if i - p > 0 else 0
        f[:, 23 + pi] = vol
    return np.nan_to_num(f, 0)

d = json.load(open(CACHE, encoding='utf-8'))
candles = d['candles']
booster = lgb.Booster(model_file=MODEL)

# 测试 3 个币，每个币取 5 天窗口
syms = list(candles.keys())[:3]
all_ts = [candles[sym]['ts'][0] for sym in candles if len(candles[sym].get('ts', [])) > 100]
g_start = min(all_ts)

for sym in syms:
    c = candles[sym]
    ts = np.array(c['ts']); n = len(ts)
    if n < 200: continue
    # 取第 10-15 天
    ws = g_start + int(10 * 86400000)
    we = ws + int(5 * 86400000)
    mask = (ts >= ws) & (ts < we)
    vi = np.where(mask)[0]
    if len(vi) < 50:
        print(f"{sym}: 窗口数据不足 ({len(vi)} 根)")
        continue
    
    seg = {}
    for k, v in c.items():
        arr = np.asarray(v)
        if arr.ndim == 0:
            continue
        seg[k] = arr[vi[0]:vi[-1]+1].tolist()
    feat = feat35(seg)
    if feat is None:
        print(f"{sym}: feat35 返回 None")
        continue
    
    raw = booster.predict(feat, raw_score=True)
    mx = raw.max(axis=1, keepdims=True)
    exps = np.exp(raw - mx); probs = exps / exps.sum(axis=1, keepdims=True)
    
    lp, sp, hp = probs[:, 0], probs[:, 1], probs[:, 2]
    print(f"\n{sym} ({len(feat)} 根 K 线):")
    print(f"  LONG  中位={np.median(lp):.3f}  mean={lp.mean():.3f}  max={lp.max():.3f}")
    print(f"  SHORT 中位={np.median(sp):.3f}  mean={sp.mean():.3f}  max={sp.max():.3f}")
    print(f"  HOLD  中位={np.median(hp):.3f}  mean={hp.mean():.3f}  max={hp.max():.3f}")
    print(f"  >0.2: L={(lp>0.2).mean()*100:.1f}% S={(sp>0.2).mean()*100:.1f}% H={(hp>0.2).mean()*100:.1f}%")
    print(f"  >0.35: L={(lp>0.35).mean()*100:.1f}% S={(sp>0.35).mean()*100:.1f}%")
    print(f"  >0.5: L={(lp>0.5).mean()*100:.1f}% S={(sp>0.5).mean()*100:.1f}%")
