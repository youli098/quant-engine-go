#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""短线多实验 OOS 回测。参数:
  --model DIR   模型目录(含 model.txt)
  --sl F       SL% (如 1.5)
  --tp F       TP% (如 0.8)
  --hold N     持仓上限(根5mK线) 如 6=30min
  --future_bars N  仅用于展示
  --exp NAME   实验名(打印用)
"""
import json, os, argparse, time
import numpy as np
import pandas as pd
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed

BASE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(BASE,'.cache_5m_60d.json')

def atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1: return np.zeros(n)
    tr=np.zeros(n)
    for i in range(1,n): tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    a=np.zeros(n); a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n): a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)

def _ema(s,p):
    s=np.asarray(s,float); n=len(s); out=np.zeros(n)
    if n<p: return out
    k=2.0/(p+1); out[p-1]=np.mean(s[:p])
    for i in range(p,n): out[i]=s[i]*k+out[i-1]*(1-k)
    return out

def calc_rsi(c,p=14):
    c=np.asarray(c,float); n=len(c)
    if n<p+1: return np.full(n,50.0)
    d=np.diff(c); g=np.where(d>0,d,0.0); lo=np.where(d<0,-d,0.0)
    ag,al=np.mean(g[:14]),np.mean(lo[:14]); r=np.full(n,50.0)
    for i in range(14,n):
        ag=(ag*13+g[i-1])/14; al=(al*13+lo[i-1])/14
        r[i]=100-100/(1+ag/al) if al>0 else 100
    return r

def feat35(c):
    n=len(c['ts'])
    if n<80: return None
    cl=np.array(c['c'],float); o=np.array(c['o'],float); h=np.array(c['h'],float); l=np.array(c['l'],float)
    e12=_ema(cl,12);e20=_ema(cl,20);e26=_ema(cl,26);e50=_ema(cl,50);e80=_ema(cl,80)
    r14=calc_rsi(cl,14); ap=atr_pct(h,l,cl,14)
    dif=e12-e26; dea=_ema(dif,9); hist=2*(dif-dea)
    basis=np.convolve(cl,np.ones(20)/20,mode='same')
    std=np.array([np.std(cl[max(0,i-19):i+1]) for i in range(n)])
    bm=basis; bs=std
    f=np.zeros((n,35))
    f[:,0]=np.where(e20>1e-10,(cl-e20)/np.where(e20>1e-10,e20,1)*100,0)
    f[:,1]=np.where(e50>1e-10,(cl-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,2]=np.where(e80>1e-10,(cl-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,3]=np.where(e50>1e-10,(e20-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,4]=np.where(e80>1e-10,(e50-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,5]=r14; f[:,6]=ap; f[:,7]=dif; f[:,8]=dea; f[:,9]=hist
    f[:,10]=np.where(bm>1e-10,(bm-2*bs)/np.where(bm>1e-10,bm,1)*100,0)
    f[:,11]=np.where(bs>1e-10,(cl-(bm-2*bs))/(4*np.where(bs>1e-10,bs,1))*100-50,0)
    for pi,p in enumerate([1,3,6,12,24,48]):
        ret=np.zeros(n)
        if p<n: ret[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,12+pi]=ret
    f[:,18]=np.where(cl>1e-10,(h-l)/np.where(cl>1e-10,cl,1)*100,0)
    f[:,19]=np.where((h-l)>1e-10,(cl-o)/np.where((h-l)>1e-10,(h-l),1)*100,0)
    for pi,p in enumerate([5,10,20]):
        mom=np.zeros(n)
        if p<n: mom[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,20+pi]=mom
    logret=np.diff(np.log(cl+1e-10))
    for pi,p in enumerate([10,20,40]):
        # 向量化: rolling std of log returns
        vol=np.zeros(n)
        if n>p:
            rs=pd.Series(logret).rolling(p).std().fillna(0).values*100
            vol[p:]=rs[p:]
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24); f[:,27]=np.cos(2*np.pi*hrs/24)
    return np.nan_to_num(f,0)

def bt(cl,h,l,ap,feat,pred,s,e,sl_pct,tp_pct,hold,entry,lt,st,sym):
    trades=[]
    seg=slice(s,min(e,len(cl)-1))
    fs=feat[seg]
    if len(fs)<=0: return trades
    raw=pred(fs,raw_score=True)
    short_p=1.0/(1.0+np.exp(-raw)); long_p=1.0-short_p
    idx=np.arange(s,min(e,len(cl)-1))
    sb=(long_p>entry)&(long_p>=short_p); ss=(short_p>entry)&(short_p>long_p)
    for k in range(len(idx)):
        i=idx[k]
        if sb[k]: d='buy'
        elif ss[k]: d='sell'
        else: continue
        av=ap[i] if i<len(ap) else 1.0
        sl=sl_pct; tp=tp_pct
        if d=='buy':
            slp=cl[i]*(1-sl/100); tpp=cl[i]*(1+tp/100)
            je=min(i+hold+1,len(cl)); hsl=np.argmax(l[i+1:je]<=slp) if je>i+1 else 0; htp=np.argmax(h[i+1:je]>=tpp) if je>i+1 else 0
        else:
            slp=cl[i]*(1+sl/100); tpp=cl[i]*(1-tp/100)
            je=min(i+hold+1,len(cl)); hsl=np.argmax(h[i+1:je]>=slp) if je>i+1 else 0; htp=np.argmax(l[i+1:je]<=tpp) if je>i+1 else 0
        if hsl==0 and htp==0: ep=cl[min(i+hold,len(cl)-1)]
        elif hsl>0 and (htp==0 or hsl<htp): ep=slp
        else: ep=tpp
        pnl=(ep/cl[i]-1)*100-0.04 if d=='buy' else (1-ep/cl[i])*100-0.04
        trades.append((sym,d,pnl))
    return trades

def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('--model',required=True); ap.add_argument('--sl',type=float,default=1.5)
    ap.add_argument('--tp',type=float,default=0.8); ap.add_argument('--hold',type=int,default=6)
    ap.add_argument('--exp',default='exp'); ap.add_argument('--entry',type=float,default=0.5)
    a=ap.parse_args()
    print(f"=== {a.exp} OOS (SL={a.sl}% TP={a.tp}% hold={a.hold}根) ===")
    d=json.load(open(CACHE,encoding='utf-8')); candles=d['candles']
    G_START=min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
    OOS_START=G_START+50*86400*1000; OOS_END=G_START+60*86400*1000
    booster=lgb.Booster(model_file=os.path.join(a.model,'model.txt'))
    all_t=[]; stats={}
    for sym in sorted(candles.keys()):
        c=candles[sym]; n=len(c['ts'])
        if n<200: continue
        ts=np.array(c['ts']); cl=np.array(c['c'],float); h=np.array(c['h'],float); l=np.array(c['l'],float)
        ap0=atr_pct(h,l,cl,14)
        feat=feat35(c)
        if feat is None: continue
        mask=(ts>=OOS_START)&(ts<OOS_END); vi=np.where(mask)[0]
        if len(vi)<50: continue
        s,e=vi[0],vi[-1]+1
        tr=bt(cl,h,l,ap0,feat,booster.predict,s,e,a.sl,a.tp,a.hold,a.entry,0.5,0.5,sym)
        if len(tr)>=3:
            pn=[t[2] for t in tr]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
            pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            stats[sym]={'t':len(tr),'pf':pf,'wr':len(w)/len(pn)*100}; all_t.extend(tr)
    passed={s:v for s,v in stats.items() if v['pf']>=1.4}
    print(f"有交易币:{len(stats)} 总笔:{len(all_t)} | PF>=1.4入选:{len(passed)}")
    if passed:
        pt=[t for t in all_t if t[0] in passed]
        if pt:
            pn=[t[2] for t in pt]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
            pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9; wr=len(w)/len(pn)*100
            print(f"入选币聚合: 笔={len(pt)} PF={pf:.3f} WR={wr:.1f}%")
    print("完成!")

if __name__=='__main__':
    main()
