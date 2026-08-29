#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""v38 参数扫描 — 给 v38 自己找最优参数(不同于硬套v6的)。
特征计算只做一次并缓存; 对每个 (long,short,hold) 组合复用已算特征+概率, 只重算信号判定+退出。
目标: 找到 v38 自己的最优参数, 再和 v6(已最优参数) 公平比。
"""
import json, os, time
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed
import feat38_fast as FF

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_TXT = os.path.join(HERE, 'ml_v38_results', 'model_v38.txt')
CACHE_FUNDING = os.path.join(HERE, '.cache_funding_60d.json')

FEE_PCT = 0.04; SL_MULT_SHORT = 8.0; SL_MULT_LONG = 12.0; TP_MULT = 5.0; SL_FLOOR = 3.0; MAX_HOLD = 120

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n): a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0, a/c*100, 0)

def backtest_for(cl, h, l, ap, probs, s, e, lt, st, ht, sym):
    """给定已算好的整段 probs(N,3) 和评估窗口, 按参数重算。"""
    trades=[]
    seg = slice(s, min(e, len(cl)-1))
    if seg.stop - seg.start <= 0: return trades
    lp,sp,hp = probs[seg,0],probs[seg,1],probs[seg,2]
    idx = np.arange(s, min(e, len(cl)-1))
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

# ---- 预计算: 每个币的特征+概率+评估窗口 ----
print("加载缓存 + 预计算特征/概率 ...")
t0=time.time()
d = json.load(open(CACHE, encoding='utf-8'))
candles = d['candles']
G_START = min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
OOS_START = G_START
OOS_END = G_START + int(60*86400000)
booster = lgb.Booster(model_file=MODEL_TXT)
fund_data={}
if os.path.exists(CACHE_FUNDING): fund_data=json.load(open(CACHE_FUNDING,encoding='utf-8'))

precomp={}
for sym in sorted(candles.keys()):
    c=candles[sym]; n=len(c['ts'])
    if n<200: continue
    ts=np.array(c['ts']); cl=np.array(c['c'],float); h=np.array(c['h'],float); l=np.array(c['l'],float)
    ap=atr_pct(h,l,cl,14)
    feat=FF.feat38(c, fund_data.get(sym,[]))
    if feat is None: continue
    mask=(ts>=OOS_START)&(ts<OOS_END); vi=np.where(mask)[0]
    if len(vi)<50: continue
    s,e = vi[0], vi[-1]+1
    probs = booster.predict(feat[s:e])  # (N,3)
    precomp[sym]=(cl,h,l,ap,probs,s,e)
print(f"  预计算完成: {len(precomp)} 币, 用时 {time.time()-t0:.1f}s")

def eval_params(lt, st, ht):
    all_t=[]; stats={}
    for sym,(cl,h,l,ap,probs,s,e) in precomp.items():
        tr=backtest_for(cl,h,l,ap,probs,s,e,lt,st,ht,sym)
        if len(tr)>=3:
            pn=[t[2] for t in tr]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
            pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            stats[sym]={'t':len(tr),'pf':pf,'wr':len(w)/len(pn)*100}
            all_t.extend(tr)
    passed={s:v for s,v in stats.items() if v['pf']>=1.4}
    # 入选币聚合
    pt=[t for t in all_t if t[0] in passed]
    if pt:
        pn=[t[2] for t in pt]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        wr=len(w)/len(pn)*100
    else:
        pf=0; wr=0
    # 全样本
    if all_t:
        pn=[t[2] for t in all_t]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
        afp=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        awr=len(w)/len(pn)*100
        atot=len(all_t)
    else:
        afp=0; awr=0; atot=0
    return {'pass_n':len(passed),'pass_pf':pf,'pass_wr':wr,'pass_t':len(pt),'all_pf':afp,'all_wr':awr,'all_t':atot}

# ---- 扫描 hold (v38 核心变量) + long/short 网格 ----
holds = [0.4,0.5,0.6,0.7,0.8,0.9,1.0]
ls_grid = [(0.5,0.5),(0.55,0.55),(0.6,0.6)]
rows=[]
print(f"\n{'hold':>5} {'ls':>6} | {'入选币':>5} {'入选PF':>7} {'胜率%':>6} {'入选笔':>7} | {'全样本PF':>8} {'全样本WR':>8} {'总笔':>8}")
for ht in holds:
    for (lt,st) in ls_grid:
        r=eval_params(lt,st,ht)
        tag=f"{lt}/{st}"
        print(f"{ht:>5} {tag:>6} | {r['pass_n']:>5} {r['pass_pf']:>7.3f} {r['pass_wr']:>6.1f} {r['pass_t']:>7} | {r['all_pf']:>8.3f} {r['all_wr']:>8.1f} {r['all_t']:>8}")
        rows.append((ht,lt,st,r))
        # 入选币PF最可信的排名: 选有>=50笔且PF高
print("\n=== 按 入选币PF 排序 (只看 总笔>=1000 的, 排除极端稀疏) ===")
filt=[x for x in rows if x[3]['pass_t']>=1000]
filt.sort(key=lambda x:-x[3]['pass_pf'])
for ht,lt,st,r in filt[:10]:
    print(f"  hold={ht} ls={lt}/{st} -> 入选{r['pass_n']}币 PF={r['pass_pf']:.3f} WR={r['pass_wr']:.1f}% 笔={r['pass_t']} | 全PF={r['all_pf']:.3f}")
print("完成!")
