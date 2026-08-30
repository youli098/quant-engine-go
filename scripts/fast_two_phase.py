#!/usr/bin/env python3
"""极速两阶段扫参 + 筛币"""
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_dyn.txt')
FEE=0.08

t0=time.time()
d=json.load(open(CACHE,encoding='utf-8'));candles=d['candles']
booster=lgb.Booster(model_file=MODEL)
booster.save_model(os.path.join(HERE,'ml_v6_results','model_v6.json'))
all_ts=[candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start=min(all_ts);g_end=max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)

# 只用最后一个窗口做粗扫
we=g_end; ws=we-int(5*86400000)
wd={}
for sym in candles:
    c=candles[sym]
    if len(c.get('ts',[]))<200:continue
    ts=np.array(c['ts'],int);mask=(ts>=ws)&(ts<we);vi=np.where(mask)[0]
    if len(vi)<50:continue
    s_,e_=vi[0],vi[-1]+1
    cl=np.array(c['c'],float)[s_:e_];h=np.array(c['h'],float)[s_:e_]
    l=np.array(c['l'],float)[s_:e_];o=np.array(c['o'],float)[s_:e_]
    v=np.array(c.get('v',[0.0]*len(ts)),float)[s_:e_]
    feat=extract_ml_features_aligned(ts[s_:e_],o,h,l,cl,v)
    if feat is None:continue
    feat=feat[:,:35]
    probs=booster.predict(feat,raw_score=True)
    mx=probs.max(axis=1,keepdims=True);ex=np.exp(probs-mx);pr=ex/ex.sum(axis=1,keepdims=True)
    wd[sym]={'cl':cl,'pr':pr}
print(f'窗口提取 {time.time()-t0:.0f}s ({len(wd)}币)',flush=True)

def sim(wd,thr,tp_pct,sl_pct,max_hold,dd_gate,dd_base,limit_coins=None):
    pnls=[]
    syms=limit_coins if limit_coins else wd.keys()
    for sym in syms:
        if sym not in wd:continue
        data=wd[sym];cl,pr=data['cl'],data['pr']
        for k in range(min(len(cl),len(pr))):
            if pr[k,2]>0.9:continue
            lp,sp_=pr[k,0],pr[k,1]
            longP=lp>thr and lp>=sp_
            shortP=sp_>thr and sp_>lp
            if not longP and not shortP:continue
            d='buy' if longP else 'sell'
            entry=cl[k]
            if d=='buy':
                tp=entry*(1+tp_pct/100);sl=entry*(1-sl_pct/100)
            else:
                tp=entry*(1-tp_pct/100);sl=entry*(1+sl_pct/100)
            je=min(k+max_hold+1,len(cl));ep=cl[je-1]
            for j in range(k+1,je):
                if d=='buy':
                    if cl[j]>=tp:ep=tp;break
                    if cl[j]<=sl:ep=sl;break
                else:
                    if cl[j]<=tp:ep=tp;break
                    if cl[j]>=sl:ep=sl;break
            pnl=((ep/entry-1)*100-FEE) if d=='buy' else ((1-ep/entry)*100-FEE)
            pnls.append(pnl)
    if not pnls:return 0,0,0
    arr=np.array(pnls)
    w_arr=arr[arr>0];l_arr=arr[arr<0]
    pf=abs(w_arr.sum()/l_arr.sum()) if len(l_arr)>0 and l_arr.sum()!=0 else 0
    return pf,np.mean(arr>0)*100,len(arr)

# Phase 1: 粗扫
print(f'\nPhase 1: 粗扫 (1窗口)...')
best_pf=0;best_params=None
results=[]
for thr in [0.40,0.45,0.50]:
    for tp_m in [8,12,15]:
        for sl_m in [6,8,10]:
            for mh in [12,24,36]:
                for dd_g in [1.5,2.0,2.5]:
                    for dd_b in [0.3,0.5]:
                        pf,wr,ns=sim(wd,thr,tp_m*0.5,sl_m*0.5,mh,dd_g,dd_b)
                        results.append((thr,tp_m,sl_m,mh,dd_g,dd_b,pf,wr,ns))
                        if pf>best_pf:best_pf=pf;best_params=(thr,tp_m,sl_m,mh,dd_g,dd_b,pf,wr,ns)

results.sort(key=lambda x:-x[6])
print(f'前10:')
for r in results[:10]:
    print(f'  thr={r[0]:.2f} TP={r[1]}x SL={r[2]}x hold={r[3]*5}m dd={r[4]}/{r[5]} -> PF={r[6]:.2f} WR={r[7]:.1f}% sig={r[8]}')

bp=best_params
print(f'\n最优粗扫: thr={bp[0]}, TP={bp[1]}x, SL={bp[2]}x, hold={bp[3]*5}m, dd={bp[4]}/{bp[5]}, PF={bp[6]:.2f}')
json.dump({'best':best_params,'top10':results[:10]},open('sweep_quick.json','w'),indent=2)

# Phase 2: 用最优参数在所有窗口筛币
print(f'\nPhase 2: 用最优参数筛币 (全量)...')
thr,tp_m,sl_m,mh,dd_g,dd_base=bp[0],bp[1],bp[2],bp[3],bp[4],bp[5]
tp_pct=tp_m*0.5;sl_pct=sl_m*0.5

coin_stats={}
for sym in candles:
    c=candles[sym]
    if len(c.get('ts',[]))<200:continue
    all_pnls=[]
    for i in range(int((g_end-g_start)/86400000-10)//5):
        ws2=g_start+int(10*86400000)+int(i*5*86400000);we2=ws2+int(5*86400000)
        if we2>g_end:break
        ts=np.array(c['ts'],int);mask=(ts>=ws2)&(ts<we2);vi=np.where(mask)[0]
        if len(vi)<50:continue
        s_,e_=vi[0],vi[-1]+1
        cl=np.array(c['c'],float)[s_:e_];h=np.array(c['h'],float)[s_:e_]
        l=np.array(c['l'],float)[s_:e_];o=np.array(c['o'],float)[s_:e_]
        v=np.array(c.get('v',[0.0]*len(ts)),float)[s_:e_]
        feat=extract_ml_features_aligned(ts[s_:e_],o,h,l,cl,v)
        if feat is None:continue
        feat=feat[:,:35]
        probs=booster.predict(feat,raw_score=True)
        mx=probs.max(axis=1,keepdims=True);ex=np.exp(probs-mx);pr=ex/ex.sum(axis=1,keepdims=True)
        for k in range(min(len(cl),len(pr))):
            if pr[k,2]>0.9:continue
            lp,sp_=pr[k,0],pr[k,1]
            longP=lp>thr and lp>=sp_
            shortP=sp_>thr and sp_>lp
            if not longP and not shortP:continue
            d='buy' if longP else 'sell'
            entry=cl[k]
            if d=='buy':
                tp=entry*(1+tp_pct/100);sl=entry*(1-sl_pct/100)
            else:
                tp=entry*(1-tp_pct/100);sl=entry*(1+sl_pct/100)
            je=min(k+mh+1,len(cl));ep=cl[je-1]
            for j in range(k+1,je):
                if d=='buy':
                    if cl[j]>=tp:ep=tp;break
                    if cl[j]<=sl:ep=sl;break
                else:
                    if cl[j]<=tp:ep=tp;break
                    if cl[j]>=sl:ep=sl;break
            pnl=((ep/entry-1)*100-FEE) if d=='buy' else ((1-ep/entry)*100-FEE)
            all_pnls.append(pnl)
    if len(all_pnls)<20:continue
    arr=np.array(all_pnls)
    w_arr=arr[arr>0];l_arr=arr[arr<0]
    pf=abs(w_arr.sum()/l_arr.sum()) if len(l_arr)>0 and l_arr.sum()!=0 else 0
    if pf>=1.4:
        wr=np.mean(arr>0)*100
        coin_stats[sym]={'pf':round(pf,3),'wr':round(wr,1),'n':len(all_pnls)}

print(f'筛选结果: {len(coin_stats)}币 PF>=1.4')

# 保存
sym_list=sorted(coin_stats.keys())
with open(os.path.join(HERE,'ml_v6_results','symbols_v6.json'),'w',encoding='utf-8') as f:
    json.dump({'pf14':sym_list,'stable':[]},f,ensure_ascii=False,indent=2)
print(f'symbols_v6.json: {len(sym_list)}币')

smart={'version':'v6-dyn-filtered','generated_at':time.strftime('%Y%m%d_%H%M'),'model':'model_v6_dyn','categories':{'ml_pf14':{'label':'ML PF≥1.4 (动态MIN_EDGE+时间衰减+粗扫参数)','desc':f'两阶段筛选 {len(coin_stats)}币','count':len(coin_stats),'coins':[]}}}
for sym in sym_list:
    info=coin_stats[sym]
    smart['categories']['ml_pf14']['coins'].append({'symbol':sym,'pf':info['pf'],'trades':info['n'],'wr':info['wr']})
with open(os.path.join(HERE,'..','frontend','smart_coins.json'),'w',encoding='utf-8') as f:
    json.dump(smart,f,ensure_ascii=False,indent=2)
print(f'smart_coins.json 更新完成')
print(f'\n总耗时 {time.time()-t0:.0f}s')
