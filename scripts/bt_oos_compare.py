#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""OOS 严谨对比: 回测窗口 = 第51-60天 (训练结束后, 模型没见过的数据)。
v38 用自己最优参数(0.6/0.6, hold失效用0.5), v6 用校准参数(0.5/0.5/hold=0.9)。
"""
import json, os, time
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed
import feat38_fast as FF

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
CACHE_FUNDING = os.path.join(HERE, '.cache_funding_60d.json')
MV38 = os.path.join(HERE, 'ml_v38_results', 'model_v38.txt')
MV6  = os.path.join(HERE, 'ml_v6_results', 'model_v6.txt')

FEE_PCT=0.04; SL_MULT_SHORT=8.0; SL_MULT_LONG=12.0; TP_MULT=5.0; SL_FLOOR=3.0; MAX_HOLD=120

def atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1: return np.zeros(n)
    tr=np.zeros(n); tr[1:]=np.maximum.reduce([h[1:]-l[1:],np.abs(h[1:]-c[:-1]),np.abs(l[1:]-c[:-1])])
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
        vol=np.zeros(n)
        for i in range(p,n): vol[i]=np.std(logret[i-p:i])*100 if i-p>0 else 0
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24); f[:,27]=np.cos(2*np.pi*hrs/24)
    return np.nan_to_num(f,0)

def bt(cl,h,l,ap,feat,pred,s,e,lt,st,ht,sym):
    trades=[]
    seg=slice(s,min(e,len(cl)-1))
    feats_seg=feat[seg]
    if len(feats_seg)<=0: return trades
    probs=pred(feats_seg)
    idx=np.arange(s,min(e,len(cl)-1))
    lp,sp,hp=probs[:,0],probs[:,1],probs[:,2]
    sb=(hp<=ht)&(lp>lt)&(lp>sp)&(lp>hp); ss=(hp<=ht)&(sp>st)&(sp>lp)&(sp>hp)
    for k in range(len(idx)):
        i=idx[k]
        if sb[k]: d='buy'
        elif ss[k]: d='sell'
        else: continue
        av=ap[i] if i<len(ap) else 1.0
        if d=='buy':
            sl=max(av*SL_MULT_LONG,SL_FLOOR); tp=max(av*TP_MULT,2.0); slp=cl[i]*(1-sl/100); tpp=cl[i]*(1+tp/100)
            je=min(i+MAX_HOLD+1,len(cl)); hsl=np.argmax(l[i+1:je]<=slp) if je>i+1 else 0; htp=np.argmax(h[i+1:je]>=tpp) if je>i+1 else 0
        else:
            sl=max(av*SL_MULT_SHORT,SL_FLOOR); tp=max(av*TP_MULT,2.0); slp=cl[i]*(1+sl/100); tpp=cl[i]*(1-tp/100)
            je=min(i+MAX_HOLD+1,len(cl)); hsl=np.argmax(h[i+1:je]>=slp) if je>i+1 else 0; htp=np.argmax(l[i+1:je]<=tpp) if je>i+1 else 0
        if hsl==0 and htp==0: ep=cl[min(i+MAX_HOLD,len(cl)-1)]
        elif hsl>0 and (htp==0 or hsl<htp): ep=slp
        else: ep=tpp
        pnl=(ep/cl[i]-1)*100-FEE_PCT if d=='buy' else (1-ep/cl[i])*100-FEE_PCT
        trades.append((sym,d,pnl))
    return trades

print("加载缓存...")
d=json.load(open(CACHE,encoding='utf-8')); candles=d['candles']
G_START=min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
OOS_START=G_START+50*86400*1000
OOS_END=G_START+60*86400*1000
print(f"OOS窗口: {OOS_START} -> {OOS_END} (训练后10天)")
fund_data={}
if os.path.exists(CACHE_FUNDING): fund_data=json.load(open(CACHE_FUNDING,encoding='utf-8'))
b38=lgb.Booster(model_file=MV38); b6=lgb.Booster(model_file=MV6)

def run(name, featfn, booster, lt, st, ht):
    all_t=[]; stats={}
    for sym in sorted(candles.keys()):
        c=candles[sym]; n=len(c['ts'])
        if n<200: continue
        ts=np.array(c['ts']); cl=np.array(c['c'],float); h=np.array(c['h'],float); l=np.array(c['l'],float)
        ap=atr_pct(h,l,cl,14)
        feat=featfn(c, fund_data.get(sym,[]))
        if feat is None: continue
        mask=(ts>=OOS_START)&(ts<OOS_END); vi=np.where(mask)[0]
        if len(vi)<50: continue
        s,e=vi[0],vi[-1]+1
        probs=booster.predict(feat[s:e])
        tr=bt(cl,h,l,ap,feat,booster.predict,s,e,lt,st,ht,sym)
        if len(tr)>=3:
            pn=[t[2] for t in tr]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
            pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            stats[sym]={'t':len(tr),'pf':pf,'wr':len(w)/len(pn)*100}; all_t.extend(tr)
    passed={s:v for s,v in stats.items() if v['pf']>=1.4}
    pt=[t for t in all_t if t[0] in passed]
    if pt:
        pn=[t[2] for t in pt]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9; wr=len(w)/len(pn)*100
    else: pf=0; wr=0
    print(f"\n[{name}] OOS(训练后10天):")
    print(f"  有交易币:{len(stats)} 总笔:{len(all_t)} | PF>=1.4入选:{len(passed)}")
    if pt: print(f"  入选币聚合: 笔={len(pt)} PF={pf:.3f} WR={wr:.1f}%")
    return

t0=time.time()
run("v38 (38维, 最优 0.6/0.6)", FF.feat38, b38, 0.6,0.6,0.5)
print(f"  v38用时{time.time()-t0:.0f}s")
t0=time.time()
run("v6 (35维, 校准 0.5/0.5/0.9)", lambda c,f: feat35(c), b6, 0.5,0.5,0.9)
print(f"  v6用时{time.time()-t0:.0f}s")
print("完成!")
