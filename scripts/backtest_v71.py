#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v7 回测器 — 对齐Go引擎参数
"""
import json, os, pickle
import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_PATH = os.path.join(HERE, 'ml_v71_results', 'models_v71.pkl')
OUT = os.path.join(HERE, 'ml_v71_results')

# Go引擎参数
SL_ATR_MULT = 6.0       # 做空SL = ATR * 6
SL_ATR_MULT_LONG = 12.0 # 做多SL = ATR * 12
TP_ATR_MULT = 8.0       # TP = ATR * 8
SL_FLOOR = 1.5          # SL最低1.5%
TP_FLOOR = 2.0          # TP最低2.0%
MAX_HOLD = 180          # 最大持仓180分钟
FEE_PCT = 0.08          # taker fee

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
    
    # 简化：只用几个关键特征，完整35维太慢
    f = np.zeros((n, 35), dtype=np.float64)
    f[:,0] = np.where(e20>0, (cl-e20)/e20*100, 0)
    f[:,1] = np.where(e50>0, (cl-e50)/e50*100, 0)
    f[:,2] = np.where(e80>0, (cl-e80)/e80*100, 0)
    
    # RSI
    d = np.diff(cl); g, lo = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:14]), np.mean(lo[:14])
    r = np.full(n, 50.0)
    for i in range(14, n):
        ag = (ag*13 + g[i-1])/14
        al = (al*13 + lo[i-1])/14
        r[i] = 100 - 100/(1+ag/al) if al > 0 else 100
    f[:,5] = r
    
    # ATR
    ap = atr_pct(h, l, cl, 14)
    f[:,6] = ap
    
    # MACD
    dif = e12 - e26; dea = ema(dif, 9); hist = 2*(dif - dea)
    f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    
    return np.nan_to_num(f, 0)

def backtest_candles(cl, h, l, timestamps, probs, start_idx, end_idx, offset=0):
    """回测单个币的指定区间，probs是val区间的概率，offset是val区间在原始数据中的起始位置"""
    trades = []
    
    for i in range(start_idx, end_idx):
        actual_idx = offset + i
        
        if actual_idx >= len(cl) - 1:
            break
        
        long_prob = probs[i][0]
        short_prob = probs[i][1]
        hold_prob = probs[i][2]
        
        # 阈值
        if hold_prob > 0.5:
            continue
        
        if long_prob > 0.45 and long_prob > short_prob and long_prob > hold_prob:
            direction = 'buy'
        elif short_prob > 0.48 and short_prob > long_prob and short_prob > hold_prob:
            direction = 'sell'
        else:
            continue
        
        entry = cl[actual_idx]
        
        # SL/TP计算
        atr_val = (max(h[max(0,actual_idx-14):actual_idx+1]) - min(l[max(0,actual_idx-14):actual_idx+1])) / entry * 100 if entry > 0 else 1.0
        
        if direction == 'buy':
            sl_pct = max(atr_val * SL_ATR_MULT_LONG, SL_FLOOR)
            tp_pct = max(atr_val * TP_ATR_MULT, TP_FLOOR)
            sl = entry * (1 - sl_pct / 100)
            tp = entry * (1 + tp_pct / 100)
        else:
            sl_pct = max(atr_val * SL_ATR_MULT, SL_FLOOR)
            tp_pct = max(atr_val * TP_ATR_MULT, TP_FLOOR)
            sl = entry * (1 + sl_pct / 100)
            tp = entry * (1 - tp_pct / 100)
        
        # 找出场
        exit_price = None
        exit_reason = None
        
        for j in range(actual_idx + 1, min(actual_idx + MAX_HOLD, len(cl))):
            if direction == 'buy':
                if l[j] <= sl:
                    exit_price = sl
                    exit_reason = 'SL'
                    break
                if h[j] >= tp:
                    exit_price = tp
                    exit_reason = 'TP'
                    break
            else:
                if h[j] >= sl:
                    exit_price = sl
                    exit_reason = 'SL'
                    break
                if l[j] <= tp:
                    exit_price = tp
                    exit_reason = 'TP'
                    break
        
        if exit_price is None:
            exit_price = cl[min(actual_idx + MAX_HOLD, len(cl)-1)]
            exit_reason = 'TIMEOUT'
        
        pnl_pct = (exit_price / entry - 1) * 100 - FEE_PCT
        if direction == 'sell':
            pnl_pct = -pnl_pct
        
        trades.append({
            'direction': direction,
            'entry': entry,
            'exit': exit_price,
            'pnl_pct': pnl_pct,
            'reason': exit_reason,
        })
    
    return trades

def main():
    print("=" * 60)
    print("v7 回测")
    print("=" * 60)
    
    # 加载模型
    data = pickle.load(open(MODEL_PATH, 'rb'))
    model = data['model_3cls']
    
    # 加载缓存
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    
    # 时间分割
    g_start = min(candles[sym]['ts'][0] for sym in candles if len(candles[sym]['ts']) > 100)
    train_end = g_start + 30 * 86400000
    val_end = train_end + 5 * 86400000
    
    print(f"回测区间: 30d train + 5d val")
    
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
        
        # 计算特征
        features = compute_features(c)
        if features is None: continue
        
        # 只回测验证集
        mask_val = (ts >= train_end) & (ts < val_end)
        val_indices = np.where(mask_val)[0]
        
        if len(val_indices) < 50:
            continue
        
        # 推理
        val_features = features[mask_val]
        probs = model.predict_proba(val_features)
        
        # 回测
        trades = backtest_candles(cl, h, l, ts, probs, 0, len(val_indices), offset=val_indices[0])
        
        if len(trades) >= 3:
            pnls = [t['pnl_pct'] for t in trades]
            wins = [p for p in pnls if p > 0]
            losses = [p for p in pnls if p < 0]
            
            pf = abs(sum(wins) / sum(losses)) if losses and sum(losses) != 0 else 9.9
            wr = len(wins) / len(pnls) * 100 if pnls else 0
            
            coin_stats[sym] = {
                'trades': len(trades),
                'pf': pf,
                'wr': wr,
                'avg_pnl': np.mean(pnls),
                'longs': sum(1 for t in trades if t['direction'] == 'buy'),
                'shorts': sum(1 for t in trades if t['direction'] == 'sell'),
            }
            all_trades.extend(trades)
        
        if idx % 50 == 0:
            print(f"  [{idx}/{len(candles)}] {len(coin_stats)} coins done")
    
    # 汇总
    print(f"\n=== 结果 ===")
    print(f"回测币数: {len(coin_stats)}")
    print(f"总交易: {len(all_trades)}")
    
    if all_trades:
        pnls = [t['pnl_pct'] for t in all_trades]
        wins = [p for p in pnls if p > 0]
        losses = [p for p in pnls if p < 0]
        
        total_pnl = sum(pnls)
        pf = abs(sum(wins) / sum(losses)) if losses and sum(losses) != 0 else 9.9
        wr = len(wins) / len(pnls) * 100
        
        print(f"总PnL: {total_pnl:.2f}%")
        print(f"PF: {pf:.3f}")
        print(f"WR: {wr:.1f}%")
        print(f"均PnL: {np.mean(pnls):.3f}%")
    
    # PF >= 1.4 币
    pf14 = [s for s, v in coin_stats.items() if v['pf'] >= 1.4 and v['trades'] >= 3]
    pf10 = [s for s, v in coin_stats.items() if v['pf'] >= 1.0 and v['trades'] >= 3]
    
    print(f"\nPF >= 1.4: {len(pf14)} 币")
    print(f"PF >= 1.0: {len(pf10)} 币")
    
    # 保存
    with open(os.path.join(OUT, 'backtest_v71.pkl'), 'wb') as f:
        pickle.dump(coin_stats, f)
    
    print("\n完成!")

if __name__ == '__main__':
    main()
