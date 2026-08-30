#!/usr/bin/env python3
"""验证新模型+新参数(对齐Go实盘)的多空比和PF"""
import json, numpy as np, lightgbm as lgb
from feat_align import extract_ml_features_aligned

d=json.load(open('.cache_5m_60d.json',encoding='utf-8'))
candles=d['candles']
booster=lgb.Booster(model_file='ml_v6_results/model_v6_wf.txt')

def go_dynamic(conf, atr):
    """对齐Go dynamicParams: SL=confidence分档, TP=ATR×8"""
    if conf>0.7: return max(12.0*atr, 1.5), min(8.0*atr, 12.0)
    elif conf>0.55: return max(10.0*atr, 1.5), min(8.0*atr, 12.0)
    elif conf>0.4: return max(8.0*atr, 1.5), min(8.0*atr, 12.0)
    else: return max(6.0*atr, 1.5), min(8.0*atr, 12.0)

def simulate_trade(entry, direction, sl_pct, tp_pct, cl, start, max_hold):
    sl = entry*(1-sl_pct/100) if direction=='buy' else entry*(1+sl_pct/100)
    tp = entry*(1+tp_pct/100) if direction=='buy' else entry*(1-tp_pct/100)
    je=min(start+max_hold+1,len(cl))
    for j in range(start+1,je):
        if direction=='buy':
            if cl[j]>=tp: return (tp/entry-1)*100-0.08
            if cl[j]<=sl: return (sl/entry-1)*100-0.08
        else:
            if cl[j]<=tp: return (1-tp/entry)*100-0.08
            if cl[j]>=sl: return (1-sl/entry)*100-0.08
    ep=cl[je-1]
    return (ep/entry-1)*100-0.08 if direction=='buy' else (1-ep/entry)*100-0.08

tot_buy=tot_sell=tot_hold=0
pnls_buy=[]; pnls_sell=[]; avg_lp_long=[]; avg_sp_long=[]; avg_lp_short=[]; avg_sp_short=[]
PROGRESS=5000; cnt=0
for sym in candles:
    c=candles[sym]
    if len(c.get('ts',[]))<200: continue
    ts=np.array(c['ts'],int);o=np.array(c['o'],float);h=np.array(c['h'],float)
    l=np.array(c['l'],float);cl=np.array(c['c'],float);v=np.array(c.get('v',[0.0]*len(ts)),float)
    f=extract_ml_features_aligned(ts,o,h,l,cl,v)
    if f is None: continue
    feat=f[:,:35]
    probs=booster.predict(feat,raw_score=True)
    mx=probs.max(axis=1,keepdims=True);ex=np.exp(probs-mx);pr=ex/ex.sum(axis=1,keepdims=True)
    lp,sp_,hp=pr[:,0],pr[:,1],pr[:,2]
    atr=f[:,6]
    for i in range(len(pr)):
        if hp[i]>0.9: tot_hold+=1; continue
        thr=0.5; longP=lp[i]>thr and lp[i]>=sp_[i]; shortP=sp_[i]>thr and sp_[i]>lp[i]
        atr_v=atr[i]
        if longP and not shortP:
            tot_buy+=1
            sl_,tp_=go_dynamic(lp[i],atr_v)
            pnl=simulate_trade(cl[i],'buy',sl_,tp_,cl,i,12)
            pnls_buy.append(pnl); avg_lp_long.append(lp[i]); avg_sp_long.append(sp_[i])
        elif shortP and not longP:
            tot_sell+=1
            sl_,tp_=go_dynamic(sp_[i],atr_v)
            pnl=simulate_trade(cl[i],'sell',sl_,tp_,cl,i,12)
            pnls_sell.append(pnl); avg_lp_short.append(lp[i]); avg_sp_short.append(sp_[i])
        else: tot_hold+=1
    cnt+=1
    if cnt%PROGRESS==0: print(f"  {cnt}币 buy={tot_buy} sell={tot_sell} hold={tot_hold}",flush=True)

total=tot_buy+tot_sell+tot_hold
pb=np.array(pnls_buy); ps=np.array(pnls_sell); pnb=np.concatenate([pb,ps])
print()
print("="*70)
print(f"新模型(对齐Go特征35维) + 阈值0.5 + TP×8 + 持仓60m")
print("="*70)
print(f"做多:{tot_buy}({100*tot_buy/total:.1f}%)  做空:{tot_sell}({100*tot_sell/total:.1f}%)  观望:{tot_hold}({100*tot_hold/total:.1f}%)")
print(f"多空比: {tot_buy/tot_sell:.2f} : 1")
print(f"做多平均 lp={np.mean(avg_lp_long):.3f} sp={np.mean(avg_sp_long):.3f}")
print(f"做空平均 lp={np.mean(avg_lp_short):.3f} sp={np.mean(avg_sp_short):.3f}")
print(f"做多 WR={100*np.mean(pb>0):.1f}% PF={abs(pb[pb>0].sum())/max(-pb[pb<0].sum(),1e-9):.2f}")
print(f"做空 WR={100*np.mean(ps>0):.1f}% PF={abs(ps[ps>0].sum())/max(-ps[ps<0].sum(),1e-9):.2f}")
print(f"总计 WR={100*np.mean(pnb>0):.1f}% PF={abs(pnb[pnb>0].sum())/max(-pnb[pnb<0].sum(),1e-9):.2f}")
