#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v38 (38维) 严谨回测 — 完全复用 baseline_v6_lgb.py 框架
同一套 OHLCV / OOS窗口 / SL-TP / PF计算，只换模型和特征维度。
目标: 公平同条件对比 v6(35维) vs v38(38维)，验证"+91%提升"是否真实。
"""
import json, os, sys
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_TXT = os.path.join(HERE, 'ml_v38_results', 'model_v38.txt')   # native booster
THRESH_JSON = os.path.join(HERE, 'ml_v38_results', 'thresholds_go.json')
CACHE_FUNDING = os.path.join(HERE, '.cache_funding_60d.json')

# Go引擎实际参数 (与 baseline_v6_lgb.py 一致)
FEE_PCT = 0.04
SL_MULT_SHORT = 8.0
SL_MULT_LONG = 12.0
TP_MULT = 5.0
SL_FLOOR = 3.0
MAX_HOLD = 120

# 38维特征需要的常量 (来自 train_v38.py compute_features)
FUTURE_BARS_REF = 12


def ema(s, p):
    n = len(s)
    if n < p: return np.zeros(n)
    k = 2.0 / (p + 1)
    out = np.zeros(n)
    out[p-1] = np.mean(s[:p])
    for i in range(p, n):
        out[i] = s[i] * k + out[i-1] * (1 - k)
    return out


def calc_rsi(c, p=14):
    n = len(c)
    if n < p+1: return np.full(n, 50.0)
    d = np.diff(c); g, l = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:14]), np.mean(l[:14])
    r = np.full(n, 50.0)
    for i in range(14, n):
        ag = (ag*(p-1)+g[i-1])/p; al = (al*(p-1)+l[i-1])/p
        r[i] = 100-100/(1+ag/al) if al > 0 else 100
    return r


def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n):
        a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0, a/c*100, 0)


def compute_features_38(bars, fund_rates=None):
    """38维特征 (与 train_v38.py compute_features 完全一致)"""
    n = len(bars['ts'])
    if n < 80: return None
    c = np.array(bars['c'], dtype=np.float64); o = np.array(bars['o'], dtype=np.float64)
    h = np.array(bars['h'], dtype=np.float64); l = np.array(bars['l'], dtype=np.float64)
    ema20=ema(c,20); ema50=ema(c,50); ema80=ema(c,80)
    d=np.diff(c); g,lo=np.where(d>0,d,0),np.where(d<0,-d,0)
    ag,al=np.mean(g[:14]),np.mean(lo[:14]); rsi=np.full(n,50.0)
    for i in range(14,n): ag=(ag*13+g[i-1])/14; al=(al*13+lo[i-1])/14; rsi[i]=100-100/(1+ag/al) if al>0 else 100
    tr=np.zeros(n)
    for i in range(1,n): tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    atr=np.zeros(n); atr[14]=np.mean(tr[1:15])
    for i in range(15,n): atr[i]=(atr[i-1]*13+tr[i])/14
    ap=np.where(c>0,atr/c*100,0)
    ema12=ema(c,12); ema26=ema(c,26); macd_dif=ema12-ema26; macd_dea=ema(macd_dif,9)
    bb_width=np.zeros(n); bb_pos=np.zeros(n)
    for i in range(19,n):
        basis=np.mean(c[i-19:i+1]); std=np.std(c[i-19:i+1])
        upper,lower=basis+2*std,basis-2*std
        if basis>0: bb_width[i]=(upper-lower)/basis*100
        if upper>lower: bb_pos[i]=(c[i]-lower)/(upper-lower)*100-50
    fund_rate=np.zeros(n); fund_change=np.zeros(n)
    if fund_rates:
        fund_ts=np.array([x[0] for x in fund_rates]); fund_val=np.array([x[1] for x in fund_rates])
        for i in range(n):
            idx=np.searchsorted(fund_ts,bars['ts'][i])-1
            if idx>=0:
                fund_rate[i]=fund_val[idx]*100
                if idx>=1: fund_change[i]=(fund_val[idx]-fund_val[idx-1])*100
    obi=np.zeros(n)
    for i in range(1,n):
        direction=1.0 if c[i]>=o[i] else -1.0
        vm=np.mean(np.abs(c[max(0,i-20):i+1]-np.mean(c[max(0,i-20):i+1])))
        obi[i]=direction*vm*10
    f=np.zeros((n,38))
    f[:,0]=np.where(ema20>0,(c-ema20)/ema20*100,0)
    f[:,1]=np.where(ema50>0,(c-ema50)/ema50*100,0)
    f[:,2]=np.where(ema80>0,(c-ema80)/ema80*100,0)
    f[:,3]=np.where(ema50>0,(ema20-ema50)/ema50*100,0)
    f[:,4]=np.where(ema80>0,(ema50-ema80)/ema80*100,0)
    f[:,5]=rsi; f[:,6]=ap; f[:,7]=macd_dif; f[:,8]=macd_dea; f[:,9]=2*(macd_dif-macd_dea)
    f[:,10]=bb_width; f[:,11]=bb_pos
    for pi,p in enumerate([1,3,6,12,24,48]):
        if p<n: mask=c[:-p]>0; vals=np.zeros(n-p); vals[mask]=(c[p:][mask]-c[:-p][mask])/c[:-p][mask]*100; f[p:,12+pi]=vals
    f[:,18]=np.where(c>0,(h-l)/c*100,0); f[:,19]=np.where(h>l,(c-o)/(h-l)*100,0)
    for pi,p in enumerate([5,10,20]):
        if p<n: mask=c[:-p]>0; vals=np.zeros(n-p); vals[mask]=(c[p:][mask]-c[:-p][mask])/c[:-p][mask]*100; f[p:,20+pi]=vals
    for pi,vp in enumerate([10,20,40]):
        for i in range(vp,n): rets=np.diff(c[i-vp:i+1])/c[i-vp:i]; f[i,23+pi]=np.std(rets)*100 if len(rets)>0 else 0
    hour=(np.array(bars['ts'])/1000/3600)%24; f[:,26]=np.sin(2*np.pi*hour/24); f[:,27]=np.cos(2*np.pi*hour/24)
    f[:,28]=0
    accel=np.zeros(n)
    for i in range(2,n): accel[i]=((c[i]-c[i-1])-(c[i-1]-c[i-2]))*100
    f[:,29]=accel; f[5:,30]=rsi[5:]-rsi[:-5]; f[:,31]=1.0
    f[:,32]=np.where(h>l,(h-np.maximum(c,o))/(h-l)*100,0)
    f[:,33]=np.where(h>l,(np.minimum(c,o)-l)/(h-l)*100,0); f[:,34]=0
    f[:,35]=fund_rate; f[:,36]=fund_change; f[:,37]=obi
    return np.nan_to_num(f,0)


def backtest(cl, h, l, features, ap, pred_func, start_idx, end_idx, long_thr, short_thr, hold_thr):
    trades = []
    for i in range(start_idx, min(end_idx, len(cl)-1)):
        probs = pred_func(features[i])
        lp, sp, hp = probs[0], probs[1], probs[2]
        if hp > hold_thr: continue
        if lp > long_thr and lp > sp and lp > hp:
            direction = 'buy'
        elif sp > short_thr and sp > lp and sp > hp:
            direction = 'sell'
        else: continue
        entry = cl[i]
        atr_val = ap[i] if i < len(ap) else 1.0
        if direction == 'buy':
            sl_pct = max(atr_val * SL_MULT_LONG, SL_FLOOR)
            tp_pct = max(atr_val * TP_MULT, 2.0)
            sl = entry * (1 - sl_pct/100); tp = entry * (1 + tp_pct/100)
        else:
            sl_pct = max(atr_val * SL_MULT_SHORT, SL_FLOOR)
            tp_pct = max(atr_val * TP_MULT, 2.0)
            sl = entry * (1 + sl_pct/100); tp = entry * (1 - tp_pct/100)
        exit_price = None
        for j in range(i+1, min(i+MAX_HOLD+1, len(cl))):
            if direction == 'buy':
                if l[j] <= sl: exit_price = sl; break
                if h[j] >= tp: exit_price = tp; break
            else:
                if h[j] >= sl: exit_price = sl; break
                if l[j] <= tp: exit_price = tp; break
        if exit_price is None:
            exit_price = cl[min(i+MAX_HOLD, len(cl)-1)]
        if direction == 'buy':
            pnl = (exit_price/entry-1)*100 - FEE_PCT
        else:
            pnl = (1-exit_price/entry)*100 - FEE_PCT
        trades.append({'direction': direction, 'pnl_pct': pnl})
    return trades


def main():
    print("="*60)
    print("v38 (38维) 严谨回测 — 同框架对比 v6")
    print("="*60)

    booster = lgb.Booster(model_file=MODEL_TXT)

    with open(THRESH_JSON, encoding='utf-8') as f:
        thresh = json.load(f)
    global_long = thresh['global']['long']
    global_short = thresh['global']['short']
    hold_thresh = thresh['best_thresholds']['hold'] if 'best_thresholds' in thresh else 0.4
    print(f"  阈值: long>{global_long}, short>{global_short}, hold>{hold_thresh}")

    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    print(f"  缓存: {len(candles)} 币")

    fund_data = {}
    if os.path.exists(CACHE_FUNDING):
        fund_data = json.load(open(CACHE_FUNDING, encoding='utf-8'))

    g_start = min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
    train_end = g_start + 60*86400000
    oos_start = train_end
    oos_end = oos_start + int(30*86400000)

    all_trades = []
    coin_stats = {}
    for idx, sym in enumerate(sorted(candles.keys())):
        c = candles[sym]
        n = len(c['ts'])
        if n < 200: continue
        ts = np.array(c['ts'])
        cl = np.array(c['c'], dtype=np.float64)
        h = np.array(c['h'], dtype=np.float64)
        l = np.array(c['l'], dtype=np.float64)
        ap = atr_pct(h, l, cl, 14)
        features = compute_features_38(c, fund_data.get(sym, []))
        if features is None: continue
        mask = (ts >= oos_start) & (ts < oos_end)
        vi = np.where(mask)[0]
        if len(vi) < 50: continue
        trades = backtest(cl, h, l, features, ap, booster.predict, vi[0], vi[-1]+1,
                          global_long, global_short, hold_thresh)
        if len(trades) >= 3:
            pnls = [t['pnl_pct'] for t in trades]
            wins = [p for p in pnls if p > 0]
            losses = [p for p in pnls if p < 0]
            pf = abs(sum(wins)/sum(losses)) if losses and sum(losses)!=0 else 9.9
            coin_stats[sym] = {'trades':len(trades),'pf':pf,'wr':len(wins)/len(pnls)*100,
                               'longs':sum(1 for t in trades if t['direction']=='buy'),
                               'shorts':sum(1 for t in trades if t['direction']=='sell')}
            all_trades.extend(trades)
        if idx % 100 == 0:
            print(f"  [{idx}/{len(candles)}] {len(coin_stats)} coins")

    print(f"\n{'='*60}")
    print(f"v38 (38维) 回测结果:")
    print(f"  回测币: {len(coin_stats)}, 总交易: {len(all_trades)}")
    if all_trades:
        pnls = [t['pnl_pct'] for t in all_trades]
        wins = [p for p in pnls if p > 0]; losses = [p for p in pnls if p < 0]
        pf = abs(sum(wins)/sum(losses)) if losses and sum(losses)!=0 else 9.9
        print(f"  PF: {pf:.3f}")
        print(f"  WR: {len(wins)/len(pnls)*100:.1f}%")
        pfs = [v['pf'] for v in coin_stats.values() if v['pf'] < 100]
        if pfs:
            print(f"  PF中位数: {np.median(pfs):.3f}")
            print(f"  PF>=1.4: {sum(1 for p in pfs if p>=1.4)} 币")
            print(f"  PF>=2.0: {sum(1 for p in pfs if p>=2.0)} 币")
        longs = [t for t in all_trades if t['direction']=='buy']
        shorts = [t for t in all_trades if t['direction']=='sell']
        if longs: print(f"  做多: {len(longs)} 笔, 均PnL={np.mean([t['pnl_pct']for t in longs]):.3f}%")
        if shorts: print(f"  做空: {len(shorts)} 笔, 均PnL={np.mean([t['pnl_pct']for t in shorts]):.3f}%")
    print(f"\n完成!")


if __name__ == '__main__':
    main()
