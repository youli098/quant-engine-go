# -*- coding: utf-8 -*-
"""
P0 模拟实盘信号量 — 用OOS数据模拟每天扫描
"""
import json, os, gc, sys
import numpy as np
import lightgbm as lgb
from feat_align import extract_ml_features_aligned
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS_DIR = os.path.join(BASE, '..', '..', 'scripts')
sys.path.insert(0, SCRIPTS_DIR)
CACHE_5M = os.path.join(SCRIPTS_DIR, '.cache_5m_60d.json')
MODEL_TXT = os.path.join(BASE, 'model_p0.txt')
THRESH_JSON = os.path.join(BASE, 'thresholds_p0.json')

FEE_PCT = 0.08
MIN_EDGE = 0.4
MIN_ATR = 0.8
FUTURE_BARS = 12
SAMPLE_STRIDE = 3
TP_MULT = 8.0
SL_FLOOR = 1.5
SL_CAP = 12.0
MAX_HOLD = 18

np.random.seed(42)


def calc_atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n)
    a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n):
        a[i] = (a[i-1] * (p-1) + tr[i]) / p
    return np.where(c > 0, a / c * 100, 0)


def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int)
    f = extract_ml_features_aligned(ts, c['o'], c['h'], c['l'], c['c'], c['v'])
    if f is None: return None
    return f[:n, :35]


def simulate_day(cl, h, l, feat, probs, atr_arr, syms_idx):
    """模拟一天的信号扫描"""
    signals = []
    n = len(cl)
    if n < 80: return signals
    
    feats_seg = feat[:n]
    probs_seg = probs[:n]
    atr_seg = atr_arr[:n]
    
    for i in range(50, n):
        lp, sp, hp = probs_seg[i, 0], probs_seg[i, 1], probs_seg[i, 2]
        
        thr_l = 0.50
        thr_s = 0.50
        atr_v = atr_seg[i] if i < len(atr_seg) else 1.0
        if atr_v > 1.5:
            thr_l += 0.05
            thr_s += 0.05
        
        if hp > 0.90: continue
        
        longP = (lp >= thr_l) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= thr_s) and (sp >= lp) and (sp >= hp)
        
        if longP and (not shortP or lp >= sp):
            signals.append(('buy', i, lp, atr_v))
        elif shortP:
            signals.append(('sell', i, sp, atr_v))
    
    return signals


def main():
    print("="*60)
    print("P0 模拟实盘信号量")
    print("="*60)
    
    # 加载缓存
    with open(CACHE_5M, encoding='utf-8') as f:
        raw5m = json.load(f)
    candles5m = raw5m['candles']
    
    # 加载模型
    model = lgb.Booster(model_file=MODEL_TXT)
    
    # 加载阈值
    with open(THRESH_JSON, encoding='utf-8') as f:
        thresh = json.load(f)
    
    all_ts = []
    for sym in candles5m:
        if len(candles5m[sym].get('ts', [])) > 100:
            all_ts.append(candles5m[sym]['ts'][0])
    g_start = min(all_ts)
    
    # OOS最后10天
    OOS_END = g_start + int(60 * 86400000)
    OOS_START = OOS_END - int(10 * 86400000)
    
    # 每天扫描
    total_buy = 0
    total_sell = 0
    daily_stats = []
    
    for day in range(10):
        day_start = OOS_START + day * 86400000
        day_end = day_start + 86400000
        day_buy = 0
        day_sell = 0
        coins_with_signal = 0
        
        for sym in sorted(candles5m.keys()):
            c = candles5m[sym]
            ts = np.array(c['ts'])
            n = len(ts)
            if n < 200: continue
            
            mask = (ts >= day_start) & (ts < day_end)
            vi = np.where(mask)[0]
            if len(vi) < 50: continue
            
            seg = {}
            for k, v in c.items():
                arr = np.asarray(v)
                if arr.ndim == 0: continue
                seg[k] = arr[vi[0]:vi[-1]+1].tolist()
            
            cl = np.array(seg['c'], float)
            h = np.array(seg['h'], float)
            l = np.array(seg['l'], float)
            
            feat = feat35(seg)
            if feat is None or len(feat) == 0: continue
            
            atr_arr = calc_atr_pct(h, l, cl, 14)
            probs = model.predict(feat)
            
            signals = simulate_day(cl, h, l, feat, probs, atr_arr, sym)
            
            buy = sum(1 for s in signals if s[0] == 'buy')
            sell = sum(1 for s in signals if s[0] == 'sell')
            day_buy += buy
            day_sell += sell
            if buy + sell > 0:
                coins_with_signal += 1
        
        total_buy += day_buy
        total_sell += day_sell
        daily_stats.append({
            'day': day,
            'buy': day_buy,
            'sell': day_sell,
            'coins': coins_with_signal,
            'total': day_buy + day_sell
        })
        print(f"  Day {day+1}: buy={day_buy} sell={day_sell} total={day_buy+day_sell} (coins={coins_with_signal})")
    
    print(f"\n总计:")
    print(f"  买入信号: {total_buy} ({total_buy/(total_buy+total_sell)*100:.1f}%)")
    print(f"  卖出信号: {total_sell} ({total_sell/(total_buy+total_sell)*100:.1f}%)")
    print(f"  总信号量: {total_buy + total_sell}")
    print(f"  日均信号: {(total_buy+total_sell)/10:.0f}条/天")
    
    # 保存结果
    with open(os.path.join(BASE, 'signal_simulation.json'), 'w') as f:
        json.dump({'daily': daily_stats, 'total_buy': total_buy, 'total_sell': total_sell}, f, indent=2)


if __name__ == '__main__':
    main()
