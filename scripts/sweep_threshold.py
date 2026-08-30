#!/usr/bin/env python3
import json, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

d=json.load(open('.cache_5m_60d.json',encoding='utf-8'))
candles=d['candles']
booster=lgb.Booster(model_file='ml_v6_results/model_v6_wf.txt')
all_ts=[candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start=min(all_ts); g_end=max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)

def run(thr):
    tot_buy=tot_sell=tot_hold=0
    pnls_buy=[]; pnls_sell=[]
    nwin=0
    for wi in range(int((g_end-g_start)/86400000-10)//5):
        ws=g_start+int(10*86400000)+int(wi*5*86400000); we=ws+int(5*86400000)
        if we>g_end: break
        nwin+=1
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
            lp,sp_,hp=pr[:,0],pr[:,1],pr[:,2]
            atr=feat[:,6]
            for i in range(len(pr)):
                if hp[i]>0.9: tot_hold+=1; continue
                longP=bool(lp[i]>thr and lp[i]>=sp_[i])
                shortP=bool(sp_[i]>thr and sp_[i]>lp[i])
                atr_v=float(atr[i]) if float(atr[i])>0 else 1.0
                if longP and not shortP:
                    tot_buy+=1
                    entry=float(cl[i]); sl=entry*(1-10.0/100); tp=entry*(1+8.0/100)
                    je=min(i+13,len(cl)); ep=float(cl[je-1])
                    for j in range(i+1,je):
                        if cl[j]>=tp: ep=tp; break
                        if cl[j]<=sl: ep=sl; break
                    pnls_buy.append((ep/entry-1)*100-0.08)
                elif shortP and not longP:
                    tot_sell+=1
                    entry=float(cl[i]); sl=entry*(1+10.0/100); tp=entry*(1-8.0/100)
                    je=min(i+13,len(cl)); ep=float(cl[je-1])
                    for j in range(i+1,je):
                        if cl[j]<=tp: ep=tp; break
                        if cl[j]>=sl: ep=sl; break
                    pnls_sell.append((1-ep/entry)*100-0.08)
                else: tot_hold+=1
    pb=np.array(pnls_buy); ps=np.array(pnls_sell); pnb=np.concatenate([pb,ps])
    total=tot_buy+tot_sell+tot_hold
    buy_pf=float(abs(pb[pb>0].sum())/max(-pb[pb<0].sum(),1e-9)) if len(pb[pb>0])>0 and len(pb[pb<0])>0 else 0
    sell_pf=float(abs(ps[ps>0].sum())/max(-ps[ps<0].sum(),1e-9)) if len(ps[ps>0])>0 and len(ps[ps<0])>0 else 0
    tot_pf=float(abs(pnb[pnb>0].sum())/max(-pnb[pnb<0].sum(),1e-9)) if len(pnb[pnb>0])>0 and len(pnb[pnb<0])>0 else 0
    return {
        'thr':thr,'nwin':nwin,'total':total,
        'buy':tot_buy,'sell':tot_sell,'hold':tot_hold,
        'buy_pf':buy_pf,'sell_pf':sell_pf,'tot_pf':tot_pf,
        'buy_wr':float(np.mean(pb>0)*100) if len(pb)>0 else 0,
        'sell_wr':float(np.mean(ps>0)*100) if len(ps)>0 else 0,
        'tot_wr':float(np.mean(pnb>0)*100) if len(pnb)>0 else 0,
        'n_sig':len(pnb),'ratio':tot_buy/max(tot_sell,1)
    }

print("阈值 | 做多 | 做空 | 观望 | 多空比 | 做多PF | 做空PF | 总PF | 总WR% | 信号数")
print("-"*90)
for thr in [0.30, 0.35, 0.40, 0.45, 0.50, 0.55, 0.60]:
    r=run(thr)
    print(f"{thr:.2f}  | {r['buy']:>5} | {r['sell']:>5} | {r['hold']:>6} | {r['ratio']:>5.2f} | {r['buy_pf']:>5.2f} | {r['sell_pf']:>5.2f} | {r['tot_pf']:>5.2f} | {r['tot_wr']:>5.1f} | {r['n_sig']:>5}")
