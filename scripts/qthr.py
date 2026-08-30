#!/usr/bin/env python3
import json, numpy as np, lightgbm as lgb
from feat_align import extract_ml_features_aligned

d=json.load(open('.cache_5m_60d.json',encoding='utf-8'))
candles=d['candles']
booster=lgb.Booster(model_file='ml_v6_results/model_v6_wf.txt')
all_ts=[candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start=min(all_ts); g_end=max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)

for thr in [0.30, 0.35, 0.40, 0.45, 0.50, 0.55, 0.60]:
    tot_buy=tot_sell=tot_hold=0; pnls_buy=[]; pnls_sell=[]
    for wi in range(10):
        ws=g_start+int(10*86400000)+int(wi*5*86400000); we=ws+int(5*86400000)
        if we>g_end: break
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
            for i in range(len(pr)):
                if pr[i,2]>0.9: tot_hold+=1; continue
                lp,sp_=pr[i,0],pr[i,1]
                if lp>thr and lp>=sp_:
                    tot_buy+=1; entry=float(cl[i]); tp=entry*1.08; sl=entry*0.90
                    je=min(i+13,len(cl)); ep=float(cl[je-1])
                    for j in range(i+1,je):
                        if cl[j]>=tp: ep=tp; break
                        if cl[j]<=sl: ep=sl; break
                    pnls_buy.append((ep/entry-1)*100-0.08)
                elif sp_>thr and sp_>lp:
                    tot_sell+=1; entry=float(cl[i]); tp=entry*0.92; sl=entry*1.10
                    je=min(i+13,len(cl)); ep=float(cl[je-1])
                    for j in range(i+1,je):
                        if cl[j]<=tp: ep=tp; break
                        if cl[j]>=sl: ep=sl; break
                    pnls_sell.append((1-ep/entry)*100-0.08)
                else: tot_hold+=1
    pb=np.array(pnls_buy); ps=np.array(pnls_sell); pnb=np.concatenate([pb,ps])
    if len(pb)>0 and len(pb[pb>0])>0 and len(pb[pb<0])>0 and pb[pb<0].sum()!=0:
        buy_pf=abs(pb[pb>0].sum())/(-pb[pb<0].sum()); buy_wr=np.mean(pb>0)*100
    else: buy_pf=0; buy_wr=0
    if len(ps)>0 and len(ps[ps>0])>0 and len(ps[ps<0])>0 and ps[ps<0].sum()!=0:
        sell_pf=abs(ps[ps>0].sum())/(-ps[ps<0].sum()); sell_wr=np.mean(ps>0)*100
    else: sell_pf=0; sell_wr=0
    if len(pnb)>0 and len(pnb[pnb>0])>0 and len(pnb[pnb<0])>0 and pnb[pnb<0].sum()!=0:
        tot_pf=abs(pnb[pnb>0].sum())/(-pnb[pnb<0].sum()); tot_wr=np.mean(pnb>0)*100
    else: tot_pf=0; tot_wr=0
    print(f"thr={thr:.2f} | buy={tot_buy:>5} sell={tot_sell:>5} hold={tot_hold:>6} | ratio={tot_buy/max(tot_sell,1):.2f} | buyPF={buy_pf:.2f} sellPF={sell_pf:.2f} totPF={tot_pf:.2f} | WR={tot_wr:.1f}% sig={len(pnb)}")
