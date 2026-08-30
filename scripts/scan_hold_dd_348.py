#!/usr/bin/env python3
"""极速扫描: MAX_HOLD x DD门槛 x DD基数 (只用348筛选币, 阈值0.45)"""
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.join(os.path.dirname(os.path.abspath(__file__)))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')
FEE = 0.08

t0 = time.time()
d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
booster = lgb.Booster(model_file=MODEL)

# 348 筛选币
syms_348 = json.load(open(os.path.join(HERE, 'ml_v6_results', 'symbols_v6.json')))['pf14']
print(f'348 筛选币', flush=True)

all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start = min(all_ts)
g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)

# 只用最后1个窗口
we = g_end; ws = we - int(5*86400000)
wd = {}
for sym in syms_348:
    if sym not in candles: continue
    c = candles[sym]
    if len(c.get('ts',[]))<200: continue
    ts = np.array(c['ts'],int); mask = (ts>=ws)&(ts<we); vi = np.where(mask)[0]
    if len(vi)<50: continue
    s_,e_ = vi[0],vi[-1]+1
    cl = np.array(c['c'],float)[s_:e_]; h = np.array(c['h'],float)[s_:e_]
    l = np.array(c['l'],float)[s_:e_]; o = np.array(c['o'],float)[s_:e_]
    v = np.array(c.get('v',[0.0]*len(ts)),float)[s_:e_]
    feat = extract_ml_features_aligned(ts[s_:e_],o,h,l,cl,v)
    if feat is None: continue
    feat = feat[:,:35]
    probs = booster.predict(feat, raw_score=True)
    mx = probs.max(axis=1,keepdims=True); ex = np.exp(probs-mx); pr = ex/ex.sum(axis=1,keepdims=True)
    wd[sym] = {'cl':cl, 'pr':pr[:len(cl)]}

print(f'预提取+预测 {time.time()-t0:.0f}s ({len(wd)}/{len(syms_348)}币)', flush=True)

def sim(wd, max_hold_bars, dd_gate, dd_base):
    pnls = []
    for sym, data in wd.items():
        cl, pr = data['cl'], data['pr']
        n = min(len(cl), len(pr))
        for k in range(n):
            if pr[k,2] > 0.9: continue
            lp, sp_ = pr[k,0], pr[k,1]
            longP = lp>0.45 and lp>=sp_
            shortP = sp_>0.45 and sp_>lp
            if not longP and not shortP: continue
            d = 'buy' if longP else 'sell'
            entry = cl[k]
            if d=='buy': tp=entry*1.08; sl=entry*0.90
            else: tp=entry*0.92; sl=entry*1.10
            je = min(k+max_hold_bars+1, n); ep = cl[je-1]
            peak = 0.0
            for j in range(k+1, je):
                if d=='buy':
                    pnl_j = (cl[j]/entry-1)*100
                    if cl[j]>=tp: ep=tp; break
                    if cl[j]<=sl: ep=sl; break
                    if pnl_j > peak: peak = pnl_j
                    if peak >= dd_gate and (peak-pnl_j)/peak > dd_base:
                        ep = cl[j]; break
                else:
                    pnl_j = (1-cl[j]/entry)*100
                    if cl[j]<=tp: ep=tp; break
                    if cl[j]>=sl: ep=sl; break
                    if pnl_j > peak: peak = pnl_j
                    if peak >= dd_gate and (peak-pnl_j)/peak > dd_base:
                        ep = cl[j]; break
            pnl = ((ep/entry-1)*100-FEE) if d=='buy' else ((1-ep/entry)*100-FEE)
            pnls.append(pnl)
    if not pnls: return 0,0,0
    arr = np.array(pnls)
    w_arr = arr[arr>0]; l_arr = arr[arr<0]
    pf = abs(w_arr.sum()/l_arr.sum()) if len(l_arr)>0 and l_arr.sum()!=0 else 0
    return pf, np.mean(arr>0)*100, len(arr)

print(f'\n{"="*80}')
print(f'348筛选币 + 阈值0.45 + MAX_HOLD x DD扫描')
print(f'{"="*80}')
print(f'{"持仓":>5}|{"DD门槛":>6}{"DD基数":>6}|{"PF":>6}{"WR%":>6}{"信号":>6}')
print("-"*50)

results = []
for mh in [6, 12, 18, 24, 36, 48]:  # 30m~240m
    for dd_g in [1.0, 1.5, 2.0, 2.5]:
        for dd_b in [0.2, 0.3, 0.4, 0.5]:
            pf, wr, ns = sim(wd, mh, dd_g, dd_b)
            results.append((mh, dd_g, dd_b, pf, wr, ns))
            if pf > 1.5:
                print(f'{mh*5:>4}m | {dd_g:>5.1f}% {dd_b:>5.1f} | {pf:>5.2f} {wr:>5.1f} {ns:>6}')

results.sort(key=lambda x:-x[3])
print(f'\n前10名:')
for r in results[:10]:
    print(f'持仓={r[0]*5}m DD={r[1]}/{r[2]} -> PF={r[3]:.2f} WR={r[4]:.1f}% sig={r[5]}')

best = results[0]
print(f'\n最优: 持仓={best[0]*5}m DD={best[1]}/{best[2]} PF={best[3]:.2f}')
print(f'耗时 {time.time()-t0:.0f}s')
