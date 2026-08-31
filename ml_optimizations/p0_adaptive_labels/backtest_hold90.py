# -*- coding: utf-8 -*-
"""P0 456树 + HOLD=0.90 回测"""
import json, os, sys
import numpy as np
import lightgbm as lgb

BASE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS_DIR = os.path.join(BASE, '..', '..', 'scripts')
sys.path.insert(0, SCRIPTS_DIR)
from feat_align import extract_ml_features_aligned

MODEL_TXT = os.path.join(BASE, 'model_p0.txt')
CACHE_5M = os.path.join(SCRIPTS_DIR, '.cache_5m_60d.json')

model = lgb.Booster(model_file=MODEL_TXT)

with open(CACHE_5M, encoding='utf-8') as f:
    raw5m = json.load(f)
candles5m = raw5m['candles']

all_ts = [candles5m[sym]['ts'][0] for sym in candles5m if len(candles5m[sym].get('ts', [])) > 100]
g_start = min(all_ts)
OOS_END = g_start + int(60 * 86400000)
OOS_START = OOS_END - int(10 * 86400000)

def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int)
    f = extract_ml_features_aligned(ts, c['o'], c['h'], c['l'], c['c'], c['v'])
    if f is None: return None
    return f[:n, :35]

total_buy = 0
total_sell = 0

for day in range(10):
    day_start = OOS_START + day * 86400000
    day_end = day_start + 86400000
    day_buy = 0
    day_sell = 0
    
    for sym in sorted(candles5m.keys()):
        c = candles5m[sym]
        ts = np.array(c['ts'])
        n = len(ts)
        if n < 200: continue
        
        mask = (ts >= day_start) & (ts < day_end)
        vi = np.where(mask)[0]
        if len(vi) < 50: continue
        
        seg = {}
        for k, v in c.items():
            arr = np.asarray(v)
            if arr.ndim == 0: continue
            seg[k] = arr[vi[0]:vi[-1]+1].tolist()
        
        cl = np.array(seg['c'], float)
        h = np.array(seg['h'], float)
        l = np.array(seg['l'], float)
        
        feat = feat35(seg)
        if feat is None or len(feat) == 0: continue
        
        probs = model.predict(feat)
        
        for k in range(len(probs)):
            lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
            if hp > 0.90: continue
            longP = (lp >= 0.50) and (lp >= sp) and (lp >= hp)
            shortP = (sp >= 0.50) and (sp >= lp) and (sp >= hp)
            if longP and (not shortP or lp >= sp):
                day_buy += 1
            elif shortP:
                day_sell += 1
    
    total_buy += day_buy
    total_sell += day_sell
    print(f'Day {day+1}: buy={day_buy} sell={day_sell} total={day_buy+day_sell}')

print(f'\n总计:')
print(f'  买入: {total_buy} ({total_buy/(total_buy+total_sell)*100:.1f}%)')
print(f'  卖出: {total_sell} ({total_sell/(total_buy+total_sell)*100:.1f}%)')
print(f'  日均: {(total_buy+total_sell)/10:.0f}笔/天')
print(f'\n实盘估算 (仓位5 + 成交率40%):')
print(f'  预估: {(total_buy+total_sell)/10*0.4:.0f}笔/天')
print(f'  做多: {total_buy/10*0.4:.0f}笔/天')
print(f'  做空: {total_sell/10*0.4:.0f}笔/天')
