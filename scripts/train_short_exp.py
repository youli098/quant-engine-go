#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""短线多实验训练器。参数化:
  --future_bars N   预测周期(根) 4=20min, 3=15min
  --label {close,mom}  close=原收盘价标签; mom=未来N根内是否出现>=EDGE%同向波动(动量标签)
  --extra {none,obi}  none=原35维; obi=加近似订单簿代理特征(上/下影线比,短期动量,振幅比,资金费率变化)
  --edge F           动量标签阈值(%, 默认0.5)
  --out DIR          输出目录
"""
import json, os, gc, argparse
import numpy as np
import pandas as pd
import lightgbm as lgb
from sklearn.metrics import classification_report
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')

TRAIN_DAYS = 50
VAL_DAYS = 10
FEE_PCT = 0.08
MIN_ATR = 0.08
SAMPLE_STRIDE = 3
RANDOM_SEED = 42
MAX_TRAIN_SAMPLES = 800000
MAX_VAL_SAMPLES = 100000

np.random.seed(RANDOM_SEED)

def ema(s, p):
    k = 2.0/(p+1); r = np.zeros_like(s, dtype=np.float64)
    if len(s)==0: return r
    r[0]=s[0]
    for i in range(1,len(s)): r[i]=s[i]*k+r[i-1]*(1-k)
    return r

def rsi(c,p=14):
    n=len(c); r=np.full(n,50.0)
    if n<p+1: return r
    ag,al=0.0,0.0
    for i in range(1,p+1):
        d=c[i]-c[i-1]
        if d>0: ag+=d
        else: al-=d
    ag/=p; al/=p
    if al==0: r[p]=100.0
    else: r[p]=100-100/(1+ag/al)
    for i in range(p+1,n):
        d=c[i]-c[i-1]; g,l=(d,0.0) if d>0 else (0.0,-d)
        ag=(ag*(p-1)+g)/p; al=(al*(p-1)+l)/p
        r[i]=100.0 if al==0 else 100-100/(1+ag/al)
    return r

def calc_atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1: return np.zeros(n)
    tr=np.zeros(n)
    for i in range(1,n): tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    a=np.zeros(n); a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n): a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)

def compute_features(bars, extra=False):
    """与回测 bt_short_exp.feat35 保持完全一致(35维), extra=True 时追加4维近似订单簿代理特征 -> 39维。"""
    from bt_short_exp import feat35
    f = feat35(bars)
    if f is None: return None
    if not extra: return f
    n = len(bars['ts'])
    c=np.array(bars['c'],dtype=np.float64); o=np.array(bars['o'],dtype=np.float64)
    h=np.array(bars['h'],dtype=np.float64); l=np.array(bars['l'],dtype=np.float64)
    hl=h-l; up=h-np.maximum(c,o); lo=np.minimum(c,o)-l
    valid=hl>0
    upr=np.zeros(n); lwr=np.zeros(n)
    upr[valid]=np.maximum(up[valid],0)/hl[valid]*100
    lwr[valid]=np.maximum(lo[valid],0)/hl[valid]*100
    mom3=np.zeros(n)
    if 3<n: mom3[3:]=(c[3:]-c[:-3])/c[:-3]*100
    amp=np.where(c>0,(h-l)/c*100,0)
    extra_feat=np.column_stack([upr,lwr,mom3,amp])
    return np.nan_to_num(np.hstack([f,extra_feat]),0)

def make_labels(bars, FUTURE_BARS, label_type, EDGE):
    n=len(bars['ts'])
    if n<FUTURE_BARS+50: return None
    c=np.array(bars['c'],dtype=np.float64)
    labels=np.full(n,-1,dtype=np.int32)
    for i in range(50,n-FUTURE_BARS,SAMPLE_STRIDE):
        if label_type=='close':
            fl=(c[i+FUTURE_BARS]/c[i]-1)*100-FEE_PCT
            fs=(1-c[i+FUTURE_BARS]/c[i])*100-FEE_PCT
        else:  # mom: 未来N根内是否出现>=EDGE%同向波动
            seg=c[i+1:i+1+FUTURE_BARS]
            if len(seg)<FUTURE_BARS: continue
            max_up=np.max((seg-c[i])/c[i]*100)
            max_dn=np.max((c[i]-seg)/c[i]*100)
            fl=max_up-FEE_PCT; fs=max_dn-FEE_PCT
        if fl>EDGE and fl>fs: labels[i]=0
        elif fs>EDGE and fs>fl: labels[i]=1
        else: labels[i]=-1
    return labels

def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('--future_bars',type=int,default=4)
    ap.add_argument('--label',choices=['close','mom'],default='mom')
    ap.add_argument('--extra',choices=['none','obi'],default='none')
    ap.add_argument('--edge',type=float,default=0.5)
    ap.add_argument('--out',type=str,required=True)
    a=ap.parse_args()
    os.makedirs(a.out,exist_ok=True)
    print("="*60); print(f"短线实验: fb={a.future_bars} label={a.label} extra={a.extra} edge={a.edge}"); print("="*60)
    raw5m=json.load(open(CACHE_5M,encoding='utf-8')); candles5m=raw5m['candles']
    all_ts=[bars['ts'][0] for sym,bars in candles5m.items() if len(bars.get('ts',[]))>100]
    g_start=min(all_ts); train_end=g_start+TRAIN_DAYS*86400000; val_end=train_end+VAL_DAYS*86400000
    print(f"Train: {pd.to_datetime(g_start,unit='ms')} -> {pd.to_datetime(train_end,unit='ms')}")
    print(f"Val:   {pd.to_datetime(train_end,unit='ms')} -> {pd.to_datetime(val_end,unit='ms')}")
    extra_flag=(a.extra=='obi')
    Xtr,Ytr=[],[]
    for idx,sym in enumerate(sorted(candles5m.keys())):
        bars=candles5m[sym]; ts=np.array(bars['ts']); n=len(ts)
        if n<200: continue
        mask=ts<train_end
        if mask.sum()<100: continue
        pb={k:np.array(v)[mask].tolist() for k,v in bars.items()}
        Xf=compute_features(pb,extra=extra_flag)
        if Xf is None: continue
        atr=Xf[:,6]
        if np.median(atr[-100:])<MIN_ATR: continue
        lb=make_labels(pb,a.future_bars,a.label,a.edge)
        if lb is None: continue
        Xtr.append(Xf); Ytr.append(lb)
        if idx%100==0: gc.collect()
    Xtr=np.vstack(Xtr); Ytr=np.concatenate(Ytr)
    valid=Ytr>=0; Xtr=Xtr[valid]; Ytr=Ytr[valid]
    li=np.where(Ytr==0)[0]; si=np.where(Ytr==1)[0]
    if len(li)<len(si):
        dup=np.random.choice(li,len(si)-len(li),replace=True)
        Xtr=np.vstack([Xtr,Xtr[dup]]); Ytr=np.concatenate([Ytr,Ytr[dup]])
    elif len(si)<len(li):
        dup=np.random.choice(si,len(li)-len(si),replace=True)
        Xtr=np.vstack([Xtr,Xtr[dup]]); Ytr=np.concatenate([Ytr,Ytr[dup]])
    if len(Xtr)>MAX_TRAIN_SAMPLES:
        ii=np.random.choice(len(Xtr),MAX_TRAIN_SAMPLES,replace=False)
        Xtr=Xtr[ii]; Ytr=Ytr[ii]
    fc=Xtr.shape[1]
    print(f"训练集: {Xtr.shape[0]}样本 {fc}维")
    # val
    Xv,Yv=[],[]
    for sym in sorted(candles5m.keys()):
        bars=candles5m[sym]; ts=np.array(bars['ts']); n=len(ts)
        if n<200: continue
        mask=(ts>=train_end)&(ts<val_end)
        if mask.sum()<50: continue
        pb={k:np.array(v)[mask].tolist() for k,v in bars.items()}
        Xf=compute_features(pb,extra=extra_flag)
        if Xf is None: continue
        lb=make_labels(pb,a.future_bars,a.label,a.edge)
        if lb is None: continue
        Xv.append(Xf); Yv.append(lb)
    Xv=np.vstack(Xv); Yv=np.concatenate(Yv); vv=Yv>=0; Xv=Xv[vv]; Yv=Yv[vv]
    if len(Xv)>MAX_VAL_SAMPLES:
        ii=np.random.choice(len(Xv),MAX_VAL_SAMPLES,replace=False); Xv=Xv[ii]; Yv=Yv[ii]
    print(f"验证集: {Xv.shape[0]}样本")
    total=len(Ytr); un,co=np.unique(Ytr,return_counts=True)
    cw={i:total/(2*c) for i,c in enumerate(co)}
    params={'objective':'binary','metric':'binary_logloss','n_estimators':500,'max_depth':6,
        'learning_rate':0.03,'num_leaves':63,'min_child_samples':50,'subsample':0.8,'colsample_bytree':0.8,
        'reg_alpha':0.5,'reg_lambda':2.0,'verbose':-1,'n_jobs':-1,'random_state':RANDOM_SEED,'class_weight':cw}
    model=lgb.LGBMClassifier(**params)
    model.fit(Xtr,Ytr,eval_set=[(Xv,Yv)],eval_metric='binary_logloss',callbacks=[lgb.early_stopping(50),lgb.log_evaluation(0)])
    print("\nOOS评估:")
    pv=model.predict_proba(Xv); pv_=(pv[:,1]>0.5).astype(int)
    print(classification_report(Yv,pv_,target_names=['LONG','SHORT'],digits=3))
    acc=(model.predict(Xtr[:50000])==Ytr[:50000]).mean()
    vacc=(model.predict(Xv)==Yv).mean()
    print(f"train_acc={acc:.4f} val_acc={vacc:.4f} gap={acc-vacc:.4f}")
    booster=model.booster_
    txt=os.path.join(a.out,'model.txt'); js=os.path.join(a.out,'model.json')
    mj=booster.dump_model(); booster.save_model(txt)
    export={'version':'short-exp','description':f'fb{a.future_bars} label{a.label} extra{a.extra}',
        'signal_source':'ml_binary','feature_count':fc,'feature_names':[f'f{i}' for i in range(fc)],
        'class_names':['LONG','SHORT'],'num_class':2,'trees':mj['tree_info'],'tree_count':len(mj['tree_info']),
        'best_thresholds':{'long':0.5,'short':0.5,'hold':0.0},
        'params':{'future_bars':a.future_bars,'label':a.label,'extra':a.extra,'edge':a.edge,'fee_pct':FEE_PCT}}
    json.dump(export,open(js,'w',encoding='utf-8'),ensure_ascii=False)
    print(f"保存: {txt} ({os.path.getsize(txt)/1024:.0f}KB) / {js}")
    print("完成!")

if __name__=='__main__':
    main()
