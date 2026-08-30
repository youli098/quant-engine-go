#!/usr/bin/env python3
"""Step 3: 严谨去冗余 — 基于importance+相关矩阵的贪心选择"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict
import lightgbm as lgb
from feat_align import extract_ml_features_matrix

HERE = os.path.dirname(os.path.abspath(__file__))
RESULT_DIR = os.path.join(HERE, 'ml_v9_results')
CACHE = os.path.join(HERE, '.cache_parts')

FUTURE_BARS = 12; FEE_PCT = 0.10; MIN_EDGE = 0.25; SAMPLE_STRIDE = 3
TRAIN_START = 1782735300000; TRAIN_END = 1785254400000
TEST_START = 1786665600000; TEST_END = 1787933700000

def make_labels(c, edge=MIN_EDGE, fee=FEE_PCT):
    n = len(c); labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - FUTURE_BARS, SAMPLE_STRIDE):
        fl = (c[i+FUTURE_BARS]/c[i]-1)*100 - fee
        fs = (1-c[i+FUTURE_BARS]/c[i])*100 - fee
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

# 加载35维数据
X_list, y_list = [], []
for sym, c, ts, n in jobs:
    mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
    if mask.sum() < 100: continue
    pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
    feat = extract_ml_features_matrix(pb)
    if feat is None: continue
    arr = np.array(pb['c'], float)
    lab = make_labels(arr)
    if lab is None: continue
    valid = lab >= 0
    X_list.append(feat[valid][:, :35])
    y_list.append(lab[valid])

X_full = np.vstack(X_list)
y = np.concatenate(y_list)

# 加载baseline importance
with open(os.path.join(RESULT_DIR, 'importance_35dim.json'), encoding='utf-8') as f:
    imp_data = json.load(f)

importance = imp_data['importance']
sorted_feats = sorted(importance.items(), key=lambda x: x[1], reverse=True)

# 相关矩阵
corr = np.corrcoef(X_full.T)

# 贪心选择: 按importance从高到低，只保留与已选特征相关性<0.8的
threshold = 0.8
selected = []
selected_idx = []

for name, imp in sorted_feats:
    idx = int(name[1:])
    
    # 检查与已选特征的相关性
    keep = True
    for sel_idx in selected_idx:
        if abs(corr[idx][sel_idx]) > threshold:
            keep = False
            break
    
    if keep:
        selected.append(name)
        selected_idx.append(idx)

print(f"=== 贪心去冗余 (阈值r={threshold}) ===")
print(f"原始: 35维 → 精简: {len(selected)}维")
print(f"保留: {selected}")

# 用精简维度重训练
X_reduced = X_full[:, selected_idx]
y_reduced = y

print(f"\n训练精简模型: {X_reduced.shape}")

model = lgb.train(
    {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
     'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1},
    lgb.Dataset(X_reduced, label=y_reduced), num_boost_round=300, callbacks=[lgb.log_evaluation(50)])

model.save_model(os.path.join(RESULT_DIR, 'model_v9_reduced.txt'))

# 回测
pf_vals = []
for sym, c, ts, n in jobs:
    tmask = (ts >= TEST_START) & (ts < TEST_END)
    if tmask.sum() < 100: continue
    s, e2 = np.where(tmask)[0][0], np.where(tmask)[0][-1]+1
    cl = np.array(c['c'],float)[s:e2]; h = np.array(c['h'],float)[s:e2]; l = np.array(c['l'],float)[s:e2]
    nn = len(cl)
    pb = {k: np.array(v)[tmask].tolist() for k, v in c.items() if k != 'symbol'}
    feat = extract_ml_features_matrix(pb)
    if feat is None or feat.shape[0] != nn: continue
    feat_sel = feat[:, selected_idx]
    
    probs = model.predict(feat_sel)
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
        pnl = (ep/cl[i]-1)*100-FEE_PCT-0.05 if d_=='buy' else (1-ep/cl[i])*100-FEE_PCT-0.05
        trs.append((d_,pnl))
    if len(trs) < 10: continue
    pn=[p for _,p in trs]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
    if not lo or sum(lo)==0: continue
    pf_vals.append(abs(sum(w)/sum(lo)))

arr = np.array(pf_vals)
print(f"\n=== 精简模型回测 ===")
print(f"维度: 35 → {len(selected)}")
print(f"合格币: {len(pf_vals)}")
print(f"PF中位数: {np.median(arr):.3f}")
print(f"PF>=1.4: {(arr>=1.4).sum()}")
print(f"耗时: {time.time()-t0:.1f}s")

# 保存结果
json.dump({'selected': selected, 'selected_idx': selected_idx}, 
          open(os.path.join(RESULT_DIR, 'reduced_dims.json'), 'w'), indent=2)

# 对比baseline
print(f"\n=== 对比 ===")
print(f"35维baseline: PF中位=1.263, PF>=1.4: 153")
print(f"{len(selected)}维精简: PF中位={np.median(arr):.3f}, PF>=1.4: {(arr>=1.4).sum()}")