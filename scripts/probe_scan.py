#!/usr/bin/env python3
# 实证: 当前泄漏模型 model_v6_wf.txt 在 leaky vs causal(对齐Go) 特征下的信号表现差异
import json, os, sys, time, traceback
import numpy as np, lightgbm as lgb
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')

t0 = time.time()
d = json.load(open(CACHE, encoding='utf-8'))
candles = d['candles']
syms = list(candles.keys())[:8]
print(f"cache 加载 {time.time()-t0:.1f}s, 取 {len(syms)} 币: {syms}")

booster = lgb.Booster(model_file=MODEL)
# 试探 num_class
try:
    nc = booster.num_class()
except Exception:
    nc = booster.predict(np.zeros((1,35))).shape[1]
print("模型 num_class:", nc)

# ---- leaky feat35 (原版, 含 mode='same') ----
def _ema(s,p):
    s=np.asarray(s,float);n=len(s);out=np.zeros(n)
    if n<p:return out
    k=2.0/(p+1);out[p-1]=np.mean(s[:p])
    for i in range(p,n):out[i]=s[i]*k+out[i-1]*(1-k)
    return out
def calc_rsi(c,p=14):
    n=len(c);r=np.full(n,50.0)
    if n<p+1:return r
    ag=al=0.0
    for i in range(1,p+1):
        x=c[i]-c[i-1];ag+=x if x>0 else 0;al+=-x if x<0 else 0
    ag/=p;al/=p
    if al==0:r[p]=100.0
    else:r[p]=100-100/(1+ag/al)
    for i in range(p+1,n):
        x=c[i]-c[i-1];g=x if x>0 else 0;l=-x if x<0 else 0
        ag=(ag*(p-1)+g)/p;al=(al*(p-1)+l)/p
        r[i]=100.0 if al==0 else 100-100/(1+ag/al)
    return r
def atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1:return np.zeros(n)
    tr=np.zeros(n)
    for i in range(1,n):tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    a=np.zeros(n);a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n):a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)
def feat35_leaky(c):
    n=len(c['ts'])
    if n<80:return None
    cl=np.array(c['c'],float);o=np.array(c['o'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    e12=_ema(cl,12);e20=_ema(cl,20);e26=_ema(cl,26);e50=_ema(cl,50);e80=_ema(cl,80)
    r14=calc_rsi(cl,14);ap=atr_pct(h,l,cl,14);dif=e12-e26;dea=_ema(dif,9);hist=2*(dif-dea)
    basis=np.convolve(cl,np.ones(20)/20,mode='same')
    std=np.array([np.std(cl[max(0,i-19):i+1]) for i in range(n)]);bm=basis;bs=std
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
    return np.nan_to_num(f,0)

# ---- causal aligned (对齐 Go) ----
from feat_align import extract_ml_features_aligned
def feat_causal(c):
    n=len(c['ts'])
    ts=np.array(c['ts'],int);o=np.array(c['o'],float);h=np.array(c['h'],float)
    l=np.array(c['l'],float);cl=np.array(c['c'],float)
    v=np.array(c.get('v',[0.0]*n),float)
    f=extract_ml_features_aligned(ts,o,h,l,cl,v)
    if f is None:return None
    return f[:,:35]

LONG_THR=SHORT_THR=0.6; HOLD_THR=0.9
def count_signals(feat, tag):
    if feat is None:return 0,0,0
    probs=booster.predict(feat)
    n=len(probs);lp=probs[:,0];sp=probs[:,1];hp=probs[:,2]
    buy=int(np.sum((hp<=HOLD_THR)&(lp>LONG_THR)&(lp>=sp)))
    sell=int(np.sum((hp<=HOLD_THR)&(sp>SHORT_THR)&(sp>lp)))
    hold=int(np.sum(hp>HOLD_THR))
    return buy,sell,hold

tl_b=tl_s=tl_h=0;tc_b=tc_s=tc_h=0
for s in syms:
    c=candles[s]
    if len(c.get('ts',[]))<200:continue
    bl=feat35_leaky(c); bc=feat_causal(c)
    b,s,h=count_signals(bl,'leaky');  tl_b+=b;tl_s+=s;tl_h+=h
    b,s,h=count_signals(bc,'causal'); tc_b+=b;tc_s+=s;tc_h+=h
print(f"\n[LEAKY  mode='same', 后9维=0]  buy={tl_b} sell={tl_s} hold={tl_h}  总={tl_b+tl_s+tl_h}")
print(f"[CAUSAL 对齐Go, 真实第26-34维] buy={tc_b} sell={tc_s} hold={tc_h}  总={tc_b+tc_s+tc_h}")
print(f"耗时 {time.time()-t0:.1f}s")
