#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v7 回测器 — 对齐Go引擎实际参数
SL = ATR * slMult (6-12, 默认8)
TP = SL * 1.5
SL floor = 1.5%, TP floor = 2.0%
Max hold = 180 bars (5m)
Fee = 0.08% round-trip
"""
import json, os, pickle
import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_PATH = os.path.join(HERE, 'ml_v72_results', 'models_v72.pkl')
OUT = os.path.join(HERE, 'ml_v72_results')

# Go引擎实际参数
SL_ATR_MULT = 8.0       # 平均SL倍数
TP_ATR_MULT = 1.5       # TP = SL * 1.5
SL_FLOOR = 1.5
TP_FLOOR = 2.0
MAX_HOLD = 180          # 180根5m = 180分钟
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
    
    # RSI
    d = np.diff(cl); g, lo = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:14]), np.mean(lo[:14])
    r = np.full(n, 50.0)
    for i in range(14, n):
        ag = (ag*13 + g[i-1])/14
        al = (al*13 + lo[i-1])/14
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
    f[:,3] = np.where(e50>0, (e20-e50)/e50*100, 0)
    f[:,4] = np.where(e80>0, (e50-e80)/e80*100, 0)
    f[:,5] = r; f[:,6] = ap; f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    f[:,10] = np.where(bm>0, (bu-bl)/bm*100, 0)
    f[:,11] = np.where((bu-bl)>0, (cl-bl)/(bu-bl)*100-50, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,12+pi] = ret
    f[:,18] = np.where(cl>0, (h-l)/cl*100, 0)
    f[:,19] = np.where((h-l)>0, (cl-o)/(h-l)*100, 0)
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,20+pi] = mom
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n):
            rets = np.diff(np.log(cl[i-p:i]+1e-10))
            vol[i] = np.std(rets)*100 if len(rets) > 0 else 0
        f[:,23+pi] = vol
    hrs = np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26] = np.sin(2*np.pi*hrs/24); f[:,27] = np.cos(2*np.pi*hrs/24)
    f[:,28] = 0; f[:,34] = 0
    accel = np.zeros(n)
    if n > 3: accel[2:] = (cl[2:]-cl[1:-1])-(cl[1:-1]-cl[:-2])
    f[:,29] = accel*100
    rc = np.zeros(n)
    if n > 5: rc[5:] = r[5:]-r[:-5]
    f[:,30] = rc
    vs = np.zeros(n); vl = np.zeros(n)
    for i in range(10, n): vs[i] = np.std(np.diff(np.log(cl[i-10:i]+1e-10)))
    for i in range(40, n): vl[i] = np.std(np.diff(np.log(cl[i-40:i]+1e-10)))
    f[:,31] = np.where(vl>0, vs/vl, 1.0)
    uw = np.where(h > np.maximum(o, cl), h-np.maximum(o, cl), 0)
    f[:,32] = np.where((h-l)>0, uw/(h-l)*100, 0)
    lw = np.where(np.minimum(o, cl) > l, np.minimum(o, cl)-l, 0)
    f[:,33] = np.where((h-l)>0, lw/(h-l)*100, 0)
    
    return np.nan_to_num(f, 0)

def backtest_coin(cl, h, l, probs, start_idx, end_idx):
    """回测单个币，返回交易列表"""
    trades = []
    
    for i in range(start_idx, min(end_idx, len(cl) - 1)):
        lp = probs[i - start_idx][0] if i - start_idx < len(probs) else 0
        sp = probs[i - start_idx][1] if i - start_idx < len(probs) else 0
        hp = probs[i - start_idx][2] if i - start_idx < len(probs) else 1
        
        # 阈值判断
        if hp > 0.5:
            continue
        
        if lp > 0.35 and lp > sp and lp > hp:
            direction = 'buy'
        elif sp > 0.35 and sp > lp and sp > hp:
            direction = 'sell'
        else:
            continue
        
        entry = cl[i]
        if entry <= 0:
            continue
        
        # ATR计算
        atr_val = ap[i] if i < len(ap) else 1.0
        
        # SL/TP (对齐Go dynamicParams: 默认slMult=8)
        sl_pct = max(atr_val * SL_ATR_MULT, SL_FLOOR)
        tp_pct = max(sl_pct * TP_ATR_MULT, TP_FLOOR)
        
        if direction == 'buy':
            sl = entry * (1 - sl_pct / 100)
            tp = entry * (1 + tp_pct / 100)
        else:
            sl = entry * (1 + sl_pct / 100)
            tp = entry * (1 - tp_pct / 100)
        
        # 找出场
        exit_price = None
        exit_reason = None
        
        for j in range(i + 1, min(i + MAX_HOLD + 1, len(cl))):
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
            j = min(i + MAX_HOLD, len(cl) - 1)
            exit_price = cl[j]
            exit_reason = 'TIMEOUT'
        
        # PnL
        if direction == 'buy':
            pnl_pct = (exit_price / entry - 1) * 100 - FEE_PCT
        else:
            pnl_pct = (1 - exit_price / entry) * 100 - FEE_PCT
        
        trades.append({
            'direction': direction,
            'entry': entry,
            'exit': exit_price,
            'pnl_pct': pnl_pct,
            'reason': exit_reason,
            'hold_bars': j - i,
        })
    
    return trades

def main():
    global ap
    
    print("=" * 60)
    print("v7 回测 — 对齐Go引擎参数")
    print(f"  SL=ATR*{SL_ATR_MULT}, TP=SL*{TP_ATR_MULT}")
    print(f"  SL_FLOOR={SL_FLOOR}%, TP_FLOOR={TP_FLOOR}%, MAX_HOLD={MAX_HOLD}bars")
    print("=" * 60)
    
    # 加载模型
    data = pickle.load(open(MODEL_PATH, 'rb'))
    model = data['model_3cls']
    thresholds = data.get('thresholds', {}).get('3cls', (0.35, 0.35))
    long_thr, short_thr = thresholds
    
    # 加载缓存
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    
    # 时间分割
    g_start = min(candles[sym]['ts'][0] for sym in candles if len(candles[sym]['ts']) > 100)
    train_end = g_start + 30 * 86400000
    val_end = train_end + 5 * 86400000
    
    print(f"\n回测区间: 5天验证集")
    print(f"阈值: long>{long_thr:.2f}, short>{short_thr:.2f}")
    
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
        
        # 计算ATR
        ap = atr_pct(h, l, cl, 14)
        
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
        trades = backtest_coin(cl, h, l, probs, val_indices[0], val_indices[-1] + 1)
        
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
        
        # 多空分布
        longs = [t for t in all_trades if t['direction'] == 'buy']
        shorts = [t for t in all_trades if t['direction'] == 'sell']
        print(f"\n做多: {len(longs)} 笔, 均PnL={np.mean([t['pnl_pct'] for t in longs]):.3f}%" if longs else "做多: 0")
        print(f"做空: {len(shorts)} 笔, 均PnL={np.mean([t['pnl_pct'] for t in shorts]):.3f}%" if shorts else "做空: 0")
        
        # 平仓原因
        reasons = {}
        for t in all_trades:
            r = t['reason']
            if r not in reasons:
                reasons[r] = {'count': 0, 'pnl': []}
            reasons[r]['count'] += 1
            reasons[r]['pnl'].append(t['pnl_pct'])
        print(f"\n平仓原因:")
        for r, v in sorted(reasons.items(), key=lambda x: -x[1]['count']):
            print(f"  {r}: {v['count']} 笔, 均PnL={np.mean(v['pnl']):.3f}%")
    
    # PF >= 1.4 币
    pf14 = [s for s, v in coin_stats.items() if v['pf'] >= 1.4 and v['trades'] >= 3]
    pf10 = [s for s, v in coin_stats.items() if v['pf'] >= 1.0 and v['trades'] >= 3]
    
    print(f"\nPF >= 1.4: {len(pf14)} 币")
    print(f"PF >= 1.0: {len(pf10)} 币")
    
    # 保存
    with open(os.path.join(OUT, 'backtest_v72.pkl'), 'wb') as f:
        pickle.dump(coin_stats, f)
    
    print("\n完成!")

if __name__ == '__main__':
    main()
