#!/usr/bin/env python3
"""Step 1: 35维 baseline + feature_importance 分析"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict
import lightgbm as lgb

# 使用原始feat35（与生产对齐）
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from feat_align import extract_ml_features_matrix

HERE = os.path.dirname(os.path.abspath(__file__))
RESULT_DIR = os.path.join(HERE, 'ml_v9_results')
os.makedirs(RESULT_DIR, exist_ok=True)

FUTURE_BARS = 12; FEE_PCT = 0.10; MIN_EDGE = 0.25; SAMPLE_STRIDE = 3
TRAIN_START = 1782735300000; TRAIN_END = 1785254400000
TEST_START = 1786665600000; TEST_END = 1787933700000

def make_labels(c, edge=MIN_EDGE, fee=FEE_PCT):
    n = len(c)
    if n < FUTURE_BARS + 50: return None
    labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - FUTURE_BARS, SAMPLE_STRIDE):
        fl = (c[i+FUTURE_BARS]/c[i]-1)*100 - fee
        fs = (1-c[i+FUTURE_BARS]/c[i])*100 - fee
        if fl > edge and fl > fs: labels[i] = 0
        elif fs > edge and fs > fl: labels[i] = 1
        else: labels[i] = 2
    return labels

t0 = time.time()
CACHE = os.path.join(HERE, '.cache_parts')
candles = {}
for fp in glob.glob(os.path.join(CACHE, '*.json')):
    try:
        d = json.load(open(fp, encoding='utf-8'))
        if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
            candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
    except:
        continue

jobs = [(sym, c, np.array(c['ts']), len(c['ts'])) for sym, c in candles.items()
        if len(c['ts']) > 200 and 'v' in c and np.array(c['v'],float).sum() > 0]

print(f"数据: {len(jobs)}币")

# 训练35维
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

X = np.vstack(X_list); y = np.concatenate(y_list)
print(f"训练样本: {len(X)} | 类别={dict(zip(*np.unique(y,return_counts=True)))}")

model = lgb.train(
    {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
     'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1},
    lgb.Dataset(X, label=y), num_boost_round=300, callbacks=[lgb.log_evaluation(50)])

# Feature importance
importance = model.feature_importance(importance_type='gain')
names = [f'f{i}' for i in range(35)]
imp_sorted = sorted(zip(names, importance), key=lambda x: x[1], reverse=True)

print(f"\n=== Feature Importance (gain) ===")
for name, imp in imp_sorted:
    pct = imp / importance.sum() * 100
    print(f"  {name:5s}: {imp:>10.1f} ({pct:>5.1f}%)")

# 保存
model.save_model(os.path.join(RESULT_DIR, 'model_v9_35dim.txt'))
json.dump({'importance': {n: float(i) for n, i in imp_sorted}}, 
          open(os.path.join(RESULT_DIR, 'importance_35dim.json'), 'w'), indent=2)

# 相关矩阵
print(f"\n=== 相关矩阵 (|r| > 0.8) ===")
corr = np.corrcoef(X.T)
high_corr = []
for i in range(35):
    for j in range(i+1, 35):
        if abs(corr[i][j]) > 0.8:
            high_corr.append((names[i], names[j], corr[i][j]))
            print(f"  {names[i]} - {names[j]}: r={corr[i][j]:.3f}")

# 回测
print(f"\n=== 回测 ===")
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
        pnl = (ep/cl[i]-1)*100-FEE_PCT-0.05 if d_=='buy' else (1-ep/cl[i])*100-FEE_PCT-0.05
        trs.append((d_,pnl))
    if len(trs) < 10: continue
    pn=[p for _,p in trs]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
    if not lo or sum(lo)==0: continue
    pf_vals.append(abs(sum(w)/sum(lo)))

arr = np.array(pf_vals)
print(f"合格币: {len(pf_vals)}")
print(f"PF中位数: {np.median(arr):.3f}")
print(f"PF均值: {arr.mean():.3f}")
print(f"PF>=1.4: {(arr>=1.4).sum()}")
print(f"耗时: {time.time()-t0:.1f}s")