# -*- coding: utf-8 -*-
"""
回测 v2 — 加入盈利回撤 + 阈值0.55 + 日均信号量
对齐实盘：
1. 盈利回撤保护 (ddRatioFor)
2. 开仓阈值 0.55
3. ATR>1.5% 额外+0.05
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
MODEL_BASELINE = os.path.join(SCRIPTS_DIR, 'ml_v6_results', 'model_v6.txt')
MODEL_P0 = os.path.join(BASE, '..', 'p0_adaptive_labels', 'model_p0.txt')
OUT_DIR = BASE

FEE_PCT = 0.08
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

# 阈值
THR_LONG = 0.55
THR_SHORT = 0.55
THR_HOLD = 0.90
ATR_THR_ADJ = 0.05  # ATR>1.5时额外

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


def dd_ratio(peak):
    """实盘盈利回撤: dynamicDDRatioFor"""
    if peak <= 0.5:  # ddThresholdLong/Short default 0.5%
        return 0
    r = 0.30 - peak * 0.05
    if r < 0.10:
        r = 0.10
    return r


def backtest_oos_v2(cl, h, l, feat, ap, pred_fn, s, e, sym):
    """OOS回测 v2: 加入盈利回撤保护"""
    trades = []
    idx = np.arange(s, min(e, len(cl)-1))
    if len(idx) == 0: return trades
    feats_seg = feat[s:min(e, len(cl)-1)]
    probs = pred_fn(feats_seg)
    
    for k, i in enumerate(idx):
        lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
        
        # 阈值
        thr_l = THR_LONG
        thr_s = THR_SHORT
        atr_v = ap[i] if i < len(ap) else 1.0
        if atr_v > 1.5:
            thr_l += ATR_THR_ADJ
            thr_s += ATR_THR_ADJ
        
        if hp > THR_HOLD:
            continue
        
        longP = (lp >= thr_l) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= thr_s) and (sp >= lp) and (sp >= hp)
        if not longP and not shortP:
            continue
        
        direction = 'buy' if longP else 'sell'
        conf = max(lp, sp)
        
        # SL/TP (对齐dynamicParams)
        if conf > 0.7: sl_mult = 12.0
        elif conf > 0.55: sl_mult = 10.0
        elif conf > 0.4: sl_mult = 8.0
        else: sl_mult = 6.0
        sl_pct = min(max(atr_v * sl_mult, SL_FLOOR), SL_CAP)
        tp_pct = min(max(atr_v * TP_MULT, 2.0), SL_CAP)
        
        if direction == 'buy':
            entry = cl[i]
            slp = entry * (1 - sl_pct/100)
            tpp = entry * (1 + tp_pct/100)
            j_end = min(i + MAX_HOLD + 1, len(cl))
            
            peak_pnl = 0.0  # 最高盈利百分比
            exit_price = None
            
            for j in range(i+1, j_end):
                # 当前盈利百分比
                pnl_pct = (cl[j] / entry - 1) * 100
                if pnl_pct > peak_pnl:
                    peak_pnl = pnl_pct
                
                # 盈利回撤检查 (对齐legacyProfitProtect)
                if peak_pnl > 0:
                    dd_r = dd_ratio(peak_pnl)
                    if dd_r > 0:
                        retract = peak_pnl - pnl_pct
                        if retract > peak_pnl * dd_r:
                            exit_price = cl[j]
                            break
                
                # SL/TP检查
                if l[j] <= slp:
                    exit_price = slp
                    break
                if h[j] >= tpp:
                    exit_price = tpp
                    break
            
            if exit_price is None:
                exit_price = cl[min(i + MAX_HOLD, len(cl)-1)]
            
            pnl = (exit_price/entry - 1) * 100 - FEE_PCT
            
        else:  # sell
            entry = cl[i]
            slp = entry * (1 + sl_pct/100)
            tpp = entry * (1 - tp_pct/100)
            j_end = min(i + MAX_HOLD + 1, len(cl))
            
            peak_pnl = 0.0
            exit_price = None
            
            for j in range(i+1, j_end):
                pnl_pct = (1 - cl[j] / entry) * 100
                if pnl_pct > peak_pnl:
                    peak_pnl = pnl_pct
                
                if peak_pnl > 0:
                    dd_r = dd_ratio(peak_pnl)
                    if dd_r > 0:
                        retract = peak_pnl - pnl_pct
                        if retract > peak_pnl * dd_r:
                            exit_price = cl[j]
                            break
                
                if h[j] >= slp:
                    exit_price = slp
                    break
                if l[j] <= tpp:
                    exit_price = tpp
                    break
            
            if exit_price is None:
                exit_price = cl[min(i + MAX_HOLD, len(cl)-1)]
            
            pnl = (1 - exit_price/entry) * 100 - FEE_PCT
        
        trades.append((sym, direction, pnl))
    return trades


def run_experiment(name, model_path):
    print(f"\n{'='*60}")
    print(f"实验: {name}")
    print(f"{'='*60}")
    
    with open(CACHE_5M, encoding='utf-8') as f:
        raw5m = json.load(f)
    candles5m = raw5m['candles']
    print(f"  5m: {len(candles5m)}币")
    
    model = lgb.Booster(model_file=model_path)
    print(f"  模型: {model_path}")
    print(f"  阈值: long={THR_LONG}, short={THR_SHORT}, hold={THR_HOLD}")
    print(f"  ATR>1.5: +{ATR_THR_ADJ}")
    print(f"  盈利回撤: 启用")
    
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
        feat = feat35(seg)
        if feat is None or len(feat) == 0: return sym, []
        return sym, backtest_oos_v2(cl, h, l, feat, ap, model.predict, 0, len(feat), sym)
    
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
    
    print(f"\n  OOS结果: {len(coin_stats)}币有交易, PF>=1.4且>=10笔入选: {len(passed)}币")
    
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
    print("回测 v2 — 盈利回撤 + 阈值0.55")
    print("="*60)
    
    results = []
    
    # 基线
    r = run_experiment('baseline_v2', model_path=MODEL_BASELINE)
    if r: results.append(r)
    
    # P0
    if os.path.exists(MODEL_P0):
        r = run_experiment('P0_v2', model_path=MODEL_P0)
        if r: results.append(r)
    
    # 汇总
    print("\n" + "="*60)
    print("汇总对比 (盈利回撤 + 阈值0.55)")
    print("="*60)
    print(f"{'实验':<25} {'PF':>6} {'WR':>6} {'日均信号':>8} {'入选币':>6}")
    print("-"*60)
    for r in results:
        print(f"{r['experiment']:<25} {r['oos_pf']:>6.3f} {r['oos_wr']:>5.1f}% {r['daily_trades']:>7.1f} {r['coins_passed']:>6}")
    
    with open(os.path.join(OUT_DIR, 'comparison_v2_dd.json'), 'w', encoding='utf-8') as f:
        json.dump(results, f, ensure_ascii=False, indent=2)
    
    print(f"\n结果保存: {os.path.join(OUT_DIR, 'comparison_v2_dd.json')}")


if __name__ == '__main__':
    main()
