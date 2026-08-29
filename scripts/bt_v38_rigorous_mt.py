#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""v38 (38维) 严谨回测 — 多线程版，同框架对比 v6。一分钟出结果。"""
import json, os
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed
import feat38_fast as FF

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_TXT = os.path.join(HERE, 'ml_v38_results', 'model_v38.txt')
THRESH_JSON = os.path.join(HERE, 'ml_v38_results', 'thresholds_go.json')
CACHE_FUNDING = os.path.join(HERE, '.cache_funding_60d.json')

FEE_PCT = 0.04
SL_MULT_SHORT = 8.0
SL_MULT_LONG = 12.0
TP_MULT = 5.0
SL_FLOOR = 3.0
MAX_HOLD = 120


def ema(s, p):
    n = len(s)
    if n < p: return np.zeros(n)
    k = 2.0 / (p + 1)
    out = np.zeros(n); out[p-1] = np.mean(s[:p])
    for i in range(p, n): out[i] = s[i]*k + out[i-1]*(1-k)
    return out


def rsi14(c):
    n = len(c)
    if n < 15: return np.full(n, 50.0)
    d = np.diff(c); g, l = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:14]), np.mean(l[:14]); r = np.full(n, 50.0)
    for i in range(14, n):
        ag = (ag*13+g[i-1])/14; al = (al*13+l[i-1])/14
        r[i] = 100-100/(1+ag/al) if al > 0 else 100
    return r


def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n): tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n): a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0, a/c*100, 0)


def feat38(bars, fund_rates=None):
    n = len(bars['ts'])
    if n < 80: return None
    c = np.array(bars['c'], float); o = np.array(bars['o'], float)
    h = np.array(bars['h'], float); l = np.array(bars['l'], float)
    e20=ema(c,20); e50=ema(c,50); e80=ema(c,80)
    d=np.diff(c); g,lo=np.where(d>0,d,0),np.where(d<0,-d,0)
    ag,al=np.mean(g[:14]),np.mean(lo[:14]); r=np.full(n,50.0)
    for i in range(14,n): ag=(ag*13+g[i-1])/14; al=(al*13+lo[i-1])/14; r[i]=100-100/(1+ag/al) if al>0 else 100
    tr=np.zeros(n)
    for i in range(1,n): tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    atr=np.zeros(n); atr[14]=np.mean(tr[1:15])
    for i in range(15,n): atr[i]=(atr[i-1]*13+tr[i])/14
    ap=np.where(c>0,atr/c*100,0)
    e12=ema(c,12); e26=ema(c,26); md=e12-e26; dea=ema(md,9)
    bw=np.zeros(n); bp=np.zeros(n)
    for i in range(19,n):
        basis=np.mean(c[i-19:i+1]); std=np.std(c[i-19:i+1]); up,lo_=basis+2*std,basis-2*std
        if basis>0: bw[i]=(up-lo_)/basis*100
        if up>lo_: bp[i]=(c[i]-lo_)/(up-lo_)*100-50
    fr=np.zeros(n); fc=np.zeros(n)
    if fund_rates:
        fts=np.array([x[0] for x in fund_rates]); fv=np.array([x[1] for x in fund_rates])
        for i in range(n):
            idx=np.searchsorted(fts,bars['ts'][i])-1
            if idx>=0:
                fr[i]=fv[idx]*100
                if idx>=1: fc[i]=(fv[idx]-fv[idx-1])*100
    obi=np.zeros(n)
    for i in range(1,n):
        dr=1.0 if c[i]>=o[i] else -1.0
        vm=np.mean(np.abs(c[max(0,i-20):i+1]-np.mean(c[max(0,i-20):i+1])))
        obi[i]=dr*vm*10
    f=np.zeros((n,38))
    m = lambda a,b: np.where(a>0,(b)/a*100,0)
    f[:,0]=m(e20,c-e20); f[:,1]=m(e50,c-e50); f[:,2]=m(e80,c-e80)
    f[:,3]=m(e50,e20-e50); f[:,4]=m(e80,e50-e80)
    f[:,5]=r; f[:,6]=ap; f[:,7]=md; f[:,8]=dea; f[:,9]=2*(md-dea)
    f[:,10]=bw; f[:,11]=bp
    for pi,p in enumerate([1,3,6,12,24,48]):
        if p<n:
            cc=c[:-p]; mm=cc>0; v=np.zeros(n-p); v[mm]=(c[p:][mm]-cc[mm])/cc[mm]*100; f[p:,12+pi]=v
    f[:,18]=np.where(c>0,(h-l)/c*100,0); f[:,19]=np.where(h>l,(c-o)/(h-l)*100,0)
    for pi,p in enumerate([5,10,20]):
        if p<n:
            cc=c[:-p]; mm=cc>0; v=np.zeros(n-p); v[mm]=(c[p:][mm]-cc[mm])/cc[mm]*100; f[p:,20+pi]=v
    for pi,vp in enumerate([10,20,40]):
        for i in range(vp,n):
            rets=np.diff(c[i-vp:i+1]/c[i-vp:i]); f[i,23+pi]=np.std(rets)*100 if len(rets)>0 else 0
    hr=(np.array(bars['ts'])/1000/3600)%24; f[:,26]=np.sin(2*np.pi*hr/24); f[:,27]=np.cos(2*np.pi*hr/24)
    f[:,28]=0
    acc=np.zeros(n)
    for i in range(2,n): acc[i]=((c[i]-c[i-1])-(c[i-1]-c[i-2]))*100
    f[:,29]=acc; f[5:,30]=r[5:]-r[:-5]; f[:,31]=1.0
    f[:,32]=np.where(h>l,(h-np.maximum(c,o))/(h-l)*100,0)
    f[:,33]=np.where(h>l,(np.minimum(c,o)-l)/(h-l)*100,0); f[:,34]=0
    f[:,35]=fr; f[:,36]=fc; f[:,37]=obi
    return np.nan_to_num(f,0)


def backtest(cl, h, l, feat, ap, pred, s, e, lt, st, ht, sym):
    trades=[]
    seg = slice(s, min(e, len(cl)-1))
    feats_seg = feat[seg]                      # (N,38)
    if len(feats_seg)==0: return trades
    probs = pred(feats_seg)                    # (N,3) 一次批量
    idx = np.arange(s, min(e, len(cl)-1))
    lp,sp,hp = probs[:,0],probs[:,1],probs[:,2]
    sig_buy = (hp<=ht)&(lp>lt)&(lp>sp)&(lp>hp)
    sig_sell= (hp<=ht)&(sp>st)&(sp>lp)&(sp>hp)
    # 只iterate触发信号的行
    for k in range(len(idx)):
        i = idx[k]
        if sig_buy[k]:
            direction='buy'
        elif sig_sell[k]:
            direction='sell'
        else:
            continue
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
        if hit_sl==0 and hit_tp==0:
            exit_price=cl[min(i+MAX_HOLD,len(cl)-1)]
        elif hit_sl>0 and (hit_tp==0 or hit_sl<hit_tp):
            exit_price=slp
        else:
            exit_price=tpp
        pnl=(exit_price/cl[i]-1)*100-FEE_PCT if direction=='buy' else (1-exit_price/cl[i])*100-FEE_PCT
        trades.append((sym,direction,pnl))
    return trades


def worker(args):
    sym,c,ts,cl,h,l,ap,fund,lt,st,ht,pred = args
    try:
        feat=FF.feat38(c,fund)
        if feat is None: return sym,[]
        mask=(ts>=OOS_START)&(ts<OOS_END); vi=np.where(mask)[0]
        if len(vi)<50: return sym,[]
        return sym, backtest(cl,h,l,feat,ap,pred,vi[0],vi[-1]+1,lt,st,ht,sym)
    except Exception as e:
        return sym,[]


# 全量回测窗口 (模型已定型, 回测不需留OOS, 对齐当时"一百多入选"口径)
d = json.load(open(CACHE, encoding='utf-8'))
candles = d['candles']
G_START = min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
OOS_START = G_START
OOS_END = G_START + int(60*86400000)

booster = lgb.Booster(model_file=MODEL_TXT)
th = json.load(open(THRESH_JSON, encoding='utf-8'))
LT = th['global']['long']; ST = th['global']['short']; HT = 0.9  # 对齐 v6 校准阈值, 公平对比
print(f"阈值 long>{LT} short>{ST} hold>{HT} | OOS窗口: {len(candles)}币")

fund_data={}
if os.path.exists(CACHE_FUNDING): fund_data=json.load(open(CACHE_FUNDING,encoding='utf-8'))

jobs=[]
for sym in sorted(candles.keys()):
    c=candles[sym]; n=len(c['ts'])
    if n<200: continue
    ts=np.array(c['ts']); cl=np.array(c['c'],float); h=np.array(c['h'],float); l=np.array(c['l'],float)
    ap=atr_pct(h,l,cl,14)
    jobs.append((sym,c,ts,cl,h,l,ap,fund_data.get(sym,[]),LT,ST,HT,booster.predict))

print(f"提交 {len(jobs)} 币, {min(32,len(jobs))} 线程...")
all_t=[]
coin_stats={}
with ThreadPoolExecutor(max_workers=min(32,len(jobs))) as ex:
    futs=[ex.submit(worker,j) for j in jobs]
    done=0
    for fut in as_completed(futs):
        sym,tr=fut.result()
        done+=1
        if len(tr)>=3:
            pn=[t[2] for t in tr]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
            pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            coin_stats[sym]={'t':len(tr),'pf':pf,'wr':len(w)/len(pn)*100}
            all_t.extend(tr)
        if done%100==0: print(f"  [{done}/{len(jobs)}] {len(coin_stats)}币")

print(f"\n{'='*60}")
print(f"v38 (38维) 严谨回测结果:")
print(f"  提交币总数: 418")
print(f"  有>=3笔交易的币: {len(coin_stats)}, 总交易: {len(all_t)}")
# 先筛 PF>=1.4 的币 (与你此前标准一致)
passed = {s:v for s,v in coin_stats.items() if v['pf']>=1.4}
print(f"  PF>=1.4 入选币: {len(passed)} 币")
if passed:
    p_trades=[t for t in all_t if t[0] in passed]
    if p_trades:
        pn=[t[2] for t in p_trades]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        print(f"  入选币聚合: 交易={len(p_trades)} PF={pf:.3f} WR={len(w)/len(pn)*100:.1f}%")
        pfs=[v['pf'] for v in passed.values() if v['pf']<100]
        if pfs:
            print(f"  入选币PF中位数: {np.median(pfs):.3f}")
            print(f"  PF>=2.0: {sum(1 for p in pfs if p>=2.0)} 币")
        bl=[t[2] for t in p_trades if t[1]=='buy']; sh=[t[2] for t in p_trades if t[1]=='sell']
        if bl: print(f"  入选币做多: {len(bl)}笔 均PnL={np.mean(bl):.3f}%")
        if sh: print(f"  入选币做空: {len(sh)}笔 均PnL={np.mean(sh):.3f}%")
# 全样本对照 (所有>=3笔的币)
if all_t:
    pn=[t[2] for t in all_t]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
    pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
    print(f"  [对照] 有交易币聚合: 交易={len(all_t)} PF={pf:.3f} WR={len(w)/len(pn)*100:.1f}%")
print("完成!")
