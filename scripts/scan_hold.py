#!/usr/bin/env python3
"""扫描最大持仓时间最优参数"""
import os, json, glob, time, numpy as np
from collections import defaultdict
import lightgbm as lgb

SCRIPTS = os.path.dirname(os.path.abspath(__file__))
V6_DIR = os.path.join(SCRIPTS, 'ml_v6_results')
CACHE = os.path.join(SCRIPTS, '.cache_parts')

# Import feature extraction
import sys
sys.path.insert(0, SCRIPTS)
from feat_align import extract_ml_features_matrix as extract_features

model = lgb.Booster(model_file=os.path.join(V6_DIR, 'model_v6_wf.txt'))

candles = {}
for fp in glob.glob(os.path.join(CACHE, '*.json')):
    try:
        d = json.load(open(fp, encoding='utf-8'))
        if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
            candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
    except:
        continue

G_END = max(c['ts'][-1] for c in candles.values() if len(c['ts']) > 100)
TEST_START = G_END - 20*86400000
TEST_END = G_END

print(f"coins: {len(candles)}")
print(f"scanning max_hold (bars): 6,12,18,24,30,36,48,60,90,120")

def scan(hold_bars):
    results = defaultdict(list)
    for sym, c in candles.items():
        ts = np.array(c['ts']); cl = np.array(c['c'], float)
        h = np.array(c['h'], float); l = np.array(c['l'], float)
        mask = (ts >= TEST_START) & (ts < TEST_END)
        if mask.sum() < 100: continue
        s, e = np.where(mask)[0][0], np.where(mask)[0][-1]+1
        cl, h, l = cl[s:e], h[s:e], l[s:e]
        n = len(cl)
        feat = extract_features({'ts': ts[s:e].tolist(), 'o': np.array(c['o'],float)[s:e].tolist(),
                                  'h': h.tolist(), 'l': l.tolist(), 'c': cl.tolist(),
                                  'v': np.array(c['v'],float)[s:e].tolist()})
        if feat is None or feat.shape[0] == 0: continue
        probs = model.predict(feat[:, :35])
        for i in range(50, n):
            lp, sp, hp = probs[i][0], probs[i][1], probs[i][2]
            if hp >= 0.5 and hp >= sp and hp >= lp: continue
            if lp >= sp and lp >= hp and lp >= 0.5: d_ = 'buy'
            elif sp >= lp and sp >= hp and sp >= 0.5: d_ = 'sell'
            else: continue
            atr_v = (max(h[i]-l[i], abs(h[i]-cl[i-1]), abs(l[i]-cl[i-1]))/cl[i]*100) if cl[i]>0 else 1.0
            sl = max(atr_v * 8, 3.0); tp = max(atr_v * 5, 2.0)
            if d_ == 'buy':
                slp = cl[i]*(1-sl/100); tpp = cl[i]*(1+tp/100); je = min(i+hold_bars+1, n)
                hs = np.argmax(l[i+1:je] <= slp) if je>i+1 else 0
                htp = np.argmax(h[i+1:je] >= tpp) if je>i+1 else 0
            else:
                slp = cl[i]*(1+sl/100); tpp = cl[i]*(1-tp/100); je = min(i+hold_bars+1, n)
                hs = np.argmax(h[i+1:je] >= slp) if je>i+1 else 0
                htp = np.argmax(l[i+1:je] <= tpp) if je>i+1 else 0
            if hs==0 and htp==0: ep=cl[min(i+hold_bars,n-1)]
            elif hs>0 and (htp==0 or hs<htp): ep=slp
            else: ep=tpp
            pnl = (ep/cl[i]-1)*100-0.1-0.05 if d_=='buy' else (1-ep/cl[i])*100-0.1-0.05
            results[sym].append((d_,pnl))
    total_pnl = sum(p for trs in results.values() for _,p in trs)
    n_trades = sum(len(trs) for trs in results.values())
    return {'pnl': total_pnl, 'trades': n_trades, 'avg': total_pnl/max(n_trades,1)}

for hold in [6, 12, 18, 24, 30, 36, 48, 60, 90, 120]:
    r = scan(hold)
    print(f"hold={hold:>3} bars ({hold*5:>3}min): {r['trades']:>5} trades, PnL={r['pnl']:>8.2f}, avg={r['avg']:>.3f}%")

print("\ndone")
