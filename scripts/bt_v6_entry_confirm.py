#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""v6入场确认对比: immediate(基准) vs breakout(下一根突破确认) vs momentum(下一根动量确认).
复用 bt_v6_fair 核心逻辑(三分类+hold>0.9+ATR动态SL+全60天OOS), 仅加入场确认模式.
"""
import json, os, re
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_TXT = os.path.join(HERE, 'ml_v6_results', 'model_v6.txt')
THRESH_JSON = os.path.join(HERE, 'ml_v6_results', 'thresholds_go.json')

FEE_PCT = 0.04; SL_MULT_SHORT = 8.0; SL_MULT_LONG = 12.0; TP_MULT = 5.0; SL_FLOOR = 3.0; MAX_HOLD = 120
MODES = ['immediate', 'breakout', 'momentum']

# 从 bt_v6_fair.py 复制核心函数 (避免 import 触发其 __main__ 全量回测)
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
    logret = np.diff(np.log(cl+1e-10))
    for pi,p in enumerate([10,20,40]):
        vol=np.zeros(n)
        for i in range(p,n):
            vol[i]=np.std(logret[i-p:i])*100 if i-p>0 else 0
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24); f[:,27]=np.cos(2*np.pi*hrs/24)
    return np.nan_to_num(f,0)

atr_pct = atr_pct; feat35 = feat35

def load_model():
    booster = lgb.Booster(model_file=MODEL_TXT)
    mdl = json.load(open(MODEL_TXT.replace('.txt','.json'), encoding='utf-8'))
    LT = mdl['best_thresholds']['long']; ST = mdl['best_thresholds']['short']; HT = mdl['best_thresholds']['hold']
    return booster, LT, ST, HT

def sig_at(i, lp, sp, hp, lt, st, ht):
    if hp[i] <= ht and lp[i] > lt and lp[i] > sp[i] and lp[i] > hp[i]: return 'buy'
    if hp[i] <= ht and sp[i] > st and sp[i] > lp[i] and sp[i] > hp[i]: return 'sell'
    return None

def worker(args):
    sym, c, lt, st, ht, pred, mode = args
    try:
        n = len(c['ts'])
        if n < 200: return sym, []
        cl=np.array(c['c'],float); h=np.array(c['h'],float); l=np.array(c['l'],float)
        ap=atr_pct(h,l,cl,14)
        feat = feat35(c)
        if feat is None: return sym, []
        probs = pred(feat)
        if probs.shape[1] < 3: return sym, []
        lp, sp, hp = probs[:,0], probs[:,1], probs[:,2]
        trades = []
        for i in range(n-1):
            sig = sig_at(i, lp, sp, hp, lt, st, ht)
            if sig is None: continue
            if mode in ('breakout','momentum'):
                # 下一根确认: buy需 cl[i+1]>cl[i], sell需 cl[i+1]<cl[i]
                if sig=='buy' and not (cl[i+1] > cl[i]): continue
                if sig=='sell' and not (cl[i+1] < cl[i]): continue
                entry_i = i+1
            else:
                entry_i = i
            if entry_i+1 >= n: break
            atr_v = ap[entry_i] if entry_i < len(ap) else 1.0
            if sig=='buy':
                sl=max(atr_v*SL_MULT_LONG, SL_FLOOR); tp=max(atr_v*TP_MULT, 2.0)
                slp=cl[entry_i]*(1-sl/100); tpp=cl[entry_i]*(1+tp/100)
            else:
                sl=max(atr_v*SL_MULT_SHORT, SL_FLOOR); tp=max(atr_v*TP_MULT, 2.0)
                slp=cl[entry_i]*(1+sl/100); tpp=cl[entry_i]*(1-tp/100)
            j_end=min(entry_i+MAX_HOLD+1, n)
            if sig=='buy':
                hit_sl=np.argmax(l[entry_i+1:j_end]<=slp) if j_end>entry_i+1 else 0
                hit_tp=np.argmax(h[entry_i+1:j_end]>=tpp) if j_end>entry_i+1 else 0
            else:
                hit_sl=np.argmax(h[entry_i+1:j_end]>=slp) if j_end>entry_i+1 else 0
                hit_tp=np.argmax(l[entry_i+1:j_end]<=tpp) if j_end>entry_i+1 else 0
            if hit_sl==0 and hit_tp==0: exit_price=cl[min(entry_i+MAX_HOLD, n-1)]
            elif hit_sl>0 and (hit_tp==0 or hit_sl<hit_tp): exit_price=slp
            else: exit_price=tpp
            pnl=(exit_price/cl[entry_i]-1)*100-FEE_PCT if sig=='buy' else (1-exit_price/cl[entry_i])*100-FEE_PCT
            trades.append((sym, sig, pnl))
        return sym, trades
    except Exception as e:
        return sym, []

def main():
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    booster, LT, ST, HT = load_model()
    print(f"v6入场确认对比 | 校准 long>{LT} short>{ST} hold>{HT} | 币数={len(candles)}")
    # 预计算所有币的 feat+probs (一次)
    print("  预计算特征+预测...", flush=True)
    pre = {}
    jobs=[(sym,c) for sym,c in candles.items() if len(c.get('ts',[]))>=200]
    def calc(sym,c):
        try:
            cl=np.array(c['c'],float); h=np.array(c['h'],float); l=np.array(c['l'],float)
            ap=atr_pct(h,l,cl,14); feat=feat35(c)
            if feat is None: return sym,None
            probs=booster.predict(feat)
            if probs.shape[1]<3: return sym,None
            sig=np.array(['buy' if (probs[i,2]<=HT and probs[i,0]>LT and probs[i,0]>probs[i,1] and probs[i,0]>probs[i,2]) else ('sell' if (probs[i,2]<=HT and probs[i,1]>ST and probs[i,1]>probs[i,0] and probs[i,1]>probs[i,2]) else None) for i in range(probs.shape[0])])
            return sym,(cl,h,l,ap,sig)
        except Exception as e:
            return sym,None
    with ThreadPoolExecutor(max_workers=32) as ex:
        for fut in as_completed([ex.submit(calc,sym,c) for sym,c in jobs]):
            sym,r=fut.result()
            if r: pre[sym]=r
    print(f"  预计算完成: {len(pre)}币", flush=True)
    for mode in MODES:
        all_t=[]; coin_stats={}
        for sym,(cl,h,l,ap,sig) in pre.items():
            n=len(cl); trades=[]
            for i in range(n-1):
                s=sig[i]
                if s is None: continue
                if mode in ('breakout','momentum'):
                    if s=='buy' and not (cl[i+1] > cl[i]): continue
                    if s=='sell' and not (cl[i+1] < cl[i]): continue
                    entry_i=i+1
                else:
                    entry_i=i
                if entry_i+1 >= n: break
                atr_v = ap[entry_i] if entry_i < len(ap) else 1.0
                if s=='buy':
                    sl=max(atr_v*SL_MULT_LONG, SL_FLOOR); tp=max(atr_v*TP_MULT, 2.0)
                    slp=cl[entry_i]*(1-sl/100); tpp=cl[entry_i]*(1+tp/100)
                else:
                    sl=max(atr_v*SL_MULT_SHORT, SL_FLOOR); tp=max(atr_v*TP_MULT, 2.0)
                    slp=cl[entry_i]*(1+sl/100); tpp=cl[entry_i]*(1-tp/100)
                j_end=min(entry_i+MAX_HOLD+1, n)
                if s=='buy':
                    hit_sl=np.argmax(l[entry_i+1:j_end]<=slp) if j_end>entry_i+1 else 0
                    hit_tp=np.argmax(h[entry_i+1:j_end]>=tpp) if j_end>entry_i+1 else 0
                else:
                    hit_sl=np.argmax(h[entry_i+1:j_end]>=slp) if j_end>entry_i+1 else 0
                    hit_tp=np.argmax(l[entry_i+1:j_end]<=tpp) if j_end>entry_i+1 else 0
                if hit_sl==0 and hit_tp==0: exit_price=cl[min(entry_i+MAX_HOLD, n-1)]
                elif hit_sl>0 and (hit_tp==0 or hit_sl<hit_tp): exit_price=slp
                else: exit_price=tpp
                pnl=(exit_price/cl[entry_i]-1)*100-FEE_PCT if s=='buy' else (1-exit_price/cl[entry_i])*100-FEE_PCT
                trades.append((sym,s,pnl))
            if len(trades)>=3:
                pn=[t[2] for t in trades]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
                pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
                coin_stats[sym]={'t':len(trades),'pf':pf,'wr':len(w)/len(pn)*100}
                all_t.extend(trades)
        passed={s:v for s,v in coin_stats.items() if v['pf']>=1.4}
        if all_t:
            pn=[t[2] for t in all_t]; w=[p for p in pn if p>0]; lo=[p for p in pn if p<0]
            pf_all=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            print(f"[{mode}] 总交易={len(all_t)} 全样本PF={pf_all:.3f} WR={len(w)/len(pn)*100:.1f}% | 入选币(PF>=1.4)={len(passed)}")
        else:
            print(f"[{mode}] 无交易")

if __name__=='__main__':
    main()
