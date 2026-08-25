#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""最小v6 OOS验证脚本 — lgb.Booster原生predict"""
import json, os
import numpy as np
import lightgbm as lgb

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(BASE, '.cache_5m_60d.json')
MODEL = os.path.join(BASE, 'ml_v6_results', 'model_v6.txt')
THRESH = os.path.join(BASE, 'ml_v6_results', 'thresholds_go.json')

FEE = 0.04; SL_L = 12; SL_S = 8; TP_M = 5; SL_FLOOR = 3; MAX_HOLD = 120

def ema(s,p):
    if len(s)<p: return np.zeros(len(s))
    k=2/(p+1); out=np.zeros(len(s)); out[p-1]=np.mean(s[:p])
    for i in range(p,len(s)): out[i]=s[i]*k+out[i-1]*(1-k)
    return out

def feat(c):
    n=len(c['ts'])
    if n<80: return None
    cl=np.array(c['c'],dtype=np.float64); o=np.array(c['o'],dtype=np.float64)
    h=np.array(c['h'],dtype=np.float64); l=np.array(c['l'],dtype=np.float64)
    e20=ema(cl,20); e50=ema(cl,50); e80=ema(cl,80)
    bm=np.zeros(n); bs=np.zeros(n)
    for i in range(20,n): bm[i]=np.mean(cl[i-20:i]); bs[i]=np.std(cl[i-20:i])
    f=np.zeros((n,35),dtype=np.float64)
    f[:,0]=np.where(e20>1e-10,(cl-e20)/np.where(e20>1e-10,e20,1)*100,0)
    f[:,1]=np.where(e50>1e-10,(cl-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,2]=np.where(e80>1e-10,(cl-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,10]=np.where(bm>1e-10,(bm-2*bs)/np.where(bm>1e-10,bm,1)*100,0)
    return np.nan_to_num(f,0)

def main():
    b=lgb.Booster(model_file=MODEL)
    th=json.load(open(THRESH,encoding='utf-8'))
    gl,gs=th['global']['long'],th['global']['short']
    pc=th.get('per_coin',{})
    d=json.load(open(CACHE,encoding='utf-8')); cd=d['candles']
    
    g0=min(v['ts'][0] for v in cd.values() if len(v['ts'])>100)
    oos=g0+60*86400000; oos_end=oos+30*86400000
    
    stats={}; all_pnls=[]
    for sym in sorted(cd):
        c=cd[sym]; n=len(c['ts'])
        if n<200: continue
        ts=np.array(c['ts']); cl=np.array(c['c'],dtype=np.float64)
        h=np.array(c['h'],dtype=np.float64); l=np.array(c['l'],dtype=np.float64)
        fe=feat(c)
        if fe is None: continue
        mask=(ts>=oos)&(ts<oos_end); vi=np.where(mask)[0]
        if len(vi)<50: continue
        lt=pc.get(sym,{}).get('long',gl); st=pc.get(sym,{}).get('short',gs)
        
        trades=[]
        for i in vi:
            if i>=len(cl)-1: continue
            p=b.predict(fe[i].reshape(1,-1))[0]
            lp,sp,hp=p[0],p[1],p[2]
            if hp>0.9: continue
            if lp>lt and lp>sp: d='buy'
            elif sp>st and sp>lp: d='sell'
            else: continue
            entry=cl[i]
            if d=='buy':
                sl=entry*(1-max(SL_FLOOR,SL_L)/100); tp=entry*(1+max(SL_FLOOR,TP_M)/100)
            else:
                sl=entry*(1+max(SL_FLOOR,SL_S)/100); tp=entry*(1-max(SL_FLOOR,TP_M)/100)
            ep=None
            for j in range(i+1,min(i+MAX_HOLD+1,len(cl))):
                if d=='buy':
                    if l[j]<=sl: ep=sl; break
                    if h[j]>=tp: ep=tp; break
                else:
                    if h[j]>=sl: ep=sl; break
                    if l[j]<=tp: ep=tp; break
            if ep is None: ep=cl[min(i+MAX_HOLD,len(cl)-1)]
            pnl=(ep/entry-1)*100-FEE if d=='buy' else (1-ep/entry)*100-FEE
            trades.append(pnl)
        
        if len(trades)>=3:
            w=[p for p in trades if p>0]; lo=[p for p in trades if p<0]
            pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            stats[sym]={'pf':pf,'wr':len(w)/len(trades)*100,'n':len(trades),'pnls':trades}
            all_pnls.extend(trades)
    
    print('='*60)
    print(f'v6 OOS验证 (lgb.Booster原生predict)')
    print(f'回测币: {len(stats)}, 总笔: {len(all_pnls)}')
    if all_pnls:
        w=[p for p in all_pnls if p>0]; lo=[p for p in all_pnls if p<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        print(f'PF: {pf:.3f}  WR: {len(w)/len(all_pnls)*100:.1f}%')
        pfs=[v['pf'] for v in stats.values() if v['pf']<100]
        print(f'PF>=1.4: {sum(1 for p in pfs if p>=1.4)}  PF>=2.0: {sum(1 for p in pfs if p>=2.0)}')
        print(f'PF中位数: {np.median(pfs):.3f}')
    
    print()
    print('PF>=1.4 TOP20:')
    for sym in sorted(stats,key=lambda x:stats[x]['pf'],reverse=True)[:20]:
        v=stats[sym]
        tag='(inf sample)' if v['pf']>50 else ''
        print(f'  {sym}: PF={v["pf"]:.2f} WR={v["wr"]:.0f}% #{v["n"]} {tag}')
    print('='*60)

if __name__=='__main__':
    main()
