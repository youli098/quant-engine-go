#!/usr/bin/env python3
"""Step 4: 多配置对比 — 找出最优配置"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict
import lightgbm as lgb
from feat_align import extract_ml_features_matrix

HERE = os.path.dirname(os.path.abspath(__file__))
RESULT_DIR = os.path.join(HERE, 'ml_v9_results')
CACHE = os.path.join(HERE, '.cache_parts')

def make_labels(c, edge, fee, fb, stride=3):
    n = len(c)
    if n < fb + 50: return None
    labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - fb, stride):
        fl = (c[i+fb]/c[i]-1)*100 - fee
        fs = (1-c[i+fb]/c[i])*100 - fee
        if fl > edge and fl > fs: labels[i] = 0
        elif fs > edge and fs > fl: labels[i] = 1
        else: labels[i] = 2
    return labels

def run_config(fb, edge, fee, max_hold, label, gap_days=0):
    """跑一个配置，gap_days=0表示无断口"""
    TRAIN_START = 1782735300000
    TRAIN_END = 1785254400000
    
    if gap_days > 0:
        TEST_START = TRAIN_END + gap_days * 86400000
        TEST_END = TEST_START + 15 * 86400000
    else:
        # 无断口：训练结束即测试开始
        TEST_START = TRAIN_END
        TEST_END = 1787933700000

    candles = {}
    for fp in glob.glob(os.path.join(CACHE, '*.json')):
        try:
            d = json.load(open(fp, encoding='utf-8'))
            if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
                candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
        except: continue

    jobs = [(sym, c, np.array(c['ts']), len(c['ts'])) for sym, c in candles.items()
            if len(c['ts']) > 200 and 'v' in c and np.array(c['v'],float).sum() > 0]

    # 训练
    X_list, y_list = [], []
    for sym, c, ts, n in jobs:
        mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
        if mask.sum() < 100: continue
        pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
        feat = extract_ml_features_matrix(pb)
        if feat is None: continue
        arr = np.array(pb['c'], float)
        lab = make_labels(arr, edge, fee, fb)
        if lab is None: continue
        valid = lab >= 0
        X_list.append(feat[valid][:, :35])
        y_list.append(lab[valid])

    if not X_list: return None

    X = np.vstack(X_list); y = np.concatenate(y_list)
    model = lgb.train(
        {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
         'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1},
        lgb.Dataset(X, label=y), num_boost_round=200, callbacks=[lgb.log_evaluation(0)])

    # 回测
    pf_vals = []; wr_vals = []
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
                slp=cl[i]*(1-sl/100); tpp=cl[i]*(1+tp/100); je=min(i+max_hold+1,nn)
                hs=np.argmax(l[i+1:je]<=slp) if je>i+1 else 0
                htp=np.argmax(h[i+1:je]>=tpp) if je>i+1 else 0
            else:
                slp=cl[i]*(1+sl/100); tpp=cl[i]*(1-tp/100); je=min(i+max_hold+1,nn)
                hs=np.argmax(h[i+1:je]>=slp) if je>i+1 else 0
                htp=np.argmax(l[i+1:je]<=tpp) if je>i+1 else 0
            if hs==0 and htp==0: ep=cl[min(i+max_hold,nn-1)]
            elif hs>0 and (htp==0 or hs<htp): ep=slp
            else: ep=tpp
            pnl = (ep/cl[i]-1)*100-fee-0.05 if d_=='buy' else (1-ep/cl[i])*100-fee-0.05
            trs.append((d_,pnl))
        if len(trs) < 10: continue
        pn=[p for _,p in trs]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
        if not lo or sum(lo)==0: continue
        pf_vals.append(abs(sum(w)/sum(lo)))
        wr_vals.append(len(w)/len(pn)*100)

    if not pf_vals: return None
    arr = np.array(pf_vals)
    return {'label': label, 'coins': len(pf_vals), 'pf_median': float(np.median(arr)),
            'pf_mean': float(arr.mean()), 'wr_median': float(np.median(wr_vals)),
            'pf_ge_14': int((arr>=1.4).sum()), 'pf_ge_2': int((arr>=2).sum())}


def main():
    configs = [
        (12, 0.25, 0.10, 12, "fb12_e0.25_gap15", 15),
        (12, 0.25, 0.10, 12, "fb12_e0.25_nogap", 0),
        (12, 0.15, 0.10, 12, "fb12_e0.15_gap15", 15),
        (12, 0.15, 0.10, 12, "fb12_e0.15_nogap", 0),
        (6, 0.10, 0.10, 6, "fb6_e0.10_nogap", 0),
        (12, 0.20, 0.10, 12, "fb12_e0.20_nogap", 0),
    ]

    results = []
    for fb, edge, fee, mh, label, gap in configs:
        print(f"\n跑 {label}...")
        r = run_config(fb, edge, fee, mh, label, gap_days=gap)
        if r: 
            results.append(r)
            print(f"  {r['label']}: PF中位={r['pf_median']:.3f} PF>=1.4={r['pf_ge_14']}")

    print(f"\n{'='*90}")
    print(f"{'配置':<20} {'合格币':>6} {'PF中位':>8} {'PF均值':>8} {'WR中位':>7} {'PF>=1.4':>8} {'PF>=2':>7}")
    print(f"{'-'*90}")

    for r in results:
        print(f"{r['label']:<20} {r['coins']:>5} {r['pf_median']:>7.3f} {r['pf_mean']:>7.3f} {r['wr_median']:>6.1f}% {r['pf_ge_14']:>7} {r['pf_ge_2']:>6}")

    if results:
        best = max(results, key=lambda x: x['pf_median'])
        print(f"\n最优: {best['label']} PF中位={best['pf_median']:.3f}")
    
    # 保存
    json.dump(results, open(os.path.join(RESULT_DIR, 'step4_configs.json'), 'w'), indent=2)


if __name__ == '__main__':
    main()