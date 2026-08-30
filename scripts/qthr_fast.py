#!/usr/bin/env python3
"""极速阈值扫描: 预提取一次, 只变阈值"""
import json, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

d=json.load(open('.cache_5m_60d.json',encoding='utf-8')); candles=d['candles']
booster=lgb.Booster(model_file='ml_v6_results/model_v6_wf.txt')
all_ts=[candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start=min(all_ts); g_end=max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)

# 预提取: 10窗口 × 全量币 → probs + cl
all_windows=[]
for wi in range(10):
    ws=g_start+int(10*86400000)+int(wi*5*86400000); we=ws+int(5*86400000)
    if we>g_end: break
    window_data={}
    for sym in candles:
        c=candles[sym]
        if len(c.get('ts',[]))<200: continue
        ts=np.array(c['ts'],int);o=np.array(c['o'],float);h=np.array(c['h'],float)
        l=np.array(c['l'],float);cl=np.array(c['c'],float);v=np.array(c.get('v',[0.0]*len(ts)),float)
        mask=(ts>=ws)&(ts<we); vi=np.where(mask)[0]
        if len(vi)<50: continue
        s,e=vi[0],vi[-1]+1
        feat=extract_ml_features_aligned(ts[s:e],o[s:e],h[s:e],l[s:e],cl[s:e],v[s:e])
        if feat is None: continue
        feat=feat[:,:35]
        probs=booster.predict(feat,raw_score=True)
        mx=probs.max(axis=1,keepdims=True);ex=np.exp(probs-mx);pr=ex/ex.sum(axis=1,keepdims=True)
        window_data[sym]={'cl':cl[s:e],'pr':pr}
    all_windows.append(window_data)
    print(f"窗口{wi+1} ({len(window_data)}币)",flush=True)

print(f"\n预提取完成, 开始扫阈值...")
print(f"{'阈值':>5}|{'做多':>6}{'做空':>6}{'观望':>7}|{'多空比':>6}|{'做多PF':>7}{'做空PF':>7}{'总PF':>7}|{'WR%':>6}{'信号':>6}")
print("-"*85)

for thr in [0.30,0.35,0.40,0.45,0.50,0.55,0.60]:
    tb=ts=th=0; pnls_b=[]; pnls_s=[]
    for wd in all_windows:
        for sym,data in wd.items():
            cl,pr=data['cl'],data['pr']; n=min(len(cl),len(pr))
            for i in range(n):
                if pr[i,2]>0.9: th+=1; continue
                lp,sp_=pr[i,0],pr[i,1]
                if lp>thr and lp>=sp_:
                    tb+=1; entry=cl[i]; tp=entry*1.08; sl=entry*0.90
                    je=min(i+13,len(cl)); ep=cl[je-1]
                    for j in range(i+1,je):
                        if cl[j]>=tp: ep=tp; break
                        if cl[j]<=sl: ep=sl; break
                    pnls_b.append((ep/entry-1)*100-0.08)
                elif sp_>thr and sp_>lp:
                    ts+=1; entry=cl[i]; tp=entry*0.92; sl=entry*1.10
                    je=min(i+13,len(cl)); ep=cl[je-1]
                    for j in range(i+1,je):
                        if cl[j]<=tp: ep=tp; break
                        if cl[j]>=sl: ep=sl; break
                    pnls_s.append((1-ep/entry)*100-0.08)
                else: th+=1
    pb=np.array(pnls_b); ps=np.array(pnls_s); pnb=np.concatenate([pb,ps])
    bpf=abs(pb[pb>0].sum())/(-pb[pb<0].sum()) if len(pb[pb>0])>0 and len(pb[pb<0])>0 and pb[pb<0].sum()!=0 else 0
    spf=abs(ps[ps>0].sum())/(-ps[ps<0].sum()) if len(ps[ps>0])>0 and len(ps[ps<0])>0 and ps[ps<0].sum()!=0 else 0
    tpf=abs(pnb[pnb>0].sum())/(-pnb[pnb<0].sum()) if len(pnb[pnb>0])>0 and len(pnb[pnb<0])>0 and pnb[pnb<0].sum()!=0 else 0
    twr=np.mean(pnb>0)*100 if len(pnb)>0 else 0
    print(f"{thr:>4.2f} | {tb:>5} {ts:>5} {th:>6} | {tb/max(ts,1):>5.2f} | {bpf:>6.2f} {spf:>6.2f} {tpf:>6.2f} | {twr:>5.1f} {len(pnb):>5}")
