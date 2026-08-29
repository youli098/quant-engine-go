#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
多标签生成器 v2.1 (兼容版)
支持仅5m数据生成标签，缺失的volume/1H/15m特征回退到5m特征
"""
import json, os, sys, time, warnings, pickle
import numpy as np
import gc

warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
# 使用现有缓存
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
OUTPUT_LABELS = os.path.join(BASE, 'ml_v7_results', 'multi_labels.pkl')

os.makedirs(os.path.join(BASE, 'ml_v7_results'), exist_ok=True)

# 参数
TRAIN_DAYS = 40
OOS_DAYS = 20
FUTURE_BARS = 12
FEE_PCT = 0.08
MIN_EDGE = 0.25
SAMPLE_STRIDE = 3

np.random.seed(42)

def ema(a, p):
    n = len(a); r = np.zeros(n)
    if n >= p:
        r[p-1] = np.mean(a[:p]); k = 2/(p+1)
        for i in range(p, n):
            r[i] = a[i]*k + r[i-1]*(1-k)
    return r

def calc_rsi(c, p=14):
    n = len(c); r = np.full(n, 50.)
    if n < p+1: return r
    d = np.diff(c); g, l = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:p]), np.mean(l[:p])
    for i in range(p, n):
        if i > p:
            ag = (ag*(p-1) + g[i-1])/p
            al = (al*(p-1) + l[i-1])/p
        r[i] = 100 - 100/(1+ag/al) if al > 0 else 100
    return r

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n):
        a[i] = (a[i-1]*(p-1) + tr[i])/p
    return np.where(c > 0, a/c*100, 0)

def compute_features(bars_5m):
    """计算35维特征 (兼容无volume数据)"""
    n = len(bars_5m['ts'])
    if n < 80: return None
    
    c = np.array(bars_5m['c'], dtype=np.float64)
    o = np.array(bars_5m['o'], dtype=np.float64)
    h = np.array(bars_5m['h'], dtype=np.float64)
    l = np.array(bars_5m['l'], dtype=np.float64)
    v = np.array(bars_5m.get('vol', [0]*n), dtype=np.float64)
    has_vol = 'vol' in bars_5m and np.sum(v) > 0
    
    e12 = ema(c, 12); e20 = ema(c, 20); e26 = ema(c, 26); e50 = ema(c, 50); e80 = ema(c, 80)
    r14 = calc_rsi(c, 14); ap = atr_pct(h, l, c, 14)
    dif = e12 - e26; dea = ema(dif, 9); hist = 2*(dif - dea)
    
    bm = np.zeros(n); bs = np.zeros(n)
    for i in range(20, n):
        bm[i] = np.mean(c[i-20:i]); bs[i] = np.std(c[i-20:i])
    bu = bm + 2*bs; bl = bm - 2*bs
    
    f = np.zeros((n, 35), dtype=np.float64)
    f[:,0] = np.where(e20>0, (c-e20)/e20*100, 0)
    f[:,1] = np.where(e50>0, (c-e50)/e50*100, 0)
    f[:,2] = np.where(e80>0, (c-e80)/e80*100, 0)
    f[:,3] = np.where(e50>0, (e20-e50)/e50*100, 0)
    f[:,4] = np.where(e80>0, (e50-e80)/e80*100, 0)
    f[:,5] = r14; f[:,6] = ap; f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    f[:,10] = np.where(bm>0, (bu-bl)/bm*100, 0)
    f[:,11] = np.where((bu-bl)>0, (c-bl)/(bu-bl)*100-50, 0)
    
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (c[p:]-c[:-p])/np.where(c[:-p]>0, c[:-p], 1)*100
        f[:,12+pi] = ret
    
    f[:,18] = np.where(c>0, (h-l)/c*100, 0)
    f[:,19] = np.where((h-l)>0, (c-o)/(h-l)*100, 0)
    
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (c[p:]-c[:-p])/np.where(c[:-p]>0, c[:-p], 1)*100
        f[:,20+pi] = mom
    
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n):
            if p > 1:
                rets = np.diff(np.log(c[i-p:i]+1e-10))
                vol[i] = np.std(rets)*100 if len(rets) > 0 else 0
        f[:,23+pi] = vol
    
    hrs = np.array([(t/1000/3600)%24 for t in bars_5m['ts']])
    f[:,26] = np.sin(2*np.pi*hrs/24); f[:,27] = np.cos(2*np.pi*hrs/24)
    
    # volume特征 (如果没有volume数据则保持0)
    if has_vol:
        vol_ma = np.zeros(n)
        for i in range(20, n): vol_ma[i] = np.mean(v[i-20:i])
        f[:,28] = np.where(vol_ma>0, (v/vol_ma-1)*100, 0)
        vol40 = np.zeros(n)
        for i in range(40, n): vol40[i] = np.mean(v[i-40:i])
        f[:,34] = np.where(vol40>0, (v/vol40-1)*100, 0)
    else:
        f[:,28] = 0; f[:,34] = 0
    
    accel = np.zeros(n)
    if n > 3: accel[2:] = (c[2:]-c[1:-1])-(c[1:-1]-c[:-2])
    f[:,29] = accel*100
    
    rc = np.zeros(n)
    if n > 5: rc[5:] = r14[5:]-r14[:-5]
    f[:,30] = rc
    
    vs = np.zeros(n); vl = np.zeros(n)
    for i in range(10, n): vs[i] = np.std(np.diff(np.log(c[i-10:i]+1e-10)))
    for i in range(40, n): vl[i] = np.std(np.diff(np.log(c[i-40:i]+1e-10)))
    f[:,31] = np.where(vl>0, vs/vl, 1.0)
    
    uw = np.where(h > np.maximum(o, c), h-np.maximum(o, c), 0)
    f[:,32] = np.where((h-l)>0, uw/(h-l)*100, 0)
    lw = np.where(np.minimum(o, c) > l, np.minimum(o, c)-l, 0)
    f[:,33] = np.where((h-l)>0, lw/(h-l)*100, 0)
    
    return np.nan_to_num(f, 0)

def make_multi_labels(bars_5m):
    """生成5维标签"""
    n = len(bars_5m['ts'])
    if n < FUTURE_BARS + 80: return None
    
    c = np.array(bars_5m['c'], dtype=np.float64)
    h = np.array(bars_5m['h'], dtype=np.float64)
    l = np.array(bars_5m['l'], dtype=np.float64)
    ap = atr_pct(h, l, c, 14)
    
    direction_labels = np.full(n, 2, dtype=np.int32)
    strength_labels = np.zeros(n, dtype=np.float64)
    vol_regime_labels = np.full(n, 2, dtype=np.int32)
    hold_period_labels = np.full(n, 1, dtype=np.int32)
    risk_scores = np.zeros(n, dtype=np.float64)
    
    for i in range(80, n - FUTURE_BARS, SAMPLE_STRIDE):
        future_long = (c[i + FUTURE_BARS] / c[i] - 1) * 100 - FEE_PCT
        future_short = (1 - c[i + FUTURE_BARS] / c[i]) * 100 - FEE_PCT
        
        # 方向 (用绝对收益阈值区分WEAK/STRONG)
        if future_long > MIN_EDGE and future_long > future_short:
            if future_long > 0.6:
                direction_labels[i] = 0  # STRONG_LONG
            else:
                direction_labels[i] = 1  # WEAK_LONG
            strength_labels[i] = future_long
        elif future_short > MIN_EDGE and future_short > future_long:
            if future_short > 0.6:
                direction_labels[i] = 4  # STRONG_SHORT
            else:
                direction_labels[i] = 3  # WEAK_SHORT
            strength_labels[i] = -future_short
        else:
            direction_labels[i] = 2  # HOLD
            strength_labels[i] = 0
        
        # 波动机制
        atr_current = ap[i]
        if i >= 48:
            atr_p25 = np.percentile(ap[i-48:i+1], 25)
            atr_p75 = np.percentile(ap[i-48:i+1], 75)
            atr_change = (ap[i] - ap[max(0,i-5)]) / ap[max(0,i-5)] * 100 if ap[max(0,i-5)] > 0 else 0
            if atr_change > 50: vol_regime_labels[i] = 3
            elif atr_change < -30: vol_regime_labels[i] = 4
            elif atr_current > atr_p75: vol_regime_labels[i] = 2
            elif atr_current < atr_p25: vol_regime_labels[i] = 0
            else: vol_regime_labels[i] = 1
        else:
            vol_regime_labels[i] = 1
        
        # 持仓周期
        expected_return = abs(strength_labels[i])
        return_per_atr = expected_return / atr_current if atr_current > 0 else 0
        confidence = min(abs(strength_labels[i]) / 2.0, 1.0)
        if return_per_atr > 3.0 and confidence > 0.6:
            hold_period_labels[i] = 2 if expected_return > 2.0 else 1
        elif return_per_atr > 1.5:
            hold_period_labels[i] = 1
        else:
            hold_period_labels[i] = 0
        
        # 风险评分
        future_c = c[i:i+FUTURE_BARS+1]
        if len(future_c) > 0:
            peak = future_c[0]; max_drawdown = 0
            for fc in future_c:
                if fc > peak: peak = fc
                dd = (fc - peak) / peak * 100
                if dd < max_drawdown: max_drawdown = dd
            dd_prob = min(abs(max_drawdown) / 5.0, 1.0)
            rets = np.diff(c[max(0,i-20):i+1])
            skew_risk = 0
            if len(rets) > 2:
                m_, s_ = np.mean(rets), np.std(rets)
                if s_ > 0: skew_risk = abs(np.mean(((rets-m_)/s_)**3)) / 3.0
            risk_scores[i] = 100 * (1 - dd_prob) * (1 - min(skew_risk, 0.5))
        else:
            risk_scores[i] = 50
    
    return {
        'direction': direction_labels,
        'strength': strength_labels,
        'vol_regime': vol_regime_labels,
        'hold_period': hold_period_labels,
        'risk_score': risk_scores,
    }

def main():
    print("="*60)
    print("多标签生成器 v2.1 (兼容版)")
    print("="*60)
    
    print("\n[1/4] 加载5m缓存...")
    with open(CACHE_5M, encoding='utf-8') as f:
        raw5m = json.load(f)
    candles5m = raw5m['candles']
    print(f"  5m: {len(candles5m)}币")
    
    # 检查是否有volume
    has_vol = 'vol' in list(candles5m.values())[0]
    print(f"  有volume数据: {has_vol}")
    
    all_ts = [candles5m[s]['ts'][0] for s in candles5m if len(candles5m[s].get('ts',[])) > 100]
    g_start = min(all_ts)
    train_end = g_start + TRAIN_DAYS * 86400000
    val_end = train_end + OOS_DAYS * 86400000
    
    print(f"\n  Train: {g_start} -> {train_end}")
    print(f"  OOS:   {train_end} -> {val_end}")
    
    print("\n[2/4] 生成特征+标签...")
    all_data = {}
    
    for idx, sym in enumerate(sorted(candles5m.keys())):
        bars5m = candles5m[sym]
        ts = np.array(bars5m['ts'])
        n = len(ts)
        if n < 200: continue
        
        mask_train = ts < train_end
        mask_oos = (ts >= train_end) & (ts < val_end)
        
        if mask_train.sum() < 100 or mask_oos.sum() < 50: continue
        
        # Train
        train_bars = {k: np.array(v)[mask_train].tolist() for k, v in bars5m.items()}
        feats_train = compute_features(train_bars)
        labels_train = make_multi_labels(train_bars)
        
        # OOS
        oos_bars = {k: np.array(v)[mask_oos].tolist() for k, v in bars5m.items()}
        feats_oos = compute_features(oos_bars)
        labels_oos = make_multi_labels(oos_bars)
        
        if feats_train is None or labels_train is None: continue
        if feats_oos is None or labels_oos is None: continue
        
        all_data[sym] = {
            'train': {'feats': feats_train, 'labels': labels_train, 'n': feats_train.shape[0]},
            'oos': {'feats': feats_oos, 'labels': labels_oos, 'n': feats_oos.shape[0]},
            'oos_raw': {'c': np.array(oos_bars['c']), 'h': np.array(oos_bars['h']), 
                        'l': np.array(oos_bars['l']), 'ts': np.array(oos_bars['ts'])},
        }
        
        if idx % 50 == 0:
            print(f"  [{idx}/{len(candles5m)}] {len(all_data)} ok")
            gc.collect()
    
    print(f"\n[3/4] 保存数据...")
    pickle.dump(all_data, open(OUTPUT_LABELS, 'wb'))
    print(f"  保存: {OUTPUT_LABELS} ({os.path.getsize(OUTPUT_LABELS)/1024/1024:.1f}MB)")
    
    print(f"\n[4/4] 标签统计:")
    n_total = sum(d['train']['n'] for d in all_data.values())
    print(f"  总样本: {n_total}")
    dir_names = ['STRONG_LONG', 'WEAK_LONG', 'HOLD', 'WEAK_SHORT', 'STRONG_SHORT']
    dir_counts = [0]*5
    for d in all_data.values():
        for i in range(d['train']['n']):
            dir_counts[d['train']['labels']['direction'][i]] += 1
    for i, name in enumerate(dir_names):
        print(f"  {name}: {dir_counts[i]} ({dir_counts[i]/n_total*100:.1f}%)")
    
    print(f"\n  有效币种: {len(all_data)}")
    print("完成!")

if __name__ == '__main__':
    main()
