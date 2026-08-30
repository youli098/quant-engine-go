#!/usr/bin/env python3
"""Step 4简化版: 只跑关键对比"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict
import lightgbm as lgb
from feat_align import extract_ml_features_matrix

HERE = os.path.dirname(os.path.abspath(__file__))
RESULT_DIR = os.path.join(HERE, 'ml_v9_results')
CACHE = os.path.join(HERE, '.cache_parts')

def make_labels(c, edge, fee, fb):
    n = len(c); labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - fb, 3):
        fl = (c[i+fb]/c[i]-1)*100 - fee
        fs = (1-c[i+fb]/c[i])*100 - fee
        if fl > edge and fl > fs: labels[i] = 0
        elif fs > edge and fs > fl: labels[i] = 1
        else: labels[i] = 2
    return labels

t0 = time.time()
candles = {}
for fp in glob.glob(os.path.join(CACHE, '*.json')):
    try:
        d = json.load(open(fp, encoding='utf-8'))
        if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
            candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
    except: continue

jobs = [(sym, c, np.array(c['ts']), len(c['ts'])) for sym, c in candles.items()
        if len(c['ts']) > 200 and 'v' in c and np.array(c['v'],float).sum() > 0]

# 训练35维
X_list, y_list = [], []
for sym, c, ts, n in jobs:
    mask = (ts >= 1782735300000) & (ts < 1785254400000)
    if mask.sum() < 100: continue
    pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
    feat = extract_ml_features_matrix(pb)
    if feat is None: continue
    arr = np.array(pb['c'], float)
    lab = make_labels(arr, 0.15, 0.10, 12)  # 低edge
    if lab is None: continue
    valid = lab >= 0
    X_list.append(feat[valid][:, :35])
    y_list.append(lab[valid])

X = np.vstack(X_list); y = np.concatenate(y_list)
print(f"训练样本: {len(X)} | 类别={dict(zip(*np.unique(y,return_counts=True)))}")

model = lgb.train(
    {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
     'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1},
    lgb.Dataset(X, label=y), num_boost_round=150, callbacks=[lgb.log_evaluation(0)])

# 回测 - 无断口
pf_vals = []
for sym, c, ts, n in jobs:
    tmask = (ts >= 1785254400000) & (ts < 1787933700000)
    if tmask.sum() < 100: continue
    s, e2 = np.where(tmask)[0][0], np.where(tmask)[0][-1]+1
    cl = np.array(c['c'],float)[s:e2]; h = np.array(c['h'],float)[s:e2]; l = np.array(c['l'],float)[s:e2]
    nn = len(cl)
    pb = {k: np.array(v)[tmask].tolist() for k, v in c.items() if k != 'symbol'}
    feat = extract_ml_features_matrix(pb)
    if feat is None or feat.shape[0] != nn: continue

    probs = model.predict(feat[:, :35])
    trs = []
    for i in range(50, nn):
        lp, sp, hp = probs[i]
        if hp >= 0.9 and hp >= sp and hp >= lp: continue
        if lp >= sp and lp >= hp and lp >= 0.5: d_='buy'
        elif sp >= lp and sp >= hp and sp >= 0.5: d_='sell'
        else: continue
        atr_v = (max(h[i]-l[i], abs(h[i]-cl[i-1]), abs(l[i]-cl[i-1]))/cl[i]*100) if cl[i]>0 else 1.0
        sl = max(atr_v*8, 3.0); tp = max(atr_v*5, 2.0)
        if d_=='buy':
            slp=cl[i]*(1-sl/100); tpp=cl[i]*(1+tp/100); je=min(i+12+1,nn)
            hs=np.argmax(l[i+1:je]<=slp) if je>i+1 else 0
            htp=np.argmax(h[i+1:je]>=tpp) if je>i+1 else 0
        else:
            slp=cl[i]*(1+sl/100); tpp=cl[i]*(1-tp/100); je=min(i+12+1,nn)
            hs=np.argmax(h[i+1:je]>=slp) if je>i+1 else 0
            htp=np.argmax(l[i+1:je]<=tpp) if je>i+1 else 0
        if hs==0 and htp==0: ep=cl[min(i+12,nn-1)]
        elif hs>0 and (htp==0 or hs<htp): ep=slp
        else: ep=tpp
        pnl = (ep/cl[i]-1)*100-0.10-0.05 if d_=='buy' else (1-ep/cl[i])*100-0.10-0.05
        trs.append((d_,pnl))
    if len(trs) < 10: continue
    pn=[p for _,p in trs]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
    if not lo or sum(lo)==0: continue
    pf_vals.append(abs(sum(w)/sum(lo)))

arr = np.array(pf_vals)
print(f"\n=== 35维 + edge=0.15 + 无断口 ===")
print(f"合格币: {len(pf_vals)}")
print(f"PF中位数: {np.median(arr):.3f}")
print(f"PF>=1.4: {(arr>=1.4).sum()}")
print(f"PF>=2: {(arr>=2).sum()}")

# 对比之前的结果
print(f"\n=== 汇总 ===")
print(f"35维+e0.25+断口15天 (baseline): PF中位=1.263, PF>=1.4: 153")
print(f"22维贪心去冗余: PF中位=1.129, PF>=1.4: 111")
print(f"20维v8: PF中位=1.073, PF>=1.4: 12")
print(f"35维+e0.15+无断口 (当前): PF中位={np.median(arr):.3f}, PF>=1.4: {(arr>=1.4).sum()}")