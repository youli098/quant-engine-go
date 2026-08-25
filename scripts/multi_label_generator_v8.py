#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
多标签生成器 v3.0 — 53维特征 + 缩短标签horizon
扩展: 接入1H/15m聚合、volume特征、缩短horizon到4根(20min)对齐SL/TP
"""
import json, os, sys, time, gc
import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(HERE, '.cache_5m_60d_extended.json')
CACHE_1H = os.path.join(HERE, '.cache_1H_60d.json')
CACHE_15M = os.path.join(HERE, '.cache_15m_60d.json')
OUT = os.path.join(HERE, 'ml_v8_results')
os.makedirs(OUT, exist_ok=True)

FUTURE_BARS = 4  # 4根5m = 20min (对齐Go引擎MRMaxHoldMin=30)
FEE_PCT = 0.08  # 0.08% taker fee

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
    d = np.diff(c)
    g, l = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:p]), np.mean(l[:p])
    r = np.full(n, 50.0)
    for i in range(p, n):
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

def compute_features_53(bars_5m, bars_1H=None, bars_15m=None):
    """53维特征: 35维5m + 9维1H + 6维15m + 3维volume"""
    n = len(bars_5m['ts'])
    if n < 80: return None
    
    c = np.array(bars_5m['c'], dtype=np.float64)
    o = np.array(bars_5m['o'], dtype=np.float64)
    h = np.array(bars_5m['h'], dtype=np.float64)
    l = np.array(bars_5m['l'], dtype=np.float64)
    v = np.array(bars_5m.get('vol', [0]*n), dtype=np.float64)
    has_vol = np.sum(v) > 0
    
    # === 5m 特征 (35维) ===
    e12 = ema(c, 12); e20 = ema(c, 20); e26 = ema(c, 26); e50 = ema(c, 50); e80 = ema(c, 80)
    r14 = calc_rsi(c, 14); ap = atr_pct(h, l, c, 14)
    dif = e12 - e26; dea = ema(dif, 9); hist = 2*(dif - dea)
    
    bm = np.zeros(n); bs = np.zeros(n)
    for i in range(20, n):
        bm[i] = np.mean(c[i-20:i]); bs[i] = np.std(c[i-20:i])
    bu = bm + 2*bs; bl = bm - 2*bs
    
    f5m = np.zeros((n, 35), dtype=np.float64)
    f5m[:,0] = np.where(e20>0, (c-e20)/e20*100, 0)
    f5m[:,1] = np.where(e50>0, (c-e50)/e50*100, 0)
    f5m[:,2] = np.where(e80>0, (c-e80)/e80*100, 0)
    f5m[:,3] = np.where(e50>0, (e20-e50)/e50*100, 0)
    f5m[:,4] = np.where(e80>0, (e50-e80)/e80*100, 0)
    f5m[:,5] = r14; f5m[:,6] = ap; f5m[:,7] = dif; f5m[:,8] = dea; f5m[:,9] = hist
    f5m[:,10] = np.where(bm>0, (bu-bl)/bm*100, 0)
    f5m[:,11] = np.where((bu-bl)>0, (c-bl)/(bu-bl)*100-50, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (c[p:]-c[:-p])/np.where(c[:-p]>0, c[:-p], 1)*100
        f5m[:,12+pi] = ret
    f5m[:,18] = np.where(c>0, (h-l)/c*100, 0)
    f5m[:,19] = np.where((h-l)>0, (c-o)/(h-l)*100, 0)
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (c[p:]-c[:-p])/np.where(c[:-p]>0, c[:-p], 1)*100
        f5m[:,20+pi] = mom
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n):
            rets = np.diff(np.log(c[i-p:i]+1e-10))
            vol[i] = np.std(rets)*100 if len(rets) > 0 else 0
        f5m[:,23+pi] = vol
    hrs = np.array([(t/1000/3600)%24 for t in bars_5m['ts']])
    f5m[:,26] = np.sin(2*np.pi*hrs/24); f5m[:,27] = np.cos(2*np.pi*hrs/24)
    if has_vol:
        vol_ma = np.zeros(n)
        for i in range(20, n): vol_ma[i] = np.mean(v[i-20:i])
        f5m[:,28] = np.where(vol_ma>0, (v/vol_ma-1)*100, 0)
        vol40 = np.zeros(n)
        for i in range(40, n): vol40[i] = np.mean(v[i-40:i])
        f5m[:,34] = np.where(vol40>0, (v/vol40-1)*100, 0)
    accel = np.zeros(n)
    if n > 3: accel[2:] = (c[2:]-c[1:-1])-(c[1:-1]-c[:-2])
    f5m[:,29] = accel*100
    rc = np.zeros(n)
    if n > 5: rc[5:] = r14[5:]-r14[:-5]
    f5m[:,30] = rc
    vs = np.zeros(n); vl = np.zeros(n)
    for i in range(10, n): vs[i] = np.std(np.diff(np.log(c[i-10:i]+1e-10)))
    for i in range(40, n): vl[i] = np.std(np.diff(np.log(c[i-40:i]+1e-10)))
    f5m[:,31] = np.where(vl>0, vs/vl, 1.0)
    uw = np.where(h > np.maximum(o, c), h-np.maximum(o, c), 0)
    f5m[:,32] = np.where((h-l)>0, uw/(h-l)*100, 0)
    lw = np.where(np.minimum(o, c) > l, np.minimum(o, c)-l, 0)
    f5m[:,33] = np.where((h-l)>0, lw/(h-l)*100, 0)
    
    # === 1H 特征 (9维) ===
    f1H = np.zeros((n, 9), dtype=np.float64)
    if bars_1H and len(bars_1H.get('c', [])) > 20:
        c1H = np.array(bars_1H['c'], dtype=np.float64)
        e1H_12 = ema(c1H, 12); e1H_26 = ema(c1H, 26)
        r1H = calc_rsi(c1H, 14)
        # 1H趋势: 当前5m价格相对1H EMA的偏离
        # 简化: 用最后一根1H EMA插值到5m
        for i in range(n):
            # 找最近的1H bar
            ts_5m = bars_5m['ts'][i]
            idx_1H = min(len(c1H)-1, max(0, int((ts_5m - bars_1H['ts'][0]) / (bars_1H['ts'][-1] - bars_1H['ts'][0] + 1) * len(c1H))))
            if idx_1H < len(c1H):
                f1H[i, 0] = (c[i] / c1H[idx_1H] - 1) * 100 if c1H[idx_1H] > 0 else 0
                f1H[i, 1] = (c[i] / e1H_12[idx_1H] - 1) * 100 if e1H_12[idx_1H] > 0 else 0
                f1H[i, 2] = (c[i] / e1H_26[idx_1H] - 1) * 100 if e1H_26[idx_1H] > 0 else 0
                f1H[i, 3] = r1H[idx_1H] if idx_1H < len(r1H) else 50
                f1H[i, 4] = (e1H_12[idx_1H] / e1H_26[idx_1H] - 1) * 100 if e1H_26[idx_1H] > 0 else 0
                if idx_1H >= 5:
                    f1H[i, 5] = (c1H[idx_1H] / c1H[idx_1H-5] - 1) * 100
                if idx_1H >= 12:
                    f1H[i, 6] = (c1H[idx_1H] / c1H[idx_1H-12] - 1) * 100
                if idx_1H >= 20:
                    std1H = np.std(c1H[max(0,idx_1H-20):idx_1H])
                    f1H[i, 7] = std1H / np.mean(c1H[max(0,idx_1H-20):idx_1H]) * 100 if np.mean(c1H[max(0,idx_1H-20):idx_1H]) > 0 else 0
                f1H[i, 8] = idx_1H / max(len(c1H), 1)  # 1H进度
    
    # === 15m 特征 (6维) ===
    f15m = np.zeros((n, 6), dtype=np.float64)
    if bars_15m and len(bars_15m.get('c', [])) > 20:
        c15 = np.array(bars_15m['c'], dtype=np.float64)
        e15_12 = ema(c15, 12); e15_26 = ema(c15, 26)
        for i in range(n):
            ts_5m = bars_5m['ts'][i]
            idx_15 = min(len(c15)-1, max(0, int((ts_5m - bars_15m['ts'][0]) / (bars_15m['ts'][-1] - bars_15m['ts'][0] + 1) * len(c15))))
            if idx_15 < len(c15):
                f15m[i, 0] = (c[i] / c15[idx_15] - 1) * 100 if c15[idx_15] > 0 else 0
                f15m[i, 1] = (e15_12[idx_15] / e15_26[idx_15] - 1) * 100 if e15_26[idx_15] > 0 else 0
                if idx_15 >= 5:
                    f15m[i, 2] = (c15[idx_15] / c15[idx_15-5] - 1) * 100
                if idx_15 >= 12:
                    f15m[i, 3] = (c15[idx_15] / c15[idx_15-12] - 1) * 100
                if idx_15 >= 20:
                    std15 = np.std(c15[max(0,idx_15-20):idx_15])
                    f15m[i, 4] = std15 / np.mean(c15[max(0,idx_15-20):idx_15]) * 100 if np.mean(c15[max(0,idx_15-20):idx_15]) > 0 else 0
                f15m[i, 5] = idx_15 / max(len(c15), 1)
    
    # === Volume 特征 (3维) ===
    fvol = np.zeros((n, 3), dtype=np.float64)
    if has_vol:
        # OBV 趋势
        obv = np.zeros(n)
        for i in range(1, n):
            if c[i] > c[i-1]:
                obv[i] = obv[i-1] + v[i]
            elif c[i] < c[i-1]:
                obv[i] = obv[i-1] - v[i]
            else:
                obv[i] = obv[i-1]
        # OBV 斜率 (10周期)
        for i in range(10, n):
            fvol[i, 0] = (obv[i] - obv[i-10]) / (abs(obv[i-10]) + 1) * 100
        # 量价背离: 价格涨但成交量降
        for i in range(5, n):
            price_dir = 1 if c[i] > c[i-5] else -1
            vol_dir = 1 if v[i] > v[i-5] else -1
            fvol[i, 1] = price_dir * vol_dir  # -1=背离, +1=同步
        # 异常放量
        vol_mean = np.zeros(n)
        for i in range(20, n): vol_mean[i] = np.mean(v[i-20:i])
        fvol[i, 2] = np.where(vol_mean>0, (v/vol_mean-1)*100, 0)
    
    # 拼接
    features = np.concatenate([f5m, f1H, f15m, fvol], axis=1)
    return np.nan_to_num(features, 0)


def make_labels_short(c, h, l, future_bars=FUTURE_BARS, fee_pct=FEE_PCT):
    """缩短horizon的标签: 4根5m = 20min"""
    n = len(c)
    if n < future_bars + 80: return None, None, None
    
    # 方向标签 (0=long, 1=short, 2=hold)
    dir_labels = np.full(n, 2, dtype=np.int32)
    # 强度标签 (预期收益%)
    strength = np.zeros(n, dtype=np.float64)
    # 风险标签 (0=低, 1=中, 2=高)
    risk = np.full(n, 1, dtype=np.int32)
    
    ap = atr_pct(h, l, c, 14)
    
    for i in range(80, n - future_bars):
        # 未来N根最高/最低
        future_high = max(h[i+1:i+future_bars+1])
        future_low = min(l[i+1:i+future_bars+1])
        
        # 到TP/SL的距离 (SL下限1.5%, TP下限2%)
        sl_pct = max(ap[i] * 6, 1.5)  # 对齐Go SlAtrMult=6, SlFloor=3
        tp_pct = max(ap[i] * 8, 2.0)  # 对齐Go TpAtrMult=8
        
        # 做多: 看未来最高价能否到TP
        long_tp_dist = (future_high / c[i] - 1) * 100
        long_sl_dist = (1 - future_low / c[i]) * 100
        
        # 做空: 看未来最低价能否到TP
        short_tp_dist = (1 - future_low / c[i]) * 100
        short_sl_dist = (future_high / c[i] - 1) * 100
        
        # 方向: 哪个方向先到TP (扣费后仍盈利)
        long_pnl = long_tp_dist - fee_pct if long_tp_dist >= tp_pct else -sl_pct - fee_pct
        short_pnl = short_tp_dist - fee_pct if short_tp_dist >= tp_pct else -sl_pct - fee_pct
        
        if long_pnl > 0 and long_pnl > short_pnl:
            dir_labels[i] = 0  # long
            strength[i] = long_tp_dist
        elif short_pnl > 0:
            dir_labels[i] = 1  # short
            strength[i] = short_tp_dist
        else:
            dir_labels[i] = 2  # hold
            strength[i] = 0
        
        # 风险: ATR百分位
        if ap[i] > np.percentile(ap[max(0,i-100):i+1], 75):
            risk[i] = 2
        elif ap[i] < np.percentile(ap[max(0,i-100):i+1], 25):
            risk[i] = 0
    
    return dir_labels, strength, risk


def main():
    print("=" * 60)
    print("多标签生成器 v3.0 — 53维特征 + 缩短horizon")
    print(f"  FUTURE_BARS={FUTURE_BARS} ({FUTURE_BARS*5}min), FEE_PCT={FEE_PCT}")
    print("=" * 60)
    
    # 加载缓存
    print("\n[1/4] 加载缓存...")
    d5 = json.load(open(CACHE_5M, encoding='utf-8'))
    d1H = json.load(open(CACHE_1H, encoding='utf-8'))
    d15 = json.load(open(CACHE_15M, encoding='utf-8'))
    
    syms_5m = set(d5['candles'].keys())
    syms_1H = set(d1H['candles'].keys())
    syms_15 = set(d15['candles'].keys())
    common = sorted(syms_5m & syms_1H & syms_15)
    print(f"  5m: {len(syms_5m)}, 1H: {len(syms_1H)}, 15m: {len(syms_15)}, common: {len(common)}")
    
    # 处理每个币
    print("\n[2/4] 计算特征 + 标签...")
    results = {}
    sym_idx = 0
    
    for sym in common:
        bars_5m = d5['candles'][sym]
        bars_1H = d1H['candles'].get(sym, [])
        bars_15m = d15['candles'].get(sym, [])
        
        if len(bars_5m) < 80 or len(bars_1H) < 20 or len(bars_15m) < 20:
            continue
        
        features = compute_features_53(bars_5m, bars_1H, bars_15m)
        if features is None: continue
        
        c = np.array([x['c'] for x in bars_5m])
        h = np.array([x['h'] for x in bars_5m])
        l = np.array([x['l'] for x in bars_5m])
        ts = np.array([x['ts'] for x in bars_5m])
        v = np.array([x.get('vol', 0) for x in bars_5m])
        
        dir_labels, strength, risk = make_labels_short(c, h, l)
        if dir_labels is None: continue
        
        results[sym] = {
            'features': features,
            'direction': dir_labels,
            'strength': strength,
            'risk': risk,
            'closes': c,
            'highs': h,
            'lows': l,
            'volumes': v,
            'timestamps': ts,
        }
        
        sym_idx += 1
        if sym_idx % 50 == 0:
            print(f"  [{sym_idx}/{len(common)}] {sym}: {len(bars_5m)} 5m bars, features={features.shape}")
    
    print(f"\n  有效币: {len(results)}")
    
    # 保存
    print("\n[3/4] 保存...")
    out_path = os.path.join(OUT, 'multi_labels_v8.pkl')
    
    # 转换为numpy arrays节省空间
    save_data = {}
    for sym, d in results.items():
        save_data[sym] = {
            'f': d['features'].astype(np.float32),
            'd': d['direction'],
            's': d['strength'].astype(np.float32),
            'r': d['risk'],
            'c': d['closes'].astype(np.float32),
            'h': d['highs'].astype(np.float32),
            'l': d['lows'].astype(np.float32),
            'v': d['volumes'].astype(np.float32),
            'ts': d['timestamps'],
        }
    
    with open(out_path, 'wb') as f:
        import pickle
        pickle.dump(save_data, f)
    
    import os
    size_mb = os.path.getsize(out_path) / 1024 / 1024
    print(f"  保存: {out_path} ({size_mb:.1f}MB)")
    
    # 统计标签分布
    print("\n[4/4] 标签统计...")
    all_dir = []
    for d in save_data.values():
        all_dir.extend(d['d'][80:].tolist())
    all_dir = np.array(all_dir)
    n = len(all_dir)
    print(f"  总样本: {n}")
    print(f"  LONG: {np.sum(all_dir==0)} ({np.sum(all_dir==0)/n*100:.1f}%)")
    print(f"  SHORT: {np.sum(all_dir==1)} ({np.sum(all_dir==1)/n*100:.1f}%)")
    print(f"  HOLD: {np.sum(all_dir==2)} ({np.sum(all_dir==2)/n*100:.1f}%)")
    
    print("\n完成!")


if __name__ == '__main__':
    main()
