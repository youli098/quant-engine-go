#!/usr/bin/env python3
"""快速统计不同阈值下的信号量（取100个币×200根bar样本估算）"""
import json, glob, os, numpy as np
import lightgbm as lgb
from feat_align import extract_ml_features_matrix as eff

model = lgb.Booster(model_file='ml_v6_results/model_v6_wf.txt')

CACHE = '.cache_parts'
candles = {}
for fp in glob.glob(os.path.join(CACHE, '*.json')):
    try:
        d = json.load(open(fp, encoding='utf-8'))
        if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
            candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
    except: continue

TEST_START=1786665600000; TEST_END=1787933700000
jobs = list(candles.items())[:100]  # 只取100个币

print(f"{'做多阈值':>8} {'做空阈值':>8} {'做多信号':>8} {'做空信号':>8} {'多空比':>7} {'总信号':>8}")
print("-" * 60)

for lthr, sthr in [(0.50,0.70),(0.55,0.65),(0.55,0.60),(0.58,0.62),(0.60,0.60),(0.62,0.58),(0.65,0.65),(0.70,0.70)]:
    lt = st = 0
    for sym,c in jobs:
        ts = np.array(c['ts']); mask = (ts>=TEST_START)&(ts<TEST_END)
        if mask.sum() < 100: continue
        pb = {k:np.array(v)[mask].tolist() for k,v in c.items() if k not in ('symbol','instId')}
        feat = eff(pb)
        if feat is None: continue
        probs = model.predict(feat[:200,:35])  # 只取前200根bar
        for i in range(50, len(probs)):
            lp, sp, hp = probs[i]
            if hp >= 0.9: continue
            if lp >= lthr and lp >= sp: lt += 1
            elif sp >= sthr and sp >= lp: st += 1
    ratio = lt / max(st, 1)
    print(f"{lthr:>8.2f} {sthr:>8.2f} {lt:>8} {st:>8} {ratio:>7.2f} {lt+st:>8}")

print()
print("说明: 多空比=做多/做空, >1做多偏多, <1做空偏多, ≈1平衡")