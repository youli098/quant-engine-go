#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v8 回测 — 对齐Go引擎实际参数
SL=ATR*8, TP=SL*1.5, SL_FLOOR=1.5, TP_FLOOR=2.0, MAX_HOLD=180, FEE=0.08
"""
import json, os, pickle
import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_PATH = os.path.join(HERE, 'ml_v8_results', 'models_v8.pkl')
OUT = os.path.join(HERE, 'ml_v8_results')

# Go引擎实际参数
SL_ATR_MULT = 8.0
TP_ATR_MULT = 1.5
SL_FLOOR = 1.5
TP_FLOOR = 2.0
MAX_HOLD = 180
FEE_PCT = 0.08

def ema(s, p):
    n = len(s)
    if n < p: return np.zeros(n)
    k = 2.0 / (p + 1)
    out = np.zeros(n)
    out[p-1] = np.mean(s[:p])
    for i in range(p, n):
        out[i] = s[i] * k + out[i-1] * (1 - k)
    return out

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

def compute_features(c):
    n = len(c['ts'])
    if n < 80: return None
    cl = np.array(c['c'], dtype=np.float64)
    o = np.array(c['o'], dtype=np.float64)
    h = np.array(c['h'], dtype=np.float64)
    l = np.array(c['l'], dtype=np.float64)
    e12 = ema(cl, 12); e20 = ema(cl, 20); e26 = ema(cl, 26); e50 = ema(cl, 50); e80 = ema(cl, 80)
    d = np.diff(cl); g, lo = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:14]), np.mean(lo[:14])
    r = np.full(n, 50.0)
    for i in range(14, n):
        ag = (ag*13 + g[i-1])/14; al = (al*13 + lo[i-1])/14
        r[i] = 100 - 100/(1+ag/al) if al > 0 else 100
    ap = atr_pct(h, l, cl, 14)
    dif = e12 - e26; dea = ema(dif, 9); hist = 2*(dif - dea)
    bm = np.zeros(n); bs = np.zeros(n)
    for i in range(20, n):
        bm[i] = np.mean(cl[i-20:i]); bs[i] = np.std(cl[i-20:i])
    bu = bm + 2*bs; bl = bm - 2*bs
    f = np.zeros((n, 35), dtype=np.float64)
    f[:,0] = np.where(e20>0, (cl-e20)/e20*100, 0)
    f[:,1] = np.where(e50>0, (cl-e50)/e50*100, 0)
    f[:,2] = np.where(e80>0, (cl-e80)/e80*100, 0)
    f[:,5] = r; f[:,6] = ap; f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    f[:,10] = np.where(bm>0, (bu-bl)/bm*100, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,12+pi] = ret
    return np.nan_to_num(f, 0)

def backtest_coin(cl, h, l, probs, start_idx, end_idx):
    """回测单个币"""
    trades = []
    for i in range(start_idx, min(end_idx, len(cl) - 1)):
        lp = probs[i - start_idx][0] if i - start_idx < len(probs) else 0
        sp = probs[i - start_idx][1] if i - start_idx < len(probs) else 0
        hp = probs[i - start_idx][2] if i - start_idx < len(probs) else 1
        
        # Meta-Labeling: 只取高置信度
        if hp > 0.5:
            continue
        if lp > 0.4 and lp > sp and lp > hp:
            direction = 'buy'
        elif sp > 0.4 and sp > lp and sp > hp:
            direction = 'sell'
        else:
            continue
        
        entry = cl[i]
        atr_val = ap[i] if i < len(ap) else 1.0
        
        # SL/TP (对齐Go)
        sl_pct = max(atr_val * SL_ATR_MULT, SL_FLOOR)
        tp_pct = max(sl_pct * TP_ATR_MULT, TP_FLOOR)
        
        if direction == 'buy':
            sl = entry * (1 - sl_pct / 100)
            tp = entry * (1 + tp_pct / 100)
        else:
            sl = entry * (1 + sl_pct / 100)
            tp = entry * (1 - tp_pct / 100)
        
        exit_price = None
        for j in range(i + 1, min(i + MAX_HOLD + 1, len(cl))):
            if direction == 'buy':
                if l[j] <= sl: exit_price = sl; break
                if h[j] >= tp: exit_price = tp; break
            else:
                if h[j] >= sl: exit_price = sl; break
                if l[j] <= tp: exit_price = tp; break
        
        if exit_price is None:
            j = min(i + MAX_HOLD, len(cl) - 1)
            exit_price = cl[j]
        
        if direction == 'buy':
            pnl_pct = (exit_price / entry - 1) * 100 - FEE_PCT
        else:
            pnl_pct = (1 - exit_price / entry) * 100 - FEE_PCT
        
        trades.append({'direction': direction, 'pnl_pct': pnl_pct})
    
    return trades

def main():
    print("=" * 60)
    print("v8 回测 — Triple Barrier + Meta-Labeling")
    print("=" * 60)
    
    # 加载模型
    data = pickle.load(open(MODEL_PATH, 'rb'))
    model = data['model_3cls']
    
    # 加载缓存
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    
    # 时间分割
    g_start = min(candles[sym]['ts'][0] for sym in candles if len(candles[sym]['ts']) > 100)
    train_end = g_start + 60 * 86400000
    val_end = train_end + 5 * 86400000
    
    print(f"回测区间: 5天验证集")
    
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
        
        global ap
        ap = atr_pct(h, l, cl, 14)
        
        features = compute_features(c)
        if features is None: continue
        
        mask_val = (ts >= train_end) & (ts < val_end)
        val_indices = np.where(mask_val)[0]
        if len(val_indices) < 50: continue
        
        val_features = features[mask_val]
        probs = model.predict_proba(val_features)
        
        trades = backtest_coin(cl, h, l, probs, val_indices[0], val_indices[-1] + 1)
        
        if len(trades) >= 3:
            pnls = [t['pnl_pct'] for t in trades]
            wins = [p for p in pnls if p > 0]
            losses = [p for p in pnls if p < 0]
            pf = abs(sum(wins) / sum(losses)) if losses and sum(losses) != 0 else 9.9
            
            coin_stats[sym] = {
                'trades': len(trades),
                'pf': pf,
                'wr': len(wins) / len(pnls) * 100,
                'longs': sum(1 for t in trades if t['direction'] == 'buy'),
                'shorts': sum(1 for t in trades if t['direction'] == 'sell'),
            }
            all_trades.extend(trades)
        
        if idx % 50 == 0:
            print(f"  [{idx}/{len(candles)}] {len(coin_stats)} coins done")
    
    print(f"\n=== 结果 ===")
    print(f"回测币数: {len(coin_stats)}")
    print(f"总交易: {len(all_trades)}")
    
    if all_trades:
        pnls = [t['pnl_pct'] for t in all_trades]
        wins = [p for p in pnls if p > 0]
        losses = [p for p in pnls if p < 0]
        pf = abs(sum(wins) / sum(losses)) if losses and sum(losses) != 0 else 9.9
        
        print(f"PF: {pf:.3f}")
        print(f"WR: {len(wins)/len(pnls)*100:.1f}%")
        print(f"均PnL: {np.mean(pnls):.3f}%")
        
        longs = [t for t in all_trades if t['direction'] == 'buy']
        shorts = [t for t in all_trades if t['direction'] == 'sell']
        print(f"\n做多: {len(longs)} 笔, 均PnL={np.mean([t['pnl_pct'] for t in longs]):.3f}%" if longs else "做多: 0")
        print(f"做空: {len(shorts)} 笔, 均PnL={np.mean([t['pnl_pct'] for t in shorts]):.3f}%" if shorts else "做空: 0")
    
    pf14 = [s for s, v in coin_stats.items() if v['pf'] >= 1.4 and v['trades'] >= 3]
    pf10 = [s for s, v in coin_stats.items() if v['pf'] >= 1.0 and v['trades'] >= 3]
    print(f"\nPF >= 1.4: {len(pf14)} 币")
    print(f"PF >= 1.0: {len(pf10)} 币")
    
    with open(os.path.join(OUT, 'backtest_v8.pkl'), 'wb') as f:
        pickle.dump(coin_stats, f)
    
    print("\n完成!")

if __name__ == '__main__':
    main()
