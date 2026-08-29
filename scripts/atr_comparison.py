#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
ATR smoothing + 特征维度 对比回测 (向量化版，快10x+)
对比:
  A. Wilder's ATR + 35维 (Python训练端对齐)
  B. EMA ATR + 35维 (Go实盘端当前)
  C. Wilder's ATR + 38维 (如果v38模型存在)
"""
import json, os, sys, time
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
MODEL_TXT = os.path.join(HERE, 'ml_v6_results', 'model_v6.txt')
MODEL_JSON = os.path.join(HERE, 'ml_v6_results', 'model_v6.json')
MODEL_TXT_38 = os.path.join(HERE, 'ml_v38_results', 'model_v38.txt')
MODEL_JSON_38 = os.path.join(HERE, 'ml_v38_results', 'model_v38.json')
CACHE_5M = os.path.join(HERE, '.cache_5m_60d.json')
THRESH_PATH = os.path.join(HERE, 'ml_v6_results', 'thresholds_go.json')

FEE_PCT = 0.04
MAX_HOLD = 120
SL_FLOOR = 1.5
TP_MULT = 1.5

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
    ag, al = np.mean(g[:p]), np.mean(l[:p])
    r = np.full(n, 50.0)
    for i in range(p, n):
        ag = (ag*(p-1)+g[i-1])/p; al = (al*(p-1)+l[i-1])/p
        r[i] = 100-100/(1+ag/al) if al > 0 else 100
    return r

def atr_wilder(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n)
    a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n):
        a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c > 0, a/c*100, 0)

def atr_ema(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n)
    a[p] = np.mean(tr[1:p+1])
    k = 2.0 / (p + 1)
    for i in range(p+1, n):
        a[i] = tr[i]*k + a[i-1]*(1-k)
    return np.where(c > 0, a/c*100, 0)

def extract_features_vec(c, atr_func, n_feat=35):
    """向量化特征提取"""
    n = len(c['ts'])
    if n < 80: return None
    cl = np.array(c['c'], dtype=np.float64)
    o = np.array(c['o'], dtype=np.float64)
    h = np.array(c['h'], dtype=np.float64)
    l = np.array(c['l'], dtype=np.float64)
    v = np.array(c['v'], dtype=np.float64)
    
    e12 = ema(cl, 12); e20 = ema(cl, 20); e26 = ema(cl, 26); e50 = ema(cl, 50); e80 = ema(cl, 80)
    r14 = calc_rsi(cl, 14); ap = atr_func(h, l, cl, 14)
    dif = e12 - e26; dea = ema(dif, 9); hist = 2*(dif - dea)
    
    # Bollinger (vectorized)
    bm = np.array([np.mean(cl[max(0,i-20):i]) for i in range(n)])
    bs = np.array([np.std(cl[max(0,i-20):i]) for i in range(n)])
    bu = bm + 2*bs; bl = bm - 2*bs
    
    f = np.zeros((n, n_feat), dtype=np.float64)
    f[:,0] = np.where(e20>0, (cl-e20)/e20*100, 0)
    f[:,1] = np.where(e50>0, (cl-e50)/e50*100, 0)
    f[:,2] = np.where(e80>0, (cl-e80)/e80*100, 0)
    f[:,3] = np.where(e50>0, (e20-e50)/e50*100, 0)
    f[:,4] = np.where(e80>0, (e50-e80)/e80*100, 0)
    f[:,5] = r14; f[:,6] = ap; f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    f[:,10] = np.where(bm>0, (bu-bl)/bm*100, 0)
    f[:,11] = np.where((bu-bl)>0, (cl-bl)/(bu-bl)*100-50, 0)
    
    # Historical returns (vectorized)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,12+pi] = ret
    
    f[:,18] = np.where(cl>0, (h-l)/cl*100, 0)
    f[:,19] = np.where(h>l, (cl-o)/(h-l)*100, 0)
    
    for pi, p in enumerate([5, 10, 20]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,20+pi] = ret
    
    # Volatility (vectorized)
    for pi, vp in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(vp, n):
            rets = np.zeros(vp-1)
            for k in range(vp-1):
                if cl[i-vp+k] > 0:
                    rets[k] = (cl[i-vp+k+1]-cl[i-vp+k])/cl[i-vp+k]
            vol[i] = np.std(rets) * 100
        f[:,23+pi] = vol
    
    # Time encoding
    hours = np.array([((ts/1000/3600) % 24) for ts in c['ts']])
    f[:,26] = np.sin(2*np.pi*hours/24)
    f[:,27] = np.cos(2*np.pi*hours/24)
    
    # Volume change
    for i in range(20, n):
        vol_mean = np.mean(v[i-20:i])
        if vol_mean > 0:
            f[i,28] = (v[i]/vol_mean - 1) * 100
    
    # Price acceleration
    for i in range(2, n):
        f[i,29] = ((cl[i]-cl[i-1]) - (cl[i-1]-cl[i-2])) * 100
    
    # RSI change
    for i in range(5, n):
        f[i,30] = r14[i] - r14[i-5]
    
    # Vol ratio
    for i in range(40, n):
        short_rets = np.zeros(9)
        for k in range(9):
            if cl[i-10+k] > 0:
                short_rets[k] = (cl[i-10+k+1]-cl[i-10+k])/cl[i-10+k]
        long_rets = np.zeros(39)
        for k in range(39):
            if cl[i-40+k] > 0:
                long_rets[k] = (cl[i-40+k+1]-cl[i-40+k])/cl[i-40+k]
        sS = np.std(short_rets); lS = np.std(long_rets)
        f[i,31] = sS/lS if lS > 0 else 1.0
    
    # Shadow ratios
    for i in range(n):
        upper = max(0, h[i] - max(cl[i], o[i]))
        lower = max(0, min(cl[i], o[i]) - l[i])
        if h[i] > l[i]:
            f[i,32] = upper/(h[i]-l[i])*100
            f[i,33] = lower/(h[i]-l[i])*100
    
    # Volume mean
    for i in range(40, n):
        vol40 = np.mean(v[i-40:i])
        if vol40 > 0:
            f[i,34] = (v[i]/vol40 - 1) * 100
    
    # 38维: funding + funding_change + OBI (模拟为0)
    if n_feat >= 38:
        # f[35] = funding_rate (0 for backtest)
        # f[36] = funding_change (0)
        # f[37] = OBI (0)
        pass
    
    return f

def backtest(coins_data, model, atr_func, n_feat=35, thresh_long=0.5, thresh_short=0.5, thresh_hold=0.9):
    """回测"""
    pnl_total = 0.0
    trades = 0
    wins = 0
    losses = 0
    positions = {}
    
    all_syms = list(coins_data.keys())
    if not all_syms:
        return 0, 0, 0, 0
    
    ref_c = coins_data[all_syms[0]]
    n = len(ref_c['ts'])
    
    # 预计算所有币的特征
    print(f"  预计算特征 ({n_feat}维, {atr_func.__name__})...")
    t0 = time.time()
    all_features = {}
    for sym in all_syms:
        c = coins_data[sym]
        feats = extract_features_vec(c, atr_func, n_feat)
        if feats is not None:
            all_features[sym] = feats
    print(f"  有效特征币: {len(all_features)}, 耗时: {time.time()-t0:.1f}s")
    
    for i in range(80, n):
        if i % 2000 == 0:
            print(f"  进度: {i}/{n} ({i/n*100:.0f}%)")
        
        # 检查持仓
        to_close = []
        for sym, pos in positions.items():
            if sym not in all_features: continue
            c = coins_data[sym]
            if i >= len(c['c']): continue
            c_price = c['c'][i]
            h_price = c['h'][i]
            l_price = c['l'][i]
            
            if pos['dir'] == 'long':
                if l_price <= pos['sl']:
                    pnl = (pos['sl'] - pos['entry']) / pos['entry'] * 100 - FEE_PCT
                    to_close.append((sym, pnl))
                elif h_price >= pos['tp']:
                    pnl = (pos['tp'] - pos['entry']) / pos['entry'] * 100 - FEE_PCT
                    to_close.append((sym, pnl))
            else:
                if h_price >= pos['sl']:
                    pnl = (pos['entry'] - pos['sl']) / pos['entry'] * 100 - FEE_PCT
                    to_close.append((sym, pnl))
                elif l_price <= pos['tp']:
                    pnl = (pos['entry'] - pos['tp']) / pos['entry'] * 100 - FEE_PCT
                    to_close.append((sym, pnl))
            
            if pos['bars'] >= MAX_HOLD:
                if pos['dir'] == 'long':
                    pnl = (c_price - pos['entry']) / pos['entry'] * 100 - FEE_PCT
                else:
                    pnl = (pos['entry'] - c_price) / pos['entry'] * 100 - FEE_PCT
                to_close.append((sym, pnl))
        
        for sym, pnl in to_close:
            if sym in positions:
                pnl_total += pnl
                trades += 1
                if pnl > 0: wins += 1
                else: losses += 1
                del positions[sym]
        
        # 开新仓
        if len(positions) >= 5:
            for sym in positions:
                positions[sym]['bars'] += 1
            continue
        
        for sym in all_syms:
            if sym in positions: continue
            if sym not in all_features: continue
            c = coins_data[sym]
            if i >= len(c['c']): continue
            
            feats = all_features[sym]
            if len(feats) <= i: continue
            
            feat = feats[i]
            atr_pct = feat[6]
            if atr_pct <= 0: continue
            
            # LightGBM预测
            probs = model.predict(feat.reshape(1, -1))[0]
            long_prob, short_prob, hold_prob = probs[0], probs[1], probs[2]
            
            if hold_prob > thresh_hold: continue
            
            # SL/TP
            sl_mult = 8.0
            conf = max(long_prob, short_prob)
            if conf > 0.7: sl_mult = 12.0
            elif conf > 0.55: sl_mult = 10.0
            elif conf > 0.4: sl_mult = 8.0
            else: sl_mult = 6.0
            
            sl = atr_pct * sl_mult
            if sl < SL_FLOOR: sl = SL_FLOOR
            if sl > 12.0: sl = 12.0
            tp = sl * TP_MULT
            if tp < 2.0: tp = 2.0
            if tp > 12.0: tp = 12.0
            
            c_price = c['c'][i]
            
            if long_prob > thresh_long and long_prob > short_prob and long_prob > hold_prob:
                positions[sym] = {
                    'dir': 'long', 'entry': c_price,
                    'sl': c_price * (1 - sl/100), 'tp': c_price * (1 + tp/100),
                    'bars': 0
                }
                break
            elif short_prob > thresh_short and short_prob > long_prob and short_prob > hold_prob:
                positions[sym] = {
                    'dir': 'short', 'entry': c_price,
                    'sl': c_price * (1 + sl/100), 'tp': c_price * (1 - tp/100),
                    'bars': 0
                }
                break
        
        for sym in positions:
            positions[sym]['bars'] += 1
    
    return pnl_total, trades, wins, losses

def main():
    print("加载v6模型...")
    model = lgb.Booster(model_file=MODEL_TXT)
    print(f"  模型加载完成")
    
    # 检查v38模型
    has_v38 = os.path.exists(MODEL_TXT_38)
    model_38 = None
    if has_v38:
        print("加载v38模型...")
        model_38 = lgb.Booster(model_file=MODEL_TXT_38)
        print(f"  v38模型加载完成")
    
    print("加载数据...")
    with open(CACHE_5M) as f:
        cache_raw = json.load(f)
    
    cache = cache_raw.get('candles', cache_raw)
    coins = list(cache.keys())
    # 限制100币加速
    coins = coins[:100]
    print(f"  共{len(coins)}个币 (限制100)")
    
    # 只取最近15天
    max_ts = max(max(c['ts']) for c in cache.values() if c.get('ts'))
    cutoff = max_ts - 15*24*3600*1000
    
    coins_data = {}
    for sym, c in cache.items():
        if not c.get('ts'): continue
        ts_arr = np.array(c['ts'])
        mask = ts_arr >= cutoff
        if mask.sum() < 80: continue
        idx = np.where(mask)[0]
        coins_data[sym] = {
            'ts': [c['ts'][i] for i in idx],
            'c': [c['c'][i] for i in idx],
            'o': [c['o'][i] for i in idx],
            'h': [c['h'][i] for i in idx],
            'l': [c['l'][i] for i in idx],
            'v': [c['v'][i] for i in idx] if 'v' in c else [0]*len(c['ts']),
        }
    
    print(f"  有效币: {len(coins_data)}")
    
    # 加载阈值
    thresh_long, thresh_short, thresh_hold = 0.5, 0.5, 0.9
    if os.path.exists(THRESH_PATH):
        with open(THRESH_PATH) as f:
            t = json.load(f)
        g = t.get('global', {})
        thresh_long = g.get('long', 0.5)
        thresh_short = g.get('short', 0.5)
        thresh_hold = g.get('hold', 0.9)
    print(f"  阈值: long={thresh_long}, short={thresh_short}, hold={thresh_hold}")
    
    results = {}
    
    print("\n=== A. Wilder's ATR + 35维 (Python训练端) ===")
    pnl1, t1, w1, l1 = backtest(coins_data, model, atr_wilder, 35, thresh_long, thresh_short, thresh_hold)
    wr1 = w1/t1*100 if t1 > 0 else 0
    print(f"  PnL: {pnl1:.2f}% | 交易: {t1} | 胜率: {wr1:.1f}% ({w1}/{t1})")
    results['wilder_35'] = (pnl1, t1, wr1)
    
    print("\n=== B. EMA ATR + 35维 (Go实盘端当前) ===")
    pnl2, t2, w2, l2 = backtest(coins_data, model, atr_ema, 35, thresh_long, thresh_short, thresh_hold)
    wr2 = w2/t2*100 if t2 > 0 else 0
    print(f"  PnL: {pnl2:.2f}% | 交易: {t2} | 胜率: {wr2:.1f}% ({w2}/{t2})")
    results['ema_35'] = (pnl2, t2, wr2)
    
    if model_38:
        print("\n=== C. Wilder's ATR + 38维 (v38模型) ===")
        pnl3, t3, w3, l3 = backtest(coins_data, model_38, atr_wilder, 38, thresh_long, thresh_short, thresh_hold)
        wr3 = w3/t3*100 if t3 > 0 else 0
        print(f"  PnL: {pnl3:.2f}% | 交易: {t3} | 胜率: {wr3:.1f}% ({w3}/{t3})")
        results['wilder_38'] = (pnl3, t3, wr3)
    
    print(f"\n{'='*50}")
    print(f"=== 最终对比 ===")
    print(f"{'='*50}")
    for k, (p, t, wr) in results.items():
        print(f"  {k:15s}: PnL={p:8.2f}%, 胜率={wr:5.1f}%, 交易={t}")
    
    # 推荐
    best = max(results.items(), key=lambda x: x[1][0])
    print(f"\n  最优: {best[0]} (PnL={best[1][0]:.2f}%)")

if __name__ == '__main__':
    main()
