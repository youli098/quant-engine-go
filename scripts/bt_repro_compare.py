#!/usr/bin/env python3
# 严格复现 baseline_v6_lgb.py (08-25 原版逻辑) + 批量predict优化
# 对比: 当前线上 model_v6.txt(08-27,1500树) vs 旧平衡版 model_v6_3class.txt(08-25,612树)
import json, os, numpy as np, lightgbm as lgb, time
HERE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(HERE,'.cache_5m_60d.json')
FEE=0.04; SL_S=8.0; SL_L=12.0; TP=5.0; SL_FLOOR=3.0; MAX_HOLD=120

def ema(s,p):
    s=np.asarray(s,float);n=len(s);out=np.zeros(n)
    if n<p:return out
    k=2.0/(p+1);out[p-1]=np.mean(s[:p])
    for i in range(p,n):out[i]=s[i]*k+out[i-1]*(1-k)
    return out
def calc_rsi(c,p=14):
    c=np.asarray(c,float);n=len(c)
    if n<p+1:return np.full(n,50.0)
    d=np.diff(c);g=np.where(d>0,d,0.0);lo=np.where(d<0,-d,0.0)
    ag,al=np.mean(g[:14]),np.mean(lo[:14]);r=np.full(n,50.0)
    for i in range(14,n):
        ag=(ag*13+g[i-1])/14;al=(al*13+lo[i-1])/14
        r[i]=100-100/(1+ag/al) if al>0 else 100
    return r
def atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1:return np.zeros(n)
    tr=np.zeros(n);tr[1:]=np.maximum.reduce([h[1:]-l[1:],np.abs(h[1:]-c[:-1]),np.abs(l[1:]-c[:-1])])
    a=np.zeros(n);a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n):a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)
def extract_features(c):
    n=len(c['ts'])
    if n<80:return None
    cl=np.array(c['c'],float);o=np.array(c['o'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    e12=ema(cl,12);e20=ema(cl,20);e26=ema(cl,26);e50=ema(cl,50);e80=ema(cl,80)
    r14=calc_rsi(cl,14);ap=atr_pct(h,l,cl,14);dif=e12-e26;dea=ema(dif,9);hist=2*(dif-dea)
    bm=np.zeros(n);bs=np.zeros(n)
    for i in range(20,n):bm[i]=np.mean(cl[i-20:i]);bs[i]=np.std(cl[i-20:i])
    f=np.zeros((n,35))
    f[:,0]=np.where(e20>1e-10,(cl-e20)/np.where(e20>1e-10,e20,1)*100,0)
    f[:,1]=np.where(e50>1e-10,(cl-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,2]=np.where(e80>1e-10,(cl-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,3]=np.where(e50>1e-10,(e20-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,4]=np.where(e80>1e-10,(e50-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,5]=r14;f[:,6]=ap;f[:,7]=dif;f[:,8]=dea;f[:,9]=hist
    f[:,10]=np.where(bm>1e-10,(bm-2*bs)/np.where(bm>1e-10,bm,1)*100,0)
    f[:,11]=np.where(bs>1e-10,(cl-(bm-2*bs))/(4*np.where(bs>1e-10,bs,1))*100-50,0)
    for pi,p in enumerate([1,3,6,12,24,48]):
        ret=np.zeros(n)
        if p<n:ret[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,12+pi]=ret
    f[:,18]=np.where(cl>1e-10,(h-l)/np.where(cl>1e-10,cl,1)*100,0)
    f[:,19]=np.where((h-l)>1e-10,(cl-o)/np.where((h-l)>1e-10,(h-l),1)*100,0)
    for pi,p in enumerate([5,10,20]):
        mom=np.zeros(n)
        if p<n:mom[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,20+pi]=mom
    logret=np.diff(np.log(cl+1e-10))
    for pi,p in enumerate([10,20,40]):
        vol=np.zeros(n)
        for i in range(p,n):vol[i]=np.std(logret[i-p:i])*100 if i-p>0 else 0
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24);f[:,27]=np.cos(2*np.pi*hrs/24)
    return np.nan_to_num(f,0)

def backtest(cl,h,l,feat,ap,pred,si,ei,lt,st,ht):
    seg=feat[si:ei]
    if len(seg)==0:return []
    P=pred(seg)
    lp,sp,hp=P[:,0],P[:,1],P[:,2]
    idx=np.arange(si,ei)
    trades=[]
    for k,i in enumerate(idx):
        if hp[k]>ht:continue
        if lp[k]>lt and lp[k]>sp[k] and lp[k]>hp[k]:d='buy'
        elif sp[k]>st and sp[k]>lp[k] and sp[k]>hp[k]:d='sell'
        else:continue
        entry=cl[i];atr=ap[i] if i<len(ap) else 1.0
        if d=='buy':
            sl=max(atr*SL_L,SL_FLOOR);tp=max(atr*TP,2.0)
            slp=entry*(1-sl/100);tpp=entry*(1+tp/100)
            je=min(i+MAX_HOLD+1,len(cl))
            hs=np.argmax(l[i+1:je]<=slp) if je>i+1 else 0
            htp=np.argmax(h[i+1:je]>=tpp) if je>i+1 else 0
        else:
            sl=max(atr*SL_S,SL_FLOOR);tp=max(atr*TP,2.0)
            slp=entry*(1+sl/100);tpp=entry*(1-tp/100)
            je=min(i+MAX_HOLD+1,len(cl))
            hs=np.argmax(h[i+1:je]>=slp) if je>i+1 else 0
            htp=np.argmax(l[i+1:je]<=tpp) if je>i+1 else 0
        if hs==0 and htp==0:ep=cl[min(i+MAX_HOLD,len(cl)-1)]
        elif hs>0 and (htp==0 or hs<htp):ep=slp
        else:ep=tpp
        pnl=(ep/entry-1)*100-FEE if d=='buy' else (1-ep/entry)*100-FEE
        trades.append((d,pnl))
    return trades

def pf(pnls):
    w=[p for p in pnls if p>0];lo=[p for p in pnls if p<0]
    return abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9

t0=time.time()
d=json.load(open(CACHE,encoding='utf-8'))
candles=d['candles']
g_start=min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
train_end=g_start+60*86400000
oos_start=train_end; oos_end=oos_start+int(30*86400000)
print(f'加载缓存 {len(candles)}币 | OOS=最后30天 | {time.time()-t0:.0f}s', flush=True)

models={'CURRENT_0827_model_v6':'model_v6.txt','OLD_0825_model_v6_3class':'model_v6_3class.txt'}
for mname,mfile in models.items():
    booster=lgb.Booster(model_file='ml_v6_results/'+mfile)
    all_t=[];stats={}
    for sym in sorted(candles.keys()):
        c=candles[sym];n=len(c['ts'])
        if n<200:continue
        ts=np.array(c['ts']);cl=np.array(c['c'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
        ap=atr_pct(h,l,cl,14)
        feat=extract_features(c)
        if feat is None:continue
        mask=(ts>=oos_start)&(ts<oos_end)
        vi=np.where(mask)[0]
        if len(vi)<50:continue
        tr=backtest(cl,h,l,feat,ap,booster.predict,vi[0],vi[-1]+1,0.5,0.5,0.9)
        if len(tr)>=3:
            pnls=[p for _,p in tr]
            w=[p for p in pnls if p>0];lo=[p for p in pnls if p<0]
            p=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            stats[sym]={'t':len(tr),'pf':p,'wr':len(w)/len(pnls)*100,
                        'long':sum(1 for d_,_ in tr if d_=='buy'),'short':sum(1 for d_,_ in tr if d_=='sell')}
            all_t.extend(tr)
    pnls=[p for _,p in all_t]
    w=[p for p in pnls if p>0];lo=[p for p in pnls if p<0]
    gpf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
    pfs=[v['pf'] for v in stats.values() if v['pf']<100]
    longs=[p for d_,p in all_t if d_=='buy'];shorts=[p for d_,p in all_t if d_=='sell']
    lpf=pf(longs) if longs else 0;spf=pf(shorts) if shorts else 0
    print(f'\n[{"="*30} {mname} {"="*30}]', flush=True)
    print(f'  全局PF={gpf:.3f} WR={len(w)/len(pnls)*100:.1f}% 总币={len(stats)} 总交易={len(all_t)}', flush=True)
    print(f'  PF>=1.4币数={sum(1 for p in pfs if p>=1.4)} | PF>=2.0币数={sum(1 for p in pfs if p>=2.0)} | PF中位数={np.median(pfs):.3f}', flush=True)
    print(f'  做多PF={lpf:.3f}(n={len(longs)}) | 做空PF={spf:.3f}(n={len(shorts)})', flush=True)
    print(f'  耗时 {time.time()-t0:.0f}s', flush=True)
print('\n=== 对比完成 ===', flush=True)
