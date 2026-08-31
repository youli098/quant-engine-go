#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""WF union 选币, 可调 MIN_TRADES (每币最少笔数). PF>=1.4 不降.
   用法: MODEL=... MIN_TRADES=20 THR=0.50 python select_wf_mintrades.py
"""
import json, os, sys, time
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.environ.get('MODEL', os.path.join(HERE, 'ml_v6_results', 'sweep_ME0.3', 'model_v6_wf.txt'))
OUT = os.path.join(HERE, 'ml_v6_results')
FEE = 0.08
TP_MULT = 8.0; SL_FLOOR = 1.5; SL_CAP = 12.0; MAX_HOLD = 18
THR = float(os.environ.get('THR', '0.50'))
MIN_T = int(os.environ.get('MIN_TRADES', '20'))

def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int)
    f = extract_ml_features_aligned(ts, c['o'], c['h'], c['l'], c['c'], c['v'])
    return f[:n, :35] if f is not None else None

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1]); k = 2.0/(p+1)
    for i in range(p+1, n): a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c > 0, a/c*100, 0)

def gate(cl, h, l, ap, probs, thr):
    n = len(cl)
    if n < 2: return []
    trades = []
    for i in range(n-1):
        lp, sp, hp = probs[i,0], probs[i,1], probs[i,2]
        atr_v = ap[i]; tl, ts = thr, thr
        if atr_v > 1.5: tl += 0.05; ts += 0.05
        if hp > 0.90: continue
        longP = (lp >= tl) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= ts) and (sp >= lp) and (sp >= hp)
        if not longP and not shortP: continue
        direction = 'buy' if longP else 'sell'
        conf = max(lp, sp)
        sl_mult = 12.0 if conf>0.7 else 10.0 if conf>0.55 else 8.0 if conf>0.4 else 6.0
        sl_pct = min(max(atr_v*sl_mult, SL_FLOOR), SL_CAP)
        tp_pct = min(max(atr_v*TP_MULT, 2.0), SL_CAP)
        if direction == 'buy':
            slp = cl[i]*(1-sl_pct/100); tpp = cl[i]*(1+tp_pct/100)
            je = min(i+MAX_HOLD+1, n)
            hsl = np.argmax(l[i+1:je] <= slp) if je>i+1 else 0
            htp = np.argmax(h[i+1:je] >= tpp) if je>i+1 else 0
        else:
            slp = cl[i]*(1+sl_pct/100); tpp = cl[i]*(1-tp_pct/100)
            je = min(i+MAX_HOLD+1, n)
            hsl = np.argmax(h[i+1:je] >= slp) if je>i+1 else 0
            htp = np.argmax(l[i+1:je] <= tpp) if je>i+1 else 0
        if hsl==0 and htp==0: exit_price = cl[min(i+MAX_HOLD, n-1)]
        elif hsl>0 and (htp==0 or hsl<htp): exit_price = slp
        else: exit_price = tpp
        pnl = (exit_price/cl[i]-1)*100-FEE if direction=='buy' else (1-exit_price/cl[i])*100-FEE
        trades.append(pnl)
    return trades

def pf_of(pnls):
    w=[p for p in pnls if p>0]; lo=[p for p in pnls if p<0]
    return abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9

def main():
    t0=time.time()
    d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
    all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
    g_start = min(all_ts); D=86400000
    W1S=g_start+int(40*D); W1E=g_start+int(50*D)
    W2S=g_start+int(50*D); W2E=g_start+int(60*D)
    print(f"MODEL={MODEL}\nTHR={THR} MIN_TRADES={MIN_T} PF>=1.4  WF union", flush=True)
    booster = lgb.Booster(model_file=MODEL)
    syms = sorted([s for s in candles if len(candles[s].get('ts',[]))>=200])
    def prep(sym):
        c=candles[sym]; ts=np.array(c['ts']); n=len(ts)
        if n<200: return sym,None
        mask=(ts>=W1S)&(ts<W2E); vi=np.where(mask)[0]
        if len(vi)<80: return sym,None
        seg={}
        for k,v in c.items():
            arr=np.asarray(v)
            if arr.ndim==0: continue
            seg[k]=arr[vi[0]:vi[-1]+1].tolist()
        cl=np.array(seg['c'],float); h=np.array(seg['h'],float); l=np.array(seg['l'],float)
        feat=feat35(seg)
        if feat is None or len(feat)==0: return sym,None
        ap=atr_pct(h,l,cl,14); probs=booster.predict(feat)
        return sym, dict(ts=ts[vi[0]:vi[-1]+1], cl=cl,h=h,l=l,ap=ap,probs=probs)
    data={}
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs={ex.submit(prep,s):s for s in syms}
        for fut in as_completed(futs):
            s,r=fut.result()
            if r is not None: data[s]=r
    print(f"有效币: {len(data)}  预处理{time.time()-t0:.0f}s", flush=True)

    def win(Ws,We):
        passed={}
        for s,r in data.items():
            ts=r['ts']; vi=np.where((ts>=Ws)&(ts<We))[0]
            if len(vi)<80: continue
            i0,i1=vi[0],vi[-1]+1
            tr=gate(r['cl'][i0:i1],r['h'][i0:i1],r['l'][i0:i1],r['ap'][i0:i1],r['probs'][i0:i1],THR)
            if len(tr)>=MIN_T:
                pf=pf_of(tr)
                if pf>=1.4:
                    w=[p for p in tr if p>0]
                    passed[s]=dict(pf=pf,t=len(tr),wr=len(w)/len(tr)*100)
        return passed
    p1=win(W1S,W1E); p2=win(W2S,W2E)
    union=sorted(set(p1)|set(p2))
    agg_pf=np.mean([(p1[s]['pf'] if s in p1 else p2[s]['pf']) for s in union]) if union else 0
    agg_wr=np.mean([(p1[s]['wr'] if s in p1 else p2[s]['wr']) for s in union]) if union else 0
    print(f"\nW1 过: {len(p1)}  W2 过: {len(p2)}  WF union: {len(union)}", flush=True)
    print(f"聚合PF={agg_pf:.3f} WR={agg_wr:.1f}%", flush=True)
    tag=f"mint{MIN_T}_thr{THR}"
    json.dump({'pf14':union,'stable':[]}, open(os.path.join(OUT,f'symbols_v6_cand_{tag}.json'),'w',encoding='utf-8'), ensure_ascii=False, indent=2)
    print(f"已写 symbols_v6_cand_{tag}.json ({len(union)}币)", flush=True)
    print(f"总耗时 {time.time()-t0:.0f}s")

if __name__=='__main__':
    main()
