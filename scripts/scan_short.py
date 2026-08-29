#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""单进程扫描: 预计算特征+概率一次(多线程), 然后对所有(入场/SL/TP/持仓)组合并行扫描。
用法: scan_short.py --model ml_exp_A
"""
import json, os, argparse, time
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed
from bt_short_exp import feat35

BASE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(BASE,'.cache_5m_60d.json')
ENTRY=[0.5,0.6]; SL=[1.0,1.5,2.0]; TP=[0.5,0.8,1.0]; HOLD=[4,6]

def atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1: return np.zeros(n)
    tr=np.zeros(n)
    for i in range(1,n): tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    a=np.zeros(n); a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n): a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)

def prep(sym):
    d=json.load(open(CACHE,encoding='utf-8')) if False else None
    return sym

def worker_prep(sym, bars, booster):
    n=len(bars['ts'])
    if n<200: return None
    ts=np.array(bars['ts']); cl=np.array(bars['c'],float); h=np.array(bars['h'],float); l=np.array(bars['l'],float)
    ap=atr_pct(h,l,cl,14)
    feat=feat35(bars)
    if feat is None: return None
    raw=booster.predict(feat,raw_score=True)  # (N,) short log-odds
    # OOS窗口
    G_START=min(c['ts'][0] for c in CANDLES.values() if len(c['ts'])>100)
    OOS_START=G_START+50*86400*1000; OOS_END=G_START+60*86400*1000
    mask=(ts>=OOS_START)&(ts<OOS_END); vi=np.where(mask)[0]
    if len(vi)<50: return None
    s,e=vi[0],vi[-1]+1
    return (sym, cl,h,l,ap,raw,s,e)

def scan_one(params, precomp):
    entry,sl,tp,hold=params
    all_t=[]; stats={}
    for sym,cl,h,l,ap,raw,s,e in precomp:
        short_p=1.0/(1.0+np.exp(-raw[s:e])); long_p=1.0-short_p
        idx=np.arange(s,e-1)
        sb=(long_p>entry)&(long_p>=short_p); ss=(short_p>entry)&(short_p>long_p)
        sig_i=[i for k,i in enumerate(idx) if sb[k] or ss[k]]
        for i in sig_i:
            d='buy' if sb[i-s] else 'sell'
            av=ap[i] if i<len(ap) else 1.0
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
            stats.setdefault(sym,[]).append(pnl); all_t.append((sym,pnl))
    passed={s:sum(1 for p in pn if p>0)/len(pn)*100 for s,pn in stats.items() if len(pn)>=3}
    # 用PF筛
    pf_pass=[]
    for s,pn in stats.items():
        if len(pn)<3: continue
        w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        if pf>=1.4: pf_pass.append(s)
    if pf_pass:
        pt=[p for s,pn in stats.items() if s in pf_pass for p in pn]
        w=[p for p in pt if p>0]; lo=[p for p in pt if p<0]
        aggpf=abs(sum(w)/sum(lo)) if lo else 9.9; wr=len(w)/len(pt)*100
    else:
        aggpf=0; wr=0
    return (entry,sl,tp,hold,len(pf_pass),aggpf,wr)

def main():
    global CANDLES
    ap=argparse.ArgumentParser(); ap.add_argument('--model',required=True); ap.add_argument('--name',default='')
    a=ap.parse_args()
    t0=time.time()
    d=json.load(open(CACHE,encoding='utf-8')); CANDLES=d['candles']
    booster=lgb.Booster(model_file=os.path.join(a.model,'model.txt'))
    print(f"[scan] 预计算特征+概率 (418币, 多线程)...", flush=True)
    precomp=[]
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs=[ex.submit(worker_prep, sym, bars, booster) for sym,bars in CANDLES.items()]
        for f in as_completed(futs):
            r=f.result()
            if r: precomp.append(r)
    print(f"[scan] 预计算完成 {len(precomp)}币, 用时{time.time()-t0:.0f}s", flush=True)
    grid=[(e,s,t,h) for e in ENTRY for s in SL for t in TP for h in HOLD]
    print(f"[scan] 扫描 {len(grid)} 组合 (多线程)...", flush=True)
    results=[]
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs=[ex.submit(scan_one, g, precomp) for g in grid]
        for f in as_completed(futs): results.append(f.result())
    results.sort(key=lambda x:(-x[4], -x[5]))
    print(f"\n=== {a.name or a.model} 扫描结果 (按入选币数降序) ===")
    print(f"{'入场':>4} {'SL':>4} {'TP':>4} {'持仓':>4} | {'PF>=1.4币':>8} {'聚合PF':>7} {'胜率%':>6}")
    for entry,sl,tp,hold,npass,aggpf,wr in results:
        print(f"{entry:>4.2f} {sl:>4.1f} {tp:>4.1f} {hold:>4} | {npass:>8} {aggpf:>7.3f} {wr:>6.1f}")
    best=results[0]
    print(f"\n>>> 最优: 入场>{best[0]} SL={best[1]} TP={best[2]} 持仓={best[3]}根 | 入选{best[4]}币 PF={best[5]:.3f} WR={best[6]:.1f}%")
    print(f"[scan] 总用时 {time.time()-t0:.0f}s")

if __name__=='__main__':
    main()
