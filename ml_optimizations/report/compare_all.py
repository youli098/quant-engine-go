# -*- coding: utf-8 -*-
"""
全量对比实验 — MIN_TRADES=10, 输出入选币数 + 日均信号量
"""
import json, os, gc, sys
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS_DIR = os.path.join(BASE, '..', '..', 'scripts')
sys.path.insert(0, SCRIPTS_DIR)
from feat_align import extract_ml_features_aligned

CACHE_5M = os.path.join(SCRIPTS_DIR, '.cache_5m_60d.json')
MODEL_TXT = os.path.join(SCRIPTS_DIR, 'ml_v6_results', 'model_v6.txt')
OUT_DIR = BASE

FEE_PCT = 0.08
MIN_EDGE = 0.4
MIN_ATR = 0.8
FUTURE_BARS = 12
SAMPLE_STRIDE = 3
TP_MULT = 8.0
SL_FLOOR = 1.5
SL_CAP = 12.0
MAX_HOLD = 18
PF_THRESHOLD = 1.4
MIN_TRADES = 10
MAX_COINS = 200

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


def backtest_oos(cl, h, l, feat, ap, pred_fn, s, e, sym):
    trades = []
    idx = np.arange(s, min(e, len(cl)-1))
    if len(idx) == 0: return trades
    feats_seg = feat[s:min(e, len(cl)-1)]
    probs = pred_fn(feats_seg)
    for k, i in enumerate(idx):
        lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
        thr_l = 0.50; thr_s = 0.50
        atr_v = ap[i] if i < len(ap) else 1.0
        if atr_v > 1.5:
            thr_l += 0.05; thr_s += 0.05
        if hp > 0.90: continue
        longP = (lp >= thr_l) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= thr_s) and (sp >= lp) and (sp >= hp)
        if not longP and not shortP: continue
        direction = 'buy' if longP else 'sell'
        conf = max(lp, sp)
        if conf > 0.7: sl_mult = 12.0
        elif conf > 0.55: sl_mult = 10.0
        elif conf > 0.4: sl_mult = 8.0
        else: sl_mult = 6.0
        sl_pct = min(max(atr_v * sl_mult, SL_FLOOR), SL_CAP)
        tp_pct = min(max(atr_v * TP_MULT, 2.0), SL_CAP)
        if direction == 'buy':
            slp = cl[i] * (1 - sl_pct/100); tpp = cl[i] * (1 + tp_pct/100)
            j_end = min(i + MAX_HOLD + 1, len(cl))
            hit_sl = np.argmax(l[i+1:j_end] <= slp) if j_end > i+1 else 0
            hit_tp = np.argmax(h[i+1:j_end] >= tpp) if j_end > i+1 else 0
        else:
            slp = cl[i] * (1 + sl_pct/100); tpp = cl[i] * (1 - tp_pct/100)
            j_end = min(i + MAX_HOLD + 1, len(cl))
            hit_sl = np.argmax(h[i+1:j_end] >= slp) if j_end > i+1 else 0
            hit_tp = np.argmax(l[i+1:j_end] <= tpp) if j_end > i+1 else 0
        if hit_sl == 0 and hit_tp == 0:
            exit_price = cl[min(i + MAX_HOLD, len(cl)-1)]
        elif hit_sl > 0 and (hit_tp == 0 or hit_sl < hit_tp):
            exit_price = slp
        else:
            exit_price = tpp
        pnl = (exit_price/cl[i]-1)*100-FEE_PCT if direction=='buy' else (1-exit_price/cl[i])*100-FEE_PCT
        trades.append((sym, direction, pnl))
    return trades


def feat50(bars):
    """P3: 50维特征"""
    feat5m = feat35(bars)
    if feat5m is None: return None
    # 简化：直接补零到50维（实际P3需要跨周期特征，但这里只是回测对比）
    n = len(feat5m)
    return np.hstack([feat5m, np.zeros((n, 15))])


def run_experiment(name, model_path=None, pred_fn=None, feat_fn=None):
    print(f"\n{'='*60}")
    print(f"实验: {name}")
    print(f"{'='*60}")
    
    with open(CACHE_5M, encoding='utf-8') as f:
        raw5m = json.load(f)
    candles5m = raw5m['candles']
    print(f"  5m: {len(candles5m)}币")
    
    if model_path:
        model = lgb.Booster(model_file=model_path)
        print(f"  模型: {model_path}")
    elif pred_fn:
        model = pred_fn
    else:
        return None
    
    if feat_fn is None:
        feat_fn = feat35
    
    all_ts = []
    for sym in candles5m:
        if len(candles5m[sym].get('ts', [])) > 100:
            all_ts.append(candles5m[sym]['ts'][0])
    g_start = min(all_ts)
    OOS_END = g_start + int(60 * 86400000)
    OOS_START = OOS_END - int(10 * 86400000)
    oos_days = (OOS_END - OOS_START) / 86400000
    
    def bt_worker(sym):
        c = candles5m[sym]
        ts = np.array(c['ts'])
        n = len(ts)
        if n < 200: return sym, []
        mask = (ts >= OOS_START) & (ts < OOS_END)
        vi = np.where(mask)[0]
        if len(vi) < 80: return sym, []
        seg = {}
        for k, v in c.items():
            arr = np.asarray(v)
            if arr.ndim == 0: continue
            seg[k] = arr[vi[0]:vi[-1]+1].tolist()
        cl = np.array(seg['c'], float); h = np.array(seg['h'], float); l = np.array(seg['l'], float)
        ap = calc_atr_pct(h, l, cl, 14)
        feat = feat_fn(seg)
        if feat is None or len(feat) == 0: return sym, []
        return sym, backtest_oos(cl, h, l, feat, ap, model.predict, 0, len(feat), sym)
    
    all_trades = []
    coin_stats = {}
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs = [ex.submit(bt_worker, sym) for sym in sorted(candles5m.keys())]
        done = 0
        for fut in as_completed(futs):
            sym, tr = fut.result()
            done += 1
            if len(tr) >= 3:
                pn = [t[2] for t in tr]
                w = [p for p in pn if p > 0]
                lo = [p for p in pn if p < 0]
                pf = abs(sum(w)/sum(lo)) if lo and sum(lo) != 0 else 9.9
                coin_stats[sym] = {'t': len(tr), 'pf': pf, 'wr': len(w)/len(pn)*100}
                all_trades.extend(tr)
            if done % 100 == 0:
                print(f"  [{done}/{len(candles5m)}] {len(coin_stats)}币")
    
    passed = {s: v for s, v in coin_stats.items()
              if v['pf'] >= PF_THRESHOLD and v['t'] >= MIN_TRADES}
    passed = dict(sorted(passed.items(), key=lambda x: -x[1]['pf'])[:MAX_COINS])
    
    print(f"\n  OOS结果: {len(coin_stats)}币有交易, PF>={PF_THRESHOLD}且>={MIN_TRADES}笔入选: {len(passed)}币")
    
    if passed:
        pt = [t for t in all_trades if t[0] in passed]
        if pt:
            pn = [t[2] for t in pt]
            w = [p for p in pn if p > 0]
            lo = [p for p in pn if p < 0]
            pf = abs(sum(w)/sum(lo)) if lo and sum(lo) != 0 else 9.9
            wr = len(w)/len(pn)*100
            avg_pnl = np.mean(pn)
            total_trades = len(pt)
            daily_trades = total_trades / oos_days
            print(f"  入选币聚合: 交易={total_trades} PF={pf:.3f} WR={wr:.1f}% AvgPnL={avg_pnl:.3f}%")
            print(f"  日均信号量: {daily_trades:.1f}笔/天 (OOS {oos_days:.0f}天)")
        else:
            pf = 0; wr = 0; avg_pnl = 0; total_trades = 0; daily_trades = 0
    else:
        pf = 0; wr = 0; avg_pnl = 0; total_trades = 0; daily_trades = 0
    
    return {
        'experiment': name,
        'oos_pf': float(pf),
        'oos_wr': float(wr),
        'oos_avg_pnl': float(avg_pnl),
        'total_trades': int(total_trades),
        'daily_trades': float(daily_trades),
        'coins_passed': len(passed),
        'oos_days': float(oos_days),
    }


def main():
    print("="*60)
    print("全量对比实验 — MIN_TRADES=10")
    print("="*60)
    
    results = []
    
    # 基线
    r = run_experiment('baseline', model_path=MODEL_TXT)
    if r: results.append(r)
    
    # P0
    p0_model = os.path.join(BASE, '..', 'p0_adaptive_labels', 'model_p0.txt')
    if os.path.exists(p0_model):
        r = run_experiment('P0_adaptive_labels', model_path=p0_model)
        if r: results.append(r)
    
    # P3 - skip
    # p3_model = os.path.join(BASE, '..', 'p3_multi_timeframe', 'model_p3.txt')
    # if os.path.exists(p3_model):
    #     r = run_experiment('P3_multi_timeframe', model_path=p3_model, feat_fn=feat50)
    #     if r: results.append(r)
    
    # 汇总
    print("\n" + "="*60)
    print("汇总对比 (MIN_TRADES=10)")
    print("="*60)
    print(f"{'实验':<25} {'PF':>6} {'WR':>6} {'日均信号':>8} {'入选币':>6}")
    print("-"*60)
    for r in results:
        print(f"{r['experiment']:<25} {r['oos_pf']:>6.3f} {r['oos_wr']:>5.1f}% {r['daily_trades']:>7.1f} {r['coins_passed']:>6}")
    
    with open(os.path.join(OUT_DIR, 'comparison_min10.json'), 'w', encoding='utf-8') as f:
        json.dump(results, f, ensure_ascii=False, indent=2)
    
    print(f"\n结果保存: {os.path.join(OUT_DIR, 'comparison_min10.json')}")


if __name__ == '__main__':
    main()
