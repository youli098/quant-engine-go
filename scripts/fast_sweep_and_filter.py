#!/usr/bin/env python3
"""极速扫参 + 重新筛选币种 + 更新前端 (盈利回撤+最大持仓)"""
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_dyn.txt')
OUT_JSON = os.path.join(HERE, 'ml_v6_results', 'model_v6.json')
RESULT_FILE = os.path.join(HERE, 'sweep_sltp_dd.json')
FEE = 0.08; MAX_POS = 5; COOLDOWN = 900

t0 = time.time()
d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
booster = lgb.Booster(model_file=MODEL)
booster.save_model(OUT_JSON)
print(f'模型导出: {OUT_JSON} ({os.path.getsize(OUT_JSON)//1024}KB)', flush=True)

all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start = min(all_ts)
g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)

# 全窗口预提取+预预测
windows = []
for i in range(int((g_end-g_start)/86400000-10)//5):
    ws = g_start+int(10*86400000)+int(i*5*86400000); we = ws+int(5*86400000)
    if we <= g_end: windows.append((ws,we))

all_data = []
for wi, (ws,we) in enumerate(windows):
    ad = {}
    for sym in candles:
        try:
            c = candles[sym]
            if len(c.get('ts',[]))<200: continue
            ts = np.array(c['ts'],int); o = np.array(c['o'],float); h = np.array(c['h'],float)
            l = np.array(c['l'],float); cl = np.array(c['c'],float); v = np.array(c.get('v',[0.0]*len(ts)),float)
            mask = (ts>=ws)&(ts<we); vi = np.where(mask)[0]
            if len(vi)<50: continue
            s,e = vi[0],vi[-1]+1
            feat = extract_ml_features_aligned(ts[s:e],o[s:e],h[s:e],l[s:e],cl[s:e],v[s:e])
            if feat is None: continue
            feat = feat[:,:35]
            probs = booster.predict(feat,raw_score=True)
            mx = probs.max(axis=1,keepdims=True); ex = np.exp(probs-mx); pr = ex/ex.sum(axis=1,keepdims=True)
            ad[sym] = {'cl':cl[s:e], 'pr':pr[:len(cl[s:e])]}
        except: pass
    all_data.append(ad)
    print(f'  窗口{wi+1}/{len(windows)} ({len(ad)}币)', flush=True)
print(f'预提取+预测 {time.time()-t0:.0f}s', flush=True)

# 单币PF计算 (用于筛选)
def coin_pf_single(wd, thr, tp_pct, sl_pct, max_hold, dd_gate, dd_base):
    res = {}
    for sym, data in wd.items():
        cl, pr = data['cl'], data['pr']
        n = min(len(cl), len(pr))
        if n < 30: continue
        pnls = []; n_long = 0; n_short = 0
        pos_until = 0; cd_until = 0; n_pos = 0
        for k in range(n):
            ts = k*300000
            if ts > pos_until: n_pos = max(0, n_pos-1)
            if ts < cd_until: continue
            if n_pos >= MAX_POS: continue
            if pr[k,2] > 0.9: continue
            lp, sp_ = pr[k,0], pr[k,1]
            longP = lp>thr and lp>=sp_
            shortP = sp_>thr and sp_>lp
            if not longP and not shortP: continue
            d = 'buy' if longP else 'sell'
            entry = cl[k]
            if d=='buy':
                tp = entry*(1+tp_pct/100); sl = entry*(1-sl_pct/100)
            else:
                tp = entry*(1-tp_pct/100); sl = entry*(1+sl_pct/100)
            je = min(k+max_hold+1, n); ep = cl[je-1]
            peak = 0.0
            for j in range(k+1, je):
                if d=='buy':
                    pnl_j = (cl[j]/entry-1)*100
                    if cl[j]>=tp: ep=tp; break
                    if cl[j]<=sl: ep=sl; break
                    if pnl_j>peak: peak=pnl_j
                    if peak>=dd_gate and peak>0 and (peak-pnl_j)/peak > dd_base:
                        ep=cl[j]; break
                else:
                    pnl_j = (1-cl[j]/entry)*100
                    if cl[j]<=tp: ep=tp; break
                    if cl[j]>=sl: ep=sl; break
                    if pnl_j>peak: peak=pnl_j
                    if peak>=dd_gate and peak>0 and (peak-pnl_j)/peak > dd_base:
                        ep=cl[j]; break
            pnl = ((ep/entry-1)*100-FEE) if d=='buy' else ((1-ep/entry)*100-FEE)
            pnls.append(pnl)
            if d=='buy': n_long+=1
            else: n_short+=1
            pos_until = ts + max_hold*300000
            cd_until = pos_until + COOLDOWN*1000
            n_pos += 1
        if len(pnls) < 10: continue
        arr = np.array(pnls)
        w_arr = arr[arr>0]; l_arr = arr[arr<0]
        pf = abs(w_arr.sum()/l_arr.sum()) if len(l_arr)>0 and l_arr.sum()!=0 else 0
        wr = np.mean(arr>0)*100 if len(arr)>0 else 0
        if pf >= 1.4 and len(pnls) >= 10 and n_long>=3 and n_short>=3:
            res[sym] = {'pf':round(pf,3),'wr':round(wr,1),'n':len(pnls),
                        'buy_pf':round(float(np.mean(w_arr)) if len(w_arr)>0 else 0,3),
                        'sell_pf':round(float(np.mean(l_arr)) if len(l_arr)>0 else 0,3)}
    return res

# 全量扫参: thr × TP × SL × hold × dd_gate × dd_base
print(f'\n{"="*90}')
print(f'全量扫参: thr × TP × SL × hold × dd_gate × dd_base')
print(f'{"="*90}')

results = []
for thr in [0.40, 0.45, 0.50]:
    for tp_mult in [8, 12, 15]:
        for sl_mult in [6, 8, 10]:
            for mh in [12, 24, 36]:
                for dd_gate in [1.5, 2.0, 2.5]:
                    for dd_base in [0.3, 0.4, 0.5]:
                        tp_pct = tp_mult * 0.5
                        sl_pct = sl_mult * 0.5
                        # 筛选币种
                        coin_res = coin_pf_single(all_data[-1], thr, tp_pct, sl_pct, mh, dd_gate, dd_base)
                        # 全量回测
                        all_pnls = []
                        for wd in all_data:
                            for sym, data in wd.items():
                                cl, pr = data['cl'], data['pr']
                                n = min(len(cl), len(pr))
                                if n < 30: continue
                                for k in range(n):
                                    if pr[k,2]>0.9: continue
                                    lp,sp_ = pr[k,0],pr[k,1]
                                    longP=lp>thr and lp>=sp_
                                    shortP=sp_>thr and sp_>lp
                                    if not longP and not shortP: continue
                                    d='buy' if longP else 'sell'
                                    entry=cl[k]
                                    if d=='buy':
                                        tp=entry*(1+tp_pct/100); sl=entry*(1-sl_pct/100)
                                    else:
                                        tp=entry*(1-tp_pct/100); sl=entry*(1+sl_pct/100)
                                    je=min(k+mh+1,n); ep=cl[je-1]
                                    for j in range(k+1,je):
                                        if d=='buy':
                                            if cl[j]>=tp:ep=tp;break
                                            if cl[j]<=sl:ep=sl;break
                                        else:
                                            if cl[j]<=tp:ep=tp;break
                                            if cl[j]>=sl:ep=sl;break
                                    pnl=((ep/entry-1)*100-FEE if d=='buy' else(1-ep/entry)*100-FEE)
                                    all_pnls.append(pnl)
                        if all_pnls:
                            arr=np.array(all_pnls)
                            w_arr=arr[arr>0]; l_arr=arr[arr<0]
                            pf=abs(w_arr.sum()/l_arr.sum()) if len(l_arr)>0 and l_arr.sum()!=0 else 0
                            wr=np.mean(arr>0)*100
                        else: pf=0; wr=0
                        results.append((thr,tp_mult,sl_mult,mh,dd_gate,dd_base,pf,wr,len(all_pnls),len(coin_res)))
                        if pf > 1.3:
                            print(f'  thr={thr:.2f} TP={tp_mult}x SL={sl_mult}x hold={mh*5}m dd={dd_gate}/{dd_base} -> PF={pf:.2f} WR={wr:.1f}% sig={len(all_pnls)} coins={len(coin_res)}')

results.sort(key=lambda x:-x[6])
print(f'\n前15名:')
for r in results[:15]:
    print(f'thr={r[0]:.2f} TP={r[1]}x SL={r[2]}x hold={r[3]*5}m dd={r[4]}/{r[5]} -> PF={r[6]:.2f} WR={r[7]:.1f}% sig={r[8]} coins={r[9]}')

json.dump([{'thr':r[0],'tp_mult':r[1],'sl_mult':r[2],'hold_m':r[3]*5,'dd_gate':r[4],'dd_base':r[5],'pf':r[6],'wr':r[7],'sig':r[8],'coins':r[9]} for r in results], open(RESULT_FILE,'w',encoding='utf-8'), indent=2)
print(f'\n保存: {RESULT_FILE}')

# 用最优参数重新筛选币种
best = results[0]
print(f'\n{"="*90}')
print(f'用最优参数筛选币种: thr={best[0]}, TP={best[1]}x, SL={best[2]}x, hold={best[3]*5}m, dd={best[4]}/{best[5]}')
print(f'{"="*90}')

final_coins = coin_pf_single(all_data[-1], best[0], best[1]*0.5, best[2]*0.5, best[3], best[4], best[5])
print(f'筛选结果: {len(final_coins)} 币 PF>=1.4')

# 更新 symbols_v6.json
sym_list = sorted(final_coins.keys())
with open(os.path.join(HERE, 'ml_v6_results', 'symbols_v6.json'), 'w', encoding='utf-8') as f:
    json.dump({'pf14': sym_list, 'stable': []}, f, ensure_ascii=False, indent=2)
print(f'symbols_v6.json 更新: {sym_list[:5]}... ({len(sym_list)}币)')

# 更新 smart_coins.json
smart_coins = {'version':'v6-dyn-aligned','generated_at':f'dyn-{time.strftime("%Y%m%d")}','model':'model_v6_dyn.json','categories':{'ml_pf14':{'label':'ML PF≥1.4 (动态MIN_EDGE+时间衰减)','desc':f'新模型筛选 {len(final_coins)}币','count':len(final_coins),'coins':[]}}}
for sym in sym_list:
    info = final_coins[sym]
    smart_coins['categories']['ml_pf14']['coins'].append({'symbol':sym,'pf':info['pf'],'trades':info['n'],'wr':info['wr'],'buy_pf':info['buy_pf'],'sell_pf':info['sell_pf']})

frontend_path = os.path.join(HERE, '..', 'frontend', 'smart_coins.json')
with open(frontend_path, 'w', encoding='utf-8') as f:
    json.dump(smart_coins, f, ensure_ascii=False, indent=2)
print(f'smart_coins.json 更新: {len(final_coins)}币 -> {frontend_path}')
print(f'\n总耗时 {time.time()-t0:.0f}s')
