# -*- coding: utf-8 -*-
"""
[严谨] ADX参数扫描 v3 - 极致性能版
策略: 训练1次基线模型 → 缓存OOS概率 → 纯Python扫描ADX过滤(秒级)
"""
import json, os, sys
import numpy as np
import lightgbm as lgb
from feat_align import extract_ml_features_aligned
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
OUT_DIR = os.path.join(BASE, 'ml_v6_results')

TRAIN_DAYS = 40; FUTURE_BARS = 12; FEE_PCT = 0.08; MIN_EDGE = 0.4
SAMPLE_STRIDE = 3; RANDOM_SEED = 42; MAX_TRAIN_SAMPLES = 800000; N_BASE = 35
TP_MULT=8.0; SL_FLOOR=1.5; SL_CAP=12.0; MAX_HOLD=18
np.random.seed(RANDOM_SEED)


def calc_adx_all(h, l, c, period):
    """计算ADX/+DI/-DI/DX/slope/rank, 返回dict of arrays"""
    n = len(c)
    zeros = np.zeros(n)
    if n < period * 2 + 5:
        return {'adx': zeros.copy(), 'pdi': zeros.copy(), 'mdi': zeros.copy(), 
                'dx': zeros.copy(), 'slope': zeros.copy(), 'rank': zeros.copy(), 'spread': zeros.copy()}
    
    up = zeros.copy(); dn = zeros.copy()
    up[1:] = np.maximum(h[1:] - h[:-1], 0.0)
    dn[1:] = np.maximum(l[:-1] - l[1:], 0.0)
    
    tr = zeros.copy()
    tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    
    pdm = zeros.copy(); mdm = zeros.copy(); atr_v = zeros.copy()
    for i in range(1, n):
        pdm[i] = up[i] if up[i] > dn[i] else 0.0
        mdm[i] = dn[i] if dn[i] > up[i] else 0.0
        if i < period:
            atr_v[i] = (atr_v[i-1]*(i-1)+tr[i])/i if i>1 else tr[i]
        else:
            atr_v[i] = (atr_v[i-1]*(period-1)+tr[i])/period
    
    pdi = zeros.copy(); mdi = zeros.copy()
    for i in range(period, n):
        if atr_v[i] > 1e-10:
            pdi[i] = pdm[i]/atr_v[i]*100
            mdi[i] = mdm[i]/atr_v[i]*100
    
    dx = zeros.copy()
    for i in range(period, n):
        s = pdi[i]+mdi[i]
        if s > 1e-10: dx[i] = abs(pdi[i]-mdi[i])/s*100
    
    adx = zeros.copy()
    start = 2*period
    if start < n:
        adx[start-1] = np.mean(dx[period:start])
        for i in range(start, n):
            adx[i] = (adx[i-1]*(period-1)+dx[i])/period
    
    slope = zeros.copy()
    if n > period+1:
        slope[period+1:] = adx[period+1:]-adx[:-period-1]
    
    rank = zeros.copy()
    for i in range(20, n):
        w = adx[i-20:i+1]
        rank[i] = np.sum(w < adx[i])/20.0*100
    
    spread = pdi - mdi
    
    return {'adx': adx, 'pdi': pdi, 'mdi': mdi, 'dx': dx, 'slope': slope, 'rank': rank, 'spread': spread}


def make_labels(bars):
    n = len(bars['ts'])
    if n < FUTURE_BARS + 50: return None
    c = np.array(bars['c'], dtype=np.float64)
    labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - FUTURE_BARS, SAMPLE_STRIDE):
        fl = (c[i+FUTURE_BARS]/c[i]-1)*100 - FEE_PCT
        fs = (1-c[i+FUTURE_BARS]/c[i])*100 - FEE_PCT
        if fl > MIN_EDGE and fl > fs: labels[i] = 0
        elif fs > MIN_EDGE and fs > fl: labels[i] = 1
        else: labels[i] = 2
    return labels


def extract_train(d, symbols, g_start):
    train_end = g_start + TRAIN_DAYS*86400000
    def extract_one(sym):
        bars = d[sym]; ts = np.array(bars['ts']); n = len(ts)
        if n < 200: return None, None
        mask = ts < train_end
        if mask.sum() < 100: return None, None
        period = {k: [bars[k][i] for i in range(n) if mask[i]] for k in ['o','h','l','c','v']}
        period['ts'] = [bars['ts'][i] for i in range(n) if mask[i]]
        cc = np.array(period['c'], float); hh = np.array(period['h'], float)
        ll = np.array(period['l'], float); vv = np.array(period['v'], float)
        tts = np.array(period['ts'], int); oo = np.array(period['o'], float)
        base = extract_ml_features_aligned(tts, oo, hh, ll, cc, vv)
        if base is None: return None, None
        lab = make_labels(period)
        if lab is None: return None, None
        X, y = [], []
        for i in range(50, base.shape[0]-FUTURE_BARS, SAMPLE_STRIDE):
            if lab[i] >= 0:
                X.append(base[i, :N_BASE]); y.append(lab[i])
        if not X: return None, None
        return np.array(X), np.array(y)
    
    Xtr, ytr = [], []
    with ThreadPoolExecutor(max_workers=16) as ex:
        futs = {ex.submit(extract_one, s): s for s in symbols}
        for fu in as_completed(futs):
            X, y = fu.result()
            if X is not None: Xtr.append(X); ytr.append(y)
    if not Xtr: return None, None
    Xtr = np.vstack(Xtr); ytr = np.concatenate(ytr)
    if len(Xtr) > MAX_TRAIN_SAMPLES:
        idx = np.random.RandomState(RANDOM_SEED).permutation(len(Xtr))[:MAX_TRAIN_SAMPLES]
        Xtr, ytr = Xtr[idx], ytr[idx]
    return Xtr, ytr


def train_baseline(Xtr, ytr):
    counts = np.bincount(ytr, minlength=3)
    cw = {int(i): len(ytr)/(3*c) for i, c in enumerate(counts)}
    params = dict(objective='multiclass', num_class=3, n_estimators=1200,
                  learning_rate=0.05, num_leaves=127, min_child_samples=20,
                  subsample=0.8, colsample_bytree=0.8, reg_alpha=0.5, reg_lambda=0.5,
                  random_state=RANDOM_SEED, n_jobs=-1, verbose=-1, class_weight=cw)
    model = lgb.LGBMClassifier(**params)
    model.fit(Xtr, ytr)
    return model.booster_


def cache_oos_data(d, symbols, g_start, booster):
    """预计算OOS数据+预测, 返回dict"""
    OOS_END = g_start + int(60*86400000)
    OOS_START = OOS_END - int(10*86400000)
    
    cache = {}
    for sym in symbols:
        bars = d[sym]; ts = np.array(bars['ts'], int); n = len(ts)
        if n < 200: continue
        mask = (ts >= OOS_START) & (ts < OOS_END)
        vi = np.where(mask)[0]
        if len(vi) < 80: continue
        ss, ee = vi[0], vi[-1]+1
        
        cl = np.array(bars['c'], float)[ss:ee]
        hh = np.array(bars['h'], float)[ss:ee]
        ll = np.array(bars['l'], float)[ss:ee]
        vv = np.array(bars['v'], float)[ss:ee]
        t2 = np.array(bars['ts'], int)[ss:ee]
        o2 = np.array(bars['o'], float)[ss:ee]
        
        base = extract_ml_features_aligned(t2, o2, hh, ll, cl, vv)
        if base is None: continue
        feat = base[:, :N_BASE]
        
        # ATR
        ap = np.zeros(len(cl))
        if len(cl) > 15:
            tr = np.zeros(len(cl))
            tr[1:] = np.maximum.reduce([hh[1:]-ll[1:], np.abs(hh[1:]-cl[:-1]), np.abs(ll[1:]-cl[:-1])])
            atr = np.sum(tr[1:15])/14.0
            ap[14] = atr/cl[14]*100 if cl[14]>0 else 0
            for i in range(15, len(cl)):
                atr = (atr*13+tr[i])/14
                ap[i] = atr/cl[i]*100 if cl[i]>0 else 0
        
        # 预测概率
        probs = booster.predict(feat, raw_score=False)
        
        # 存储为紧凑格式
        cache[sym] = {
            'cl': cl.tolist(), 'hh': hh.tolist(), 'll': ll.tolist(), 'ap': ap.tolist(),
            'probs': probs.tolist(),
            'adx_cache': {}  # 按period缓存ADX
        }
    
    return cache


def scan_adx_fast(cache, periods, filter_modes_thresholds):
    """用缓存数据快速扫描ADX参数"""
    results = []
    
    for period in periods:
        # 预计算所有币的ADX
        for sym in cache:
            if sym == 'meta': continue
            cl = np.array(cache[sym]['cl'])
            hh = np.array(cache[sym]['hh'])
            ll = np.array(cache[sym]['ll'])
            cache[sym]['adx_cache'][period] = calc_adx_all(hh, ll, cl, period)
    
    for period in periods:
        for mode, thresholds in filter_modes_thresholds:
            for thr in thresholds:
                all_pnl = []
                
                for sym in cache:
                    if sym == 'meta': continue
                    c = cache[sym]
                    cl = np.array(c['cl']); hh = np.array(c['hh']); ll = np.array(c['ll'])
                    ap = np.array(c['ap']); probs = np.array(c['probs'])
                    adx_data = c['adx_cache'].get(period)
                    if adx_data is None: continue
                    
                    n = len(cl)
                    for k in range(n):
                        if k >= len(probs): break
                        lp, sp, hp = probs[k]
                        atr_v = ap[k]
                        
                        # 基线过滤
                        if hp > 0.90: continue
                        if atr_v < 0.08: continue
                        
                        is_long = (lp > 0.50) and (lp >= sp) and (lp >= hp)
                        is_short = (sp > 0.50) and (sp >= lp) and (sp >= hp)
                        if not is_long and not is_short: continue
                        
                        # ADX过滤
                        if mode == 'none':
                            pass
                        elif mode == 'adx_threshold':
                            if adx_data['adx'][k] < thr: continue
                        elif mode == 'adx_rank_high':
                            if adx_data['rank'][k] < thr: continue
                        elif mode == 'adx_rank_low':
                            if adx_data['rank'][k] > thr: continue
                        elif mode == 'di_spread':
                            if abs(adx_data['spread'][k]) < thr: continue
                        elif mode == 'adx_slope':
                            if adx_data['slope'][k] < thr: continue
                        elif mode == 'adx_diff_direction':
                            # ADX > threshold 且方向一致
                            if adx_data['adx'][k] < thr: continue
                            if is_long and adx_data['spread'][k] < 0: continue
                            if is_short and adx_data['spread'][k] > 0: continue
                        
                        # SL/TP
                        conf = max(lp, sp)
                        if conf > 0.7: sl_mult = 12.0
                        elif conf > 0.55: sl_mult = 10.0
                        elif conf > 0.4: sl_mult = 8.0
                        else: sl_mult = 6.0
                        
                        sl_pct = min(max(atr_v*sl_mult, SL_FLOOR), SL_CAP)
                        tp_pct = min(max(atr_v*TP_MULT, 2.0), SL_CAP)
                        
                        direction = 'buy' if is_long else 'sell'
                        entry = cl[k]
                        
                        exited = False
                        for j in range(k+1, min(k+MAX_HOLD+1, n)):
                            ch = cl[j]
                            if direction == 'buy':
                                pnl = (ch/entry-1)*100
                                if pnl >= tp_pct: all_pnl.append(pnl-FEE_PCT); exited=True; break
                                if pnl <= -sl_pct: all_pnl.append(pnl-FEE_PCT); exited=True; break
                            else:
                                pnl = (1-ch/entry)*100
                                if pnl >= tp_pct: all_pnl.append(pnl-FEE_PCT); exited=True; break
                                if pnl <= -sl_pct: all_pnl.append(pnl-FEE_PCT); exited=True; break
                        
                        if not exited:
                            j = min(k+MAX_HOLD, n-1)
                            ch = cl[j]
                            pnl = ((ch/entry-1)*100) if direction=='buy' else ((1-ch/entry)*100)
                            all_pnl.append(pnl-FEE_PCT)
                
                nt = len(all_pnl)
                if nt == 0: continue
                w = [p for p in all_pnl if p > 0]; lo = [p for p in all_pnl if p < 0]
                pf = abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
                wr = len(w)/nt*100
                results.append(dict(period=period, mode=mode, threshold=thr, pf=pf, wr=wr, nt=nt, daily=nt/10))
    
    return results


def main():
    print("="*70)
    print("[严谨] ADX参数扫描 v3 (极速版)")
    print("="*70)
    
    d = json.load(open(CACHE_5M, encoding='utf-8'))['candles']
    symbols = list(d.keys())
    g_start = min(int(c['ts'][0]) for c in d.values() if c['ts'])
    
    # Step 1: 训练基线模型
    print("\n[1/4] 训练基线35维模型...")
    Xtr, ytr = extract_train(d, symbols, g_start)
    if Xtr is None:
        print("训练失败!"); return
    booster = train_baseline(Xtr, ytr)
    print(f"  完成: {Xtr.shape[0]}样本")
    
    # Step 2: 缓存OOS数据
    print("\n[2/4] 缓存OOS数据...")
    cache = cache_oos_data(d, symbols, g_start, booster)
    print(f"  缓存: {len([s for s in cache if s != 'meta'])}币")
    
    # Step 3: 扫描ADX参数
    print("\n[3/4] 扫描ADX参数组合...")
    periods = [7, 10, 14, 21, 28]
    filter_modes_thresholds = [
        ('none', [None]),
        ('adx_threshold', [15, 18, 20, 22, 25, 28, 30, 35]),
        ('adx_rank_high', [50, 60, 70, 75, 80, 85, 90]),
        ('adx_rank_low', [10, 15, 20, 25, 30, 40, 50]),
        ('di_spread', [3, 5, 8, 10, 12, 15, 18, 20]),
        ('adx_slope', [-0.1, 0.0, 0.05, 0.1, 0.15, 0.2, 0.3, 0.5]),
        ('adx_diff_direction', [15, 18, 20, 22, 25]),
    ]
    
    total = sum(len(thr) for _, thr in filter_modes_thresholds) * len(periods)
    print(f"  扫描: {len(periods)}周期 × {len(filter_modes_thresholds)}模式 = {total}组")
    
    results = scan_adx_fast(cache, periods, filter_modes_thresholds)
    
    # Step 4: 输出
    results.sort(key=lambda x: -x['pf'])
    
    print("\n" + "="*70)
    print("=== 结果 (PF降序) ===")
    print("="*70)
    print(f"{'周期':>4} {'模式':<18} {'阈值':>6} {'PF':>6} {'WR':>6} {'日均':>6} {'信号量':>8}")
    print("-"*70)
    
    baseline_pf = 1.296; baseline_daily = 2640
    
    for r in results:
        thr_str = f"{r['threshold']:.2f}" if r['threshold'] is not None else "-"
        flag = ""
        if r['mode'] == 'none':
            flag = " [对照]"
        elif r['pf'] > baseline_pf * 1.05 and r['daily'] > baseline_daily * 0.3:
            flag = " ★有效"
        elif r['pf'] > baseline_pf:
            flag = " △微弱"
        print(f"{r['period']:>4} {r['mode']:<18} {thr_str:>6} {r['pf']:>6.3f} {r['wr']:>5.1f}% {r['daily']:>6.0f} {r['nt']:>8.0f}{flag}")
    
    best = results[0] if results else None
    if best:
        print(f"\n最佳: period={best['period']} mode={best['mode']} threshold={best['threshold']}")
        print(f"  PF={best['pf']:.3f} WR={best['wr']:.1f}% 日均={best['daily']:.0f}笔")
        print(f"  对照: PF={baseline_pf} WR=54.5% 日均={baseline_daily}笔")
        
        if best['pf'] > baseline_pf and best['daily'] > baseline_daily * 0.3:
            print(f"\n✓ ADX有效! PF提升 {(best['pf']/baseline_pf-1)*100:.1f}%, 保留{best['daily']/baseline_daily*100:.0f}%信号量")
        elif best['pf'] > baseline_pf:
            print(f"\n△ PF微弱提升 {(best['pf']/baseline_pf-1)*100:.1f}%, 但信号量过少")
        else:
            print(f"\n✗ 所有ADX策略均无效")
    
    out_path = os.path.join(OUT_DIR, 'adx_sweep_v3.json')
    with open(out_path, 'w') as f:
        json.dump({'results': results, 'baseline': {'pf': baseline_pf, 'wr': 54.5, 'daily': baseline_daily}}, f, indent=2)
    print(f"\n保存: {out_path}")


if __name__ == '__main__':
    main()
