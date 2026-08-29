#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""v6 (35维) 同框架回测 — 完全复用 bt_v38_rigorous_mt.py 框架。只换模型(35维) + 特征函数。
向量化特征计算版 (feat35_fast)，2-3 分钟跑完 418 币。"""
import json, os
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_TXT = os.path.join(HERE, 'ml_v6_results', 'model_v6.txt')
THRESH_JSON = os.path.join(HERE, 'ml_v6_results', 'thresholds_go.json')

FEE_PCT = 0.04; SL_MULT_SHORT = 8.0; SL_MULT_LONG = 12.0; TP_MULT = 5.0; SL_FLOOR = 3.0; MAX_HOLD = 120

def _ema(s, p):
    s = np.asarray(s, dtype=np.float64); n = len(s); out = np.zeros(n)
    if n < p: return out
    k = 2.0/(p+1); out[p-1] = np.mean(s[:p])
    for i in range(p, n):
        out[i] = s[i]*k + out[i-1]*(1-k)
    return out

def calc_rsi(c, p=14):
    c = np.asarray(c, float); n = len(c)
    if n < p+1: return np.full(n, 50.0)
    d = np.diff(c); g = np.where(d>0, d, 0.0); lo = np.where(d<0, -d, 0.0)
    ag, al = np.mean(g[:14]), np.mean(lo[:14]); r = np.full(n, 50.0)
    for i in range(14, n):
        ag = (ag*13+g[i-1])/14; al = (al*13+lo[i-1])/14
        r[i] = 100-100/(1+ag/al) if al>0 else 100
    return r

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n): a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0, a/c*100, 0)

def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    cl = np.array(c['c'], float); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    e12=_ema(cl,12); e20=_ema(cl,20); e26=_ema(cl,26); e50=_ema(cl,50); e80=_ema(cl,80)
    r14=calc_rsi(cl,14); ap=atr_pct(h,l,cl,14)
    dif=e12-e26; dea=_ema(dif,9); hist=2*(dif-dea)
    # 向量化布林带 (20窗口)
    basis=np.convolve(cl, np.ones(20)/20, mode='same')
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
    # 向量化 vol (对数收益 std)
    logret = np.diff(np.log(cl+1e-10))
    for pi,p in enumerate([10,20,40]):
        vol=np.zeros(n)
        for i in range(p,n):
            vol[i]=np.std(logret[i-p:i])*100 if i-p>0 else 0
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24); f[:,27]=np.cos(2*np.pi*hrs/24)
    return np.nan_to_num(f,0)

def backtest(cl, h, l, feat, ap, pred, s, e, lt, st, ht, sym):
    trades=[]
    seg = slice(s, min(e, len(cl)-1))
    feats_seg = feat[seg]
    if len(feats_seg)==0: return trades
    probs = pred(feats_seg)
    idx = np.arange(s, min(e, len(cl)-1))
    lp,sp,hp = probs[:,0],probs[:,1],probs[:,2]
    sig_buy = (hp<=ht)&(lp>lt)&(lp>sp)&(lp>hp)
    sig_sell= (hp<=ht)&(sp>st)&(sp>lp)&(sp>hp)
    for k in range(len(idx)):
        i = idx[k]
        if sig_buy[k]: direction='buy'
        elif sig_sell[k]: direction='sell'
        else: continue
        atr_v=ap[i] if i<len(ap) else 1.0
        if direction=='buy':
            sl=max(atr_v*SL_MULT_LONG,SL_FLOOR); tp=max(atr_v*TP_MULT,2.0)
            slp=cl[i]*(1-sl/100); tpp=cl[i]*(1+tp/100)
            j_end=min(i+MAX_HOLD+1,len(cl))
            hit_sl=np.argmax(l[i+1:j_end]<=slp) if j_end>i+1 else 0
            hit_tp=np.argmax(h[i+1:j_end]>=tpp) if j_end>i+1 else 0
        else:
            sl=max(atr_v*SL_MULT_SHORT,SL_FLOOR); tp=max(atr_v*TP_MULT,2.0)
            slp=cl[i]*(1+sl/100); tpp=cl[i]*(1-tp/100)
            j_end=min(i+MAX_HOLD+1,len(cl))
            hit_sl=np.argmax(h[i+1:j_end]>=slp) if j_end>i+1 else 0
            hit_tp=np.argmax(l[i+1:j_end]<=tpp) if j_end>i+1 else 0
        if hit_sl==0 and hit_tp==0: exit_price=cl[min(i+MAX_HOLD,len(cl)-1)]
        elif hit_sl>0 and (hit_tp==0 or hit_sl<hit_tp): exit_price=slp
        else: exit_price=tpp
        pnl=(exit_price/cl[i]-1)*100-FEE_PCT if direction=='buy' else (1-exit_price/cl[i])*100-FEE_PCT
        trades.append((sym,direction,pnl))
    return trades

def worker(args):
    sym,c,ts,cl,h,l,ap,lt,st,ht,pred = args
    try:
        feat=feat35(c)
        if feat is None: return sym,[]
        mask=(ts>=OOS_START)&(ts<OOS_END); vi=np.where(mask)[0]
        if len(vi)<50: return sym,[]
        return sym, backtest(cl,h,l,feat,ap,pred,vi[0],vi[-1]+1,lt,st,ht,sym)
    except: return sym,[]

d = json.load(open(CACHE, encoding='utf-8'))
candles = d['candles']
G_START = min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
OOS_START = G_START
OOS_END = G_START + int(60*86400000)

booster = lgb.Booster(model_file=MODEL_TXT)
mdl = json.load(open(MODEL_TXT.replace('.txt','.json'), encoding='utf-8'))
LT = mdl['best_thresholds']['long']; ST = mdl['best_thresholds']['short']; HT = mdl['best_thresholds']['hold']
print(f"v6 (35维) 同框架回测 | 校准阈值 long>{LT} short>{ST} hold>{HT}")

jobs=[]
for sym in sorted(candles.keys()):
    c=candles[sym]; n=len(c['ts'])
    if n<200: continue
    ts=np.array(c['ts']); cl=np.array(c['c'],float); h=np.array(c['h'],float); l=np.array(c['l'],float)
    ap=atr_pct(h,l,cl,14)
    jobs.append((sym,c,ts,cl,h,l,ap,LT,ST,HT,booster.predict))

print(f"提交 {len(jobs)} 币, 32 线程...")
all_t=[]; coin_stats={}
with ThreadPoolExecutor(max_workers=32) as ex:
    futs=[ex.submit(worker,j) for j in jobs]
    done=0
    for fut in as_completed(futs):
        sym,tr=fut.result(); done+=1
        if len(tr)>=3:
            pn=[t[2] for t in tr]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
            pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            coin_stats[sym]={'t':len(tr),'pf':pf,'wr':len(w)/len(pn)*100}
            all_t.extend(tr)
        if done%100==0: print(f"  [{done}/{len(jobs)}] {len(coin_stats)}币")

passed={s:v for s,v in coin_stats.items() if v['pf']>=1.4}
print(f"\nv6 (35维) 结果:")
print(f"  有>=3笔交易币: {len(coin_stats)}, 总交易: {len(all_t)}")
print(f"  PF>=1.4入选币: {len(passed)}")
if passed:
    pt=[t for t in all_t if t[0] in passed]
    if pt:
        pn=[t[2] for t in pt]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        print(f"  入选币聚合: 交易={len(pt)} PF={pf:.3f} WR={len(w)/len(pn)*100:.1f}%")
        pfs=[v['pf'] for v in passed.values() if v['pf']<100]
        print(f"  入选币PF中位数: {np.median(pfs):.3f}  PF>=2.0: {sum(1 for p in pfs if p>=2.0)}")
        bl=[t[2] for t in pt if t[1]=='buy']; sh=[t[2] for t in pt if t[1]=='sell']
        if bl: print(f"  入选币做多: {len(bl)}笔 均PnL={np.mean(bl):.3f}%")
        if sh: print(f"  入选币做空: {len(sh)}笔 均PnL={np.mean(sh):.3f}%")
# [2026-08-26] 导出PF>=1.4入选币到 symbols_v6.json (前端分类用)
out={s:{'pf':round(v['pf'],3),'wr':round(v['wr'],1),'t':v['t']} for s,v in passed.items()}
json.dump({'pf14':out},open('ml_v6_results/symbols_v6_full.json','w',encoding='utf-8'),ensure_ascii=False,indent=2)
print(f"  [导出] {len(out)}币 -> ml_v6_results/symbols_v6_full.json")
if all_t:
    pn=[t[2] for t in all_t]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
    pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
    print(f"  [对照] 全样本聚合: PF={pf:.3f} WR={len(w)/len(pn)*100:.1f}%")
print("完成!")
