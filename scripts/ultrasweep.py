#!/usr/bin/env python3
"""极简极速版: 单窗口粗扫 + 单窗口筛币"""
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_dyn.txt')
FEE = 0.08; MAX_POS = 5; COOLDOWN = 900; thr = 0.45

t0 = time.time()
d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
booster = lgb.Booster(model_file=MODEL)
all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start = min(all_ts); g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)

# 只用最后1个窗口
we = g_end; ws = we - int(5*86400000)
wd = {}
for sym in candles:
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
print(f'窗口 {time.time()-t0:.0f}s ({len(wd)}币)', flush=True)

def sim(wd, tp_pct, sl_pct, mh, dd_gate, dd_base):
    pnls = []
    for sym, data in wd.items():
        cl,pr = data['cl'],data['pr']
        for k in range(min(len(cl),len(pr))):
            if pr[k,2]>0.9: continue
            lp,sp_ = pr[k,0],pr[k,1]
            longP = lp>thr and lp>=sp_
            shortP = sp_>thr and sp_>lp
            if not longP and not shortP: continue
            d = 'buy' if longP else 'sell'
            entry = cl[k]
            if d=='buy': tp=entry*(1+tp_pct/100); sl=entry*(1-sl_pct/100)
            else: tp=entry*(1-tp_pct/100); sl=entry*(1+sl_pct/100)
            je = min(k+mh+1,len(cl)); ep = cl[je-1]
            for j in range(k+1,je):
                if d=='buy':
                    if cl[j]>=tp: ep=tp; break
                    if cl[j]<=sl: ep=sl; break
                else:
                    if cl[j]<=tp: ep=tp; break
                    if cl[j]>=sl: ep=sl; break
            pnl = ((ep/entry-1)*100-FEE) if d=='buy' else ((1-ep/entry)*100-FEE)
            pnls.append(pnl)
    if not pnls: return 0,0,0
    arr = np.array(pnls)
    w_arr = arr[arr>0]; l_arr = arr[arr<0]
    pf = abs(w_arr.sum()/l_arr.sum()) if len(l_arr)>0 and l_arr.sum()!=0 else 0
    return pf, np.mean(arr>0)*100, len(arr)

# Phase 1: 粗扫 (TP x SL x hold = 3x3x3 = 27组合)
print(f'\n扫参 (27组合)...')
results = []
best_pf = 0; best_params = None
for tp_m in [5, 8, 12, 15]:
    for sl_m in [4, 6, 8]:
        for mh in [12, 24]:
            pf, wr, ns = sim(wd, tp_m*0.5, sl_m*0.5, mh, 2.0, 0.4)
            results.append((tp_m, sl_m, mh, pf, wr, ns))
            if pf > best_pf: best_pf = pf; best_params = (tp_m, sl_m, mh, pf, wr, ns)
            print(f'  TP={tp_m}x SL={sl_m}x hold={mh*5}m -> PF={pf:.2f} WR={wr:.1f}% sig={ns}', flush=True)

print(f'\n最优: TP={best_params[0]}x SL={best_params[1]}x hold={best_params[2]*5}m PF={best_params[3]:.2f}')

# Phase 2: 筛币 (所有窗口)
print(f'\n筛币...')
tp_m, sl_m, mh = best_params[0], best_params[1], best_params[2]
tp_pct = tp_m*0.5; sl_pct = sl_m*0.5

coin_stats = {}
for sym in candles:
    c = candles[sym]
    if len(c.get('ts',[]))<200: continue
    all_pnls = []
    ts_full = np.array(c['ts'],int); cl_full = np.array(c['c'],float)
    h_full = np.array(c['h'],float); l_full = np.array(c['l'],float)
    o_full = np.array(c['o'],float); v_full = np.array(c.get('v',[0.0]*len(ts_full)),float)
    for i in range(int((g_end-g_start)/86400000-10)//5):
        ws2 = g_start+int(10*86400000)+int(i*5*86400000); we2 = ws2+int(5*86400000)
        if we2>g_end: break
        mask = (ts_full>=ws2)&(ts_full<we2); vi = np.where(mask)[0]
        if len(vi)<50: continue
        s_,e_ = vi[0],vi[-1]+1
        feat = extract_ml_features_aligned(ts_full[s_:e_],o_full[s_:e_],h_full[s_:e_],l_full[s_:e_],cl_full[s_:e_],v_full[s_:e_])
        if feat is None: continue
        feat = feat[:,:35]
        probs = booster.predict(feat, raw_score=True)
        mx = probs.max(axis=1,keepdims=True); ex = np.exp(probs-mx); pr = ex/ex.sum(axis=1,keepdims=True)
        for k in range(min(len(cl_full[s_:e_]),len(pr))):
            if pr[k,2]>0.9: continue
            lp,sp_ = pr[k,0],pr[k,1]
            longP = lp>thr and lp>=sp_
            shortP = sp_>thr and sp_>lp
            if not longP and not shortP: continue
            d = 'buy' if longP else 'sell'
            entry = cl_full[s_+k]
            if d=='buy': tp=entry*(1+tp_pct/100); sl=entry*(1-sl_pct/100)
            else: tp=entry*(1-tp_pct/100); sl=entry*(1+sl_pct/100)
            je = min(k+mh+1,e_-s_); ep = cl_full[s_+je-1]
            for j in range(k+1,je):
                if d=='buy':
                    if cl_full[s_+j]>=tp: ep=tp; break
                    if cl_full[s_+j]<=sl: ep=sl; break
                else:
                    if cl_full[s_+j]<=tp: ep=tp; break
                    if cl_full[s_+j]>=sl: ep=sl; break
            pnl = ((ep/entry-1)*100-FEE) if d=='buy' else ((1-ep/entry)*100-FEE)
            all_pnls.append(pnl)
    if len(all_pnls)<10: continue
    arr = np.array(all_pnls)
    w_arr = arr[arr>0]; l_arr = arr[arr<0]
    pf = abs(w_arr.sum()/l_arr.sum()) if len(l_arr)>0 and l_arr.sum()!=0 else 0
    if pf>=1.4:
        coin_stats[sym] = {'pf':round(pf,3),'wr':round(float(np.mean(arr>0)*100),1),'n':len(all_pnls)}

print(f'筛选: {len(coin_stats)}币 PF>=1.4')

sym_list = sorted(coin_stats.keys())
with open(os.path.join(HERE,'ml_v6_results','symbols_v6.json'),'w',encoding='utf-8') as f:
    json.dump({'pf14':sym_list,'stable':[]},f,ensure_ascii=False,indent=2)

smart = {'version':'v6-dyn-final','generated_at':time.strftime('%Y%m%d_%H%M'),'model':'model_v6_dyn',
         'categories':{'ml_pf14':{'label':'ML PF≥1.4 (动态MIN_EDGE)','desc':f'{len(coin_stats)}币','count':len(coin_stats),'coins':[]}}}
for sym in sym_list:
    info = coin_stats[sym]
    smart['categories']['ml_pf14']['coins'].append({'symbol':sym,'pf':info['pf'],'trades':info['n'],'wr':info['wr']})
with open(os.path.join(HERE,'..','frontend','smart_coins.json'),'w',encoding='utf-8') as f:
    json.dump(smart,f,ensure_ascii=False,indent=2)

print(f'symbols_v6.json: {len(sym_list)}币')
print(f'smart_coins.json: 更新完成')
print(f'总耗时 {time.time()-t0:.0f}s')
