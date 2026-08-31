#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""诊断: 170币里有多少在全样本(非窗口)上真能 PF>=1.4"""
import json, os, sys
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')
FEE = 0.08; TP_MULT = 8.0; SL_FLOOR = 1.5; SL_CAP = 12.0; MAX_HOLD = 18; THR = 0.50

def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int)
    f = extract_ml_features_aligned(ts, c['o'], c['h'], c['l'], c['c'], c['v'])
    return f[:n, :35] if f is not None else None

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1]); k = 2.0/(p+1)
    for i in range(p+1, n): a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c > 0, a/c*100, 0)

def bt(cl, h, l, ap, probs):
    n = len(cl); trades = []
    for i in range(n-1):
        lp, sp, hp = probs[i,0], probs[i,1], probs[i,2]
        atr_v = ap[i]; tl, ts = THR, THR
        if atr_v > 1.5: tl += 0.05; ts += 0.05
        if hp > 0.90: continue
        longP = (lp >= tl) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= ts) and (sp >= lp) and (sp >= hp)
        if not longP and not shortP: continue
        d = 'buy' if longP else 'sell'; conf = max(lp, sp)
        slm = 12.0 if conf>0.7 else 10.0 if conf>0.55 else 8.0 if conf>0.4 else 6.0
        slp = min(max(atr_v*slm, SL_FLOOR), SL_CAP)
        tpp = min(max(atr_v*TP_MULT, 2.0), SL_CAP)
        if d == 'buy':
            s = cl[i]*(1-slp/100); t = cl[i]*(1+tpp/100); je = min(i+MAX_HOLD+1, n)
            a = np.argmax(l[i+1:je] <= s) if je>i+1 else 0
            b = np.argmax(h[i+1:je] >= t) if je>i+1 else 0
        else:
            s = cl[i]*(1+slp/100); t = cl[i]*(1-tpp/100); je = min(i+MAX_HOLD+1, n)
            a = np.argmax(h[i+1:je] >= s) if je>i+1 else 0
            b = np.argmax(l[i+1:je] <= t) if je>i+1 else 0
        if a==0 and b==0: ep = cl[min(i+MAX_HOLD, n-1)]
        elif a>0 and (b==0 or a<b): ep = s
        else: ep = t
        pnl = (ep/cl[i]-1)*100-FEE if d=='buy' else (1-ep/cl[i])*100-FEE
        trades.append(pnl)
    return trades

def pf_of(pnls):
    w = [p for p in pnls if p>0]; lo = [p for p in pnls if p<0]
    return abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 0

def main():
    d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
    booster = lgb.Booster(model_file=MODEL)
    syms = json.load(open(os.path.join(HERE, 'ml_v6_results', 'symbols_v6.json'), encoding='utf-8'))['pf14']
    syms = [s for s in syms if s in candles and len(candles[s].get('ts',[])) >= 200]
    print(f"诊断 {len(syms)} 币在全样本(非窗口)上的真实 PF...", flush=True)

    def prep(sym):
        c = candles[sym]
        n = len(c['ts'])
        seg = {}
        for k, v in c.items():
            arr = np.asarray(v)
            if arr.ndim == 0: continue
            seg[k] = arr[-17300:].tolist()
        cl = np.array(seg['c'], float); h = np.array(seg['h'], float); l = np.array(seg['l'], float)
        feat = feat35(seg)
        if feat is None: return sym, []
        ap = atr_pct(h, l, cl, 14); probs = booster.predict(feat)
        return sym, bt(cl, h, l, ap, probs)

    per_coin = {}
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs = {ex.submit(prep, s): s for s in syms}
        for fut in as_completed(futs):
            s, tr = fut.result()
            per_coin[s] = tr

    n14 = sum(1 for tr in per_coin.values() if len(tr) >= 50 and pf_of(tr) >= 1.4)
    n13 = sum(1 for tr in per_coin.values() if len(tr) >= 50 and pf_of(tr) >= 1.3)
    print(f"170币中 全样本 PF>=1.4 且 >=50笔: {n14}")
    print(f"170币中 全样本 PF>=1.3 且 >=50笔: {n13}")
    print(f"(WF union选到170币, 但只有{n14}个在全样本上真能稳过1.4)")
    print(f"结论: 170币里大量币的PF是被双窗口union'选出来'的, 实际全样本PF不够 -> 拉低整体")

if __name__ == '__main__':
    main()
