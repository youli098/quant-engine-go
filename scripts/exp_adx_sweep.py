# -*- coding: utf-8 -*-
"""
[严谨] ADX 全参数扫描 - 多维度系统实验
目标: 验证ADX在不同周期/归一化/维度编码/正则化下能否提升PF(不爆炸信号量)
完全隔离: 不修改任何项目文件, 模型写 model_v6_adx_sweep.*

实验矩阵(5×4×2 = 40组, 每组Walk-Forward 2段):
  ADX周期: [7, 10, 14, 21, 28]
  特征编码: [adx_only, adx_di_spread, dx_only, adx_pctlr]
  正则化:   [weak(num_leaves=127,reg=0.5), strong(num_leaves=31,reg=1.0)]

对照: 生产35维 (PF=1.296, WR=54.5%, 日均2640笔)
"""
import json, os, gc, sys
import numpy as np
import lightgbm as lgb
from feat_align import extract_ml_features_aligned
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
OUT_DIR = os.path.join(BASE, 'ml_v6_results')
os.makedirs(OUT_DIR, exist_ok=True)

TRAIN_DAYS = 40
FUTURE_BARS = 12
FEE_PCT = 0.08
MIN_EDGE = 0.4
SAMPLE_STRIDE = 3
RANDOM_SEED = 42
MAX_TRAIN_SAMPLES = 800000
N_BASE = 35

# 回测参数 (对齐生产)
TP_MULT = 8.0; SL_FLOOR = 1.5; SL_CAP = 12.0; MAX_HOLD = 18

np.random.seed(RANDOM_SEED)


def calc_adx(h, l, c, period):
    """计算ADX系列. 返回 (adx, pdi, mdi, dx) 四元组, 长度n"""
    n = len(c)
    if n < period * 2 + 5:
        return np.zeros(n), np.zeros(n), np.zeros(n), np.zeros(n)
    
    up = np.zeros(n); dn = np.zeros(n)
    up[1:] = np.maximum(h[1:] - h[:-1], 0.0)
    dn[1:] = np.maximum(l[:-1] - l[1:], 0.0)
    
    tr = np.zeros(n)
    tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    
    pdm = np.zeros(n); mdm = np.zeros(n); atr = np.zeros(n)
    for i in range(1, n):
        pdm[i] = up[i] if up[i] > dn[i] else 0.0
        mdm[i] = dn[i] if dn[i] > up[i] else 0.0
        if i < period:
            atr[i] = atr[i-1] * (i-1) / i + tr[i] / i if i > 1 else tr[i]
        else:
            atr[i] = (atr[i-1] * (period - 1) + tr[i]) / period
    
    pdi = np.zeros(n); mdi = np.zeros(n)
    for i in range(period, n):
        if atr[i] > 1e-10:
            pdi[i] = pdm[i] / atr[i] * 100
            mdi[i] = mdm[i] / atr[i] * 100
    
    dx = np.zeros(n)
    for i in range(period, n):
        s = pdi[i] + mdi[i]
        if s > 1e-10:
            dx[i] = abs(pdi[i] - mdi[i]) / s * 100
    
    adx = np.zeros(n)
    # 初始ADX: period到2*period-1的DX均值
    start = 2 * period
    if start < n:
        adx[start-1] = np.mean(dx[period:start])
        for i in range(start, n):
            adx[i] = (adx[i-1] * (period - 1) + dx[i]) / period
    
    return adx, pdi, mdi, dx


def make_adx_features(base, h, l, c, period, encoding):
    """
    在35维基础上追加ADX特征.
    encoding:
      'adx_only'     : [35]=ADX单维
      'adx_di_spread': [35]=ADX, [36]=+DI, [37]=-DI (3维)
      'dx_only'      : [35]=DX单维
      'adx_pctlr'    : [35]=ADX percentile rank (0-100, 20根滚动)
    """
    n = len(c)
    adx, pdi, mdi, dx = calc_adx(h, l, c, period)
    
    if encoding == 'adx_only':
        f = np.zeros((n, N_BASE + 1))
        f[:, :N_BASE] = base[:, :N_BASE]
        f[:, N_BASE] = adx
        return f
    
    elif encoding == 'adx_di_spread':
        f = np.zeros((n, N_BASE + 3))
        f[:, :N_BASE] = base[:, :N_BASE]
        f[:, N_BASE] = adx
        f[:, N_BASE+1] = pdi
        f[:, N_BASE+2] = mdi
        return f
    
    elif encoding == 'dx_only':
        f = np.zeros((n, N_BASE + 1))
        f[:, :N_BASE] = base[:, :N_BASE]
        f[:, N_BASE] = dx
        return f
    
    elif encoding == 'adx_pctlr':
        f = np.zeros((n, N_BASE + 1))
        f[:, :N_BASE] = base[:, :N_BASE]
        # 20根滚动percentile rank
        pctlr = np.zeros(n)
        for i in range(20, n):
            window = adx[i-20:i+1]
            pctlr[i] = (np.sum(window < adx[i]) / 20.0) * 100
        f[:, N_BASE] = pctlr
        return f
    
    return None


def make_labels(bars):
    n = len(bars['ts'])
    if n < FUTURE_BARS + 50: return None
    c = np.array(bars['c'], dtype=np.float64)
    labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - FUTURE_BARS, SAMPLE_STRIDE):
        fl = (c[i + FUTURE_BARS] / c[i] - 1) * 100 - FEE_PCT
        fs = (1 - c[i + FUTURE_BARS] / c[i]) * 100 - FEE_PCT
        if fl > MIN_EDGE and fl > fs: labels[i] = 0
        elif fs > MIN_EDGE and fs > fl: labels[i] = 1
        else: labels[i] = 2
    return labels


def extract_samples(bars, s_ts, e_ts, period, encoding):
    ts = np.array(bars['ts'], int); n = len(ts)
    if n < 200: return None, None
    mask = (ts >= s_ts) & (ts < e_ts)
    if mask.sum() < 100: return None, None
    period_bars = {k: [bars[k][i] for i in range(n) if mask[i]] for k in ['o','h','l','c','v']}
    period_bars['ts'] = [bars['ts'][i] for i in range(n) if mask[i]]
    
    cc = np.array(period_bars['c'], float)
    hh = np.array(period_bars['h'], float)
    ll = np.array(period_bars['l'], float)
    vv = np.array(period_bars['v'], float)
    tts = np.array(period_bars['ts'], int)
    oo = np.array(period_bars['o'], float)
    
    base = extract_ml_features_aligned(tts, oo, hh, ll, cc, vv)
    if base is None: return None, None
    
    feat = make_adx_features(base, hh, ll, cc, period, encoding)
    lab = make_labels(period_bars)
    if feat is None or lab is None: return None, None
    
    X, y = [], []
    for i in range(50, feat.shape[0]-FUTURE_BARS, SAMPLE_STRIDE):
        if lab[i] >= 0:
            X.append(feat[i]); y.append(lab[i])
    if not X: return None, None
    return np.array(X), np.array(y)


def backtest_oos_single(c, h, l, feat, ap, booster, start, end, sym):
    """单币OOS回测, 对齐生产逻辑"""
    trades = []
    n = len(c)
    if n < 80 or len(feat) != n: return trades
    
    sl_mult = 7.0  # 默认
    for t in range(start, end):
        if t >= n: break
        p = booster.predict(feat[t:t+1], raw_score=False)
        if len(p[0]) != 3: continue
        lp, sp, hp = p[0]
        
        # 阈值判断
        is_long = (lp > 0.50) and (hp < 0.90)
        is_short = (sp > 0.50) and (hp < 0.90)
        
        if not is_long and not is_short: continue
        
        atr_pct = ap[t] if t < len(ap) else 0
        if atr_pct < 0.08: continue
        
        # SL/TP
        sl = min(max(atr_pct * sl_mult, SL_FLOOR), SL_CAP)
        tp = sl * 1.5
        
        direction = 'long' if is_long else 'short'
        entry = c[t]
        
        # 模拟持仓
        exited = False
        for j in range(t+1, min(t + MAX_HOLD + 1, n)):
            ch = c[j]
            if direction == 'long':
                pnl_pct = (ch / entry - 1) * 100
                if pnl_pct >= tp: trades.append((sym, t, pnl_pct - FEE_PCT)); exited = True; break
                if pnl_pct <= -sl: trades.append((sym, t, pnl_pct - FEE_PCT)); exited = True; break
            else:
                pnl_pct = (1 - ch / entry) * 100
                if pnl_pct >= tp: trades.append((sym, t, pnl_pct - FEE_PCT)); exited = True; break
                if pnl_pct <= -sl: trades.append((sym, t, pnl_pct - FEE_PCT)); exited = True; break
        
        if not exited:
            j = min(t + MAX_HOLD, n - 1)
            ch = c[j]
            pnl_pct = ((ch / entry - 1) * 100) if direction == 'long' else ((1 - ch / entry) * 100)
            trades.append((sym, t, pnl_pct - FEE_PCT))
    
    return trades


def run_fold(d, symbols, train_s, train_e, test_s, test_e, period, encoding, reg_level):
    """Walk-Forward单fold"""
    Xtr, ytr = [], []
    with ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(extract_samples, d[s], train_s, train_e, period, encoding): s for s in symbols}
        for fu in as_completed(futs):
            X, y = fu.result()
            if X is not None: Xtr.append(X); ytr.append(y)
    if not Xtr: return None
    Xtr = np.vstack(Xtr); ytr = np.concatenate(ytr)
    if len(Xtr) > MAX_TRAIN_SAMPLES:
        idx = np.random.RandomState(RANDOM_SEED).permutation(len(Xtr))[:MAX_TRAIN_SAMPLES]
        Xtr, ytr = Xtr[idx], ytr[idx]
    
    counts = np.bincount(ytr, minlength=3)
    cw = {int(i): len(ytr)/(3*c) for i, c in enumerate(counts)}
    
    if reg_level == 'strong':
        params = dict(objective='multiclass', num_class=3, n_estimators=2400,
                      learning_rate=0.03, num_leaves=31, min_child_samples=50,
                      subsample=0.8, colsample_bytree=0.8, reg_alpha=1.0, reg_lambda=1.0,
                      random_state=RANDOM_SEED, n_jobs=-1, verbose=-1, class_weight=cw)
    else:
        params = dict(objective='multiclass', num_class=3, n_estimators=2400,
                      learning_rate=0.05, num_leaves=127, min_child_samples=20,
                      subsample=0.8, colsample_bytree=0.8, reg_alpha=0.5, reg_lambda=0.5,
                      random_state=RANDOM_SEED, n_jobs=-1, verbose=-1, class_weight=cw)
    
    model = lgb.LGBMClassifier(**params)
    model.fit(Xtr, ytr)
    booster = model.booster_
    
    # OOS评估
    all_pnl = []
    for sym in symbols:
        bars = d[sym]; ts = np.array(bars['ts'], int); n = len(ts)
        if n < 200: continue
        mask = (ts >= test_s) & (ts < test_e)
        vi = np.where(mask)[0]
        if len(vi) < 80: continue
        ss, ee = vi[0], vi[-1]+1
        cl = np.array(bars['c'], float)[ss:ee]
        hh = np.array(bars['h'], float)[ss:ee]
        ll = np.array(bars['l'], float)[ss:ee]
        vv = np.array(bars['v'], float)[ss:ee]
        
        cc = np.array(bars['c'], float)[ss:ee]
        h2 = np.array(bars['h'], float)[ss:ee]
        l2 = np.array(bars['l'], float)[ss:ee]
        v2 = np.array(bars['v'], float)[ss:ee]
        t2 = np.array(bars['ts'], int)[ss:ee]
        o2 = np.array(bars['o'], float)[ss:ee]
        
        base = extract_ml_features_aligned(t2, o2, h2, l2, cc, v2)
        if base is None: continue
        feat = make_adx_features(base, h2, l2, cc, period, encoding)
        if feat is None: continue
        
        ap = np.zeros(len(cc))
        if len(cc) > 15:
            tr = np.zeros(len(cc))
            tr[1:] = np.maximum.reduce([h2[1:]-l2[1:], np.abs(h2[1:]-cc[:-1]), np.abs(l2[1:]-cc[:-1])])
            atr = np.sum(tr[1:15]) / 14.0
            ap[14] = atr / cc[14] * 100 if cc[14] > 0 else 0
            for i in range(15, len(cc)):
                atr = (atr * 13 + tr[i]) / 14
                ap[i] = atr / cc[i] * 100 if cc[i] > 0 else 0
        
        trs = backtest_oos_single(cl, h2, l2, feat, ap, booster, 0, len(cl), sym)
        all_pnl.extend([t[2] for t in trs])
    
    nt = len(all_pnl)
    if nt == 0: return None
    w = [p for p in all_pnl if p > 0]; lo = [p for p in all_pnl if p < 0]
    pf = abs(sum(w)/sum(lo)) if lo and sum(lo) != 0 else 9.9
    wr = len(w)/nt*100
    return dict(nt=nt, pf=pf, wr=wr)


def main():
    print("="*70)
    print("[严谨] ADX 全参数扫描 - 多维度系统实验")
    print("="*70)
    
    d = json.load(open(CACHE_5M, encoding='utf-8'))['candles']
    symbols = list(d.keys())
    g_start = min(int(c['ts'][0]) for c in d.values() if c['ts'])
    D = 86400000
    
    folds = [
        ('Fold1', g_start+0*D,  g_start+40*D, g_start+40*D, g_start+50*D),
        ('Fold2', g_start+10*D, g_start+50*D, g_start+50*D, g_start+60*D),
    ]
    
    periods = [7, 10, 14, 21, 28]
    encodings = ['adx_only', 'adx_di_spread', 'dx_only', 'adx_pctlr']
    reg_levels = ['weak', 'strong']
    
    total = len(periods) * len(encodings) * len(reg_levels) * len(folds)
    print(f"\n实验矩阵: {len(periods)}周期 × {len(encodings)}编码 × {len(reg_levels)}正则 × {len(folds)}folds = {total}组")
    print(f"对照(生产35维): PF=1.296, WR=54.5%, 日均2640笔\n")
    
    results = []
    done = 0
    
    for period in periods:
        for encoding in encodings:
            for reg_level in reg_levels:
                fold_results = []
                for name, tr_s, tr_e, te_s, te_e in folds:
                    done += 1
                    sys.stdout.write(f"\r[{done}/{total}] period={period} enc={encoding} reg={reg_level} {name}...")
                    sys.stdout.flush()
                    
                    r = run_fold(d, symbols, tr_s, tr_e, te_s, te_e, period, encoding, reg_level)
                    if r: fold_results.append(r)
                
                if fold_results:
                    avg_pf = np.mean([r['pf'] for r in fold_results])
                    avg_wr = np.mean([r['wr'] for r in fold_results])
                    avg_nt = np.mean([r['nt'] for r in fold_results])
                    avg_daily = avg_nt / 10  # 10天OOS
                    
                    results.append(dict(
                        period=period, encoding=encoding, reg=reg_level,
                        pf=avg_pf, wr=avg_wr, daily=avg_daily, nt=avg_nt
                    ))
    
    # 排序输出
    results.sort(key=lambda x: -x['pf'])
    
    print("\n\n" + "="*70)
    print("=== 结果排序 (PF降序) ===")
    print("="*70)
    print(f"{'周期':>4} {'编码':<16} {'正则':<6} {'PF':>6} {'WR':>6} {'日均':>6} {'信号量':>8}")
    print("-"*70)
    
    for r in results:
        flag = " ★" if r['pf'] > 1.296 else ""
        print(f"{r['period']:>4} {r['encoding']:<16} {r['reg']:<6} {r['pf']:>6.3f} {r['wr']:>5.1f}% {r['daily']:>6.0f} {r['nt']:>8.0f}{flag}")
    
    # 最佳
    best = results[0] if results else None
    if best:
        print(f"\n最佳: period={best['period']} enc={best['encoding']} reg={best['reg']}")
        print(f"  PF={best['pf']:.3f} WR={best['wr']:.1f}% 日均={best['daily']:.0f}笔")
        print(f"  对照: PF=1.296 WR=54.5% 日均=2640笔")
        
        if best['pf'] > 1.296:
            print(f"\n✓ ADX在 period={best['period']}+{best['encoding']}+{best['reg']} 下PF提升 {(best['pf']/1.296-1)*100:.1f}%")
        else:
            print(f"\n✗ 所有配置PF均<1.296, ADX在当前数据/模型下无法提升")
    
    # 信号量分析
    print(f"\n=== 信号量分析 ===")
    for r in results:
        ratio = r['daily'] / 2640
        if ratio > 3:
            print(f"  period={r['period']} enc={r['encoding']}: 日均{r['daily']:.0f} = {ratio:.1f}x对照 (爆炸)")
        elif r['pf'] > 1.2:
            print(f"  period={r['period']} enc={r['encoding']}: 日均{r['daily']:.0f} = {ratio:.1f}x对照 PF={r['pf']:.3f} (可控)")
    
    # 保存
    out_path = os.path.join(OUT_DIR, 'adx_sweep_results.json')
    with open(out_path, 'w') as f:
        json.dump({'results': results, 'baseline': {'pf': 1.296, 'wr': 54.5, 'daily': 2640}}, f, indent=2)
    print(f"\n保存: {out_path}")


if __name__ == '__main__':
    main()
