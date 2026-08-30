#!/usr/bin/env python3
"""系统性实验：找出5m数据上真正有效的配置"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict
import lightgbm as lgb
from feat_v20 import extract_feat_v20

HERE = os.path.dirname(os.path.abspath(__file__))
V8_DIR = os.path.join(HERE, 'ml_v8_results')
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

def run_experiment(fb, edge, fee, max_hold, label):
    """跑一个配置，返回 PF分布统计"""
    TRAIN_START = 1782735300000
    TRAIN_END   = 1785254400000
    TEST_START  = 1786665600000
    TEST_END    = 1787933700000

    candles = {}
    for fp in glob.glob(os.path.join(CACHE, '*.json')):
        try:
            d = json.load(open(fp, encoding='utf-8'))
            if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
                candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
        except:
            continue

    btc_data = candles.get('BTC-USDT-SWAP', None)
    jobs = [(sym, c, np.array(c['ts']), len(c['ts'])) for sym, c in candles.items()
            if len(c['ts']) > 200 and 'v' in c and np.array(c['v'],float).sum() > 0]

    # 训练
    X_list, y_list = [], []
    for sym, c, ts, n in jobs:
        mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
        if mask.sum() < 100: continue
        pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
        pb['symbol'] = c.get('symbol', sym)
        btc_pb = None
        if btc_data is not None:
            bts = np.array(btc_data['ts'])
            bm = (bts >= TRAIN_START) & (bts < TRAIN_END)
            if bm.sum() > 100:
                btc_pb = {k: np.array(v)[bm].tolist() for k, v in btc_data.items() if k != 'symbol'}
        feat = extract_feat_v20(pb, btc_bars=btc_pb)
        if feat is None: continue
        arr = np.array(pb['c'], float)
        lab = make_labels(arr, edge, fee, fb)
        if lab is None: continue
        valid = lab >= 0
        X_list.append(feat[valid][:, :20])
        y_list.append(lab[valid])

    if not X_list:
        return None

    X = np.vstack(X_list)
    y = np.concatenate(y_list)

    model = lgb.train(
        {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
         'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1},
        lgb.Dataset(X, label=y), num_boost_round=200, callbacks=[lgb.log_evaluation(0)])

    # 回测
    pf_vals = []
    wr_vals = []
    for sym, c, ts, n in jobs:
        tmask = (ts >= TEST_START) & (ts < TEST_END)
        if tmask.sum() < 100: continue
        s, e2 = np.where(tmask)[0][0], np.where(tmask)[0][-1]+1
        cl = np.array(c['c'],float)[s:e2]; h = np.array(c['h'],float)[s:e2]; l = np.array(c['l'],float)[s:e2]
        nn = len(cl)

        pb = {k: np.array(v)[tmask].tolist() for k, v in c.items() if k != 'symbol'}
        pb['symbol'] = c.get('symbol', sym)
        btc_pb = None
        if btc_data is not None:
            bts = np.array(btc_data['ts'])
            bm = (bts >= TEST_START) & (bts < TEST_END)
            if bm.sum() > 100:
                btc_pb = {k: np.array(v)[bm].tolist() for k, v in btc_data.items() if k != 'symbol'}
        feat = extract_feat_v20(pb, btc_bars=btc_pb)
        if feat is None or feat.shape[0] != nn: continue

        probs = model.predict(feat[:, :20])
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

    if not pf_vals:
        return None

    arr = np.array(pf_vals)
    return {'label': label, 'coins': len(pf_vals), 'pf_median': float(np.median(arr)),
            'pf_mean': float(arr.mean()), 'wr_median': float(np.median(wr_vals)),
            'pf_ge_14': int((arr>=1.4).sum())}


def main():
    results = []

    # 实验1: 基线 (旧配置)
    print("实验1: fb=12 edge=0.20 (baseline)")
    r = run_experiment(12, 0.20, 0.10, 12, "fb12_e0.20")
    if r: results.append(r)

    # 实验2: 低edge
    print("实验2: fb=12 edge=0.15")
    r = run_experiment(12, 0.15, 0.10, 12, "fb12_e0.15")
    if r: results.append(r)

    # 实验3: 中等edge
    print("实验3: fb=12 edge=0.25")
    r = run_experiment(12, 0.25, 0.10, 12, "fb12_e0.25")
    if r: results.append(r)

    # 实验4: 高edge
    print("实验4: fb=12 edge=0.30")
    r = run_experiment(12, 0.30, 0.10, 12, "fb12_e0.30")
    if r: results.append(r)

    # 实验5: 长预测窗口
    print("实验5: fb=24 edge=0.20")
    r = run_experiment(24, 0.20, 0.10, 24, "fb24_e0.20")
    if r: results.append(r)

    # 实验6: 长预测窗口+低edge
    print("实验6: fb=24 edge=0.15")
    r = run_experiment(24, 0.15, 0.10, 24, "fb24_e0.15")
    if r: results.append(r)

    # 实验7: 短预测窗口
    print("实验7: fb=6 edge=0.20")
    r = run_experiment(6, 0.20, 0.10, 6, "fb6_e0.20")
    if r: results.append(r)

    # 实验8: 短窗口+低edge
    print("实验8: fb=6 edge=0.10")
    r = run_experiment(6, 0.10, 0.10, 6, "fb6_e0.10")
    if r: results.append(r)

    print(f"\n{'='*80}")
    print(f"{'配置':<15} {'合格币':>6} {'PF中位':>8} {'PF均值':>8} {'WR中位':>7} {'PF>=1.4':>8}")
    print(f"{'-'*80}")

    for r in results:
        print(f"{r['label']:<15} {r['coins']:>5} {r['pf_median']:>7.3f} {r['pf_mean']:>7.3f} {r['wr_median']:>6.1f}% {r['pf_ge_14']:>7}")

    print(f"{'='*80}")

    if results:
        best = max(results, key=lambda x: x['pf_median'])
        print(f"\n最优: {best['label']} PF中位={best['pf_median']:.3f}")


if __name__ == '__main__':
    main()