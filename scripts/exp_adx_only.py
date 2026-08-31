# -*- coding: utf-8 -*-
"""
[实验方案2] 只加 ADX(单维) + 加强正则 + Walk-Forward 验证
目标: 验证"仅ADX单特征"是否真能提升泛化(不过拟合)
完全隔离: 不修改任何项目文件, 模型写 model_v6_adxonly.*
Walk-Forward: 训练[0,40d)->测[40,50d); 滑窗[10,50d)->测[50,60d)
"""
import json, os
import numpy as np
import lightgbm as lgb
from feat_align import extract_ml_features_aligned
from ml_train_v6 import backtest_oos
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
OUT_DIR = os.path.join(BASE, 'ml_v6_results')
OUTPUT_TXT = os.path.join(OUT_DIR, 'model_v6_adxonly.txt')

TRAIN_DAYS = 40
FUTURE_BARS = 12
FEE_PCT = 0.08
MIN_EDGE = 0.4
SAMPLE_STRIDE = 3
RANDOM_SEED = 42
MAX_TRAIN_SAMPLES = 800000

N_BASE = 35
N_FEAT = N_BASE + 1   # 仅 [35]=ADX

def ema_series(c, p):
    n = len(c); out = np.zeros(n)
    if n < p: return out
    k = 2.0/(p+1); ema = np.mean(c[:p]); out[p-1] = ema
    for i in range(p, n):
        ema = c[i]*k + ema*(1-k); out[i] = ema
    return out

def atr_pct_series(h, l, c, p=14):
    n = len(c); out = np.zeros(n)
    if n <= p: return out
    tr = np.zeros(n)
    tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    atr = np.sum(tr[1:p+1])/p
    out[p] = atr/c[p]*100 if c[p]>0 else 0
    for i in range(p+1, n):
        atr = (atr*(p-1)+tr[i])/p
        out[i] = atr/c[i]*100 if c[i]>0 else 0
    return out

def feat36(c):
    """35维基础 + ADX(单维) = 36维"""
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    cc = np.array(c['c'], float); v = np.array(c['v'], float)
    # 确保是 numpy array (extract_samples 传入的是 list)
    h = np.asarray(h, float); l = np.asarray(l, float); cc = np.asarray(cc, float)
    base = extract_ml_features_aligned(ts, o, h, l, cc, v)
    if base is None: return None
    base = base[:, :N_BASE]
    f = np.zeros((n, N_FEAT))
    f[:, :N_BASE] = base
    # --- ADX(14) ---
    up = np.zeros(n); dn = np.zeros(n)
    up[1:] = np.maximum(h[1:]-h[:-1], 0.0)
    dn[1:] = np.maximum(l[:-1]-l[1:], 0.0)
    tr = np.concatenate([[0.0], np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-cc[:-1]), np.abs(l[1:]-cc[:-1])])])
    pdm = np.zeros(n); mdm = np.zeros(n); atr = np.zeros(n)
    for i in range(1, n):
        pdm[i] = up[i] if up[i] > dn[i] else 0.0
        mdm[i] = dn[i] if dn[i] > up[i] else 0.0
        atr[i] = (atr[i-1]*13 + tr[i])/14 if i > 1 else tr[i]
    pdi = np.zeros(n); mdi = np.zeros(n)
    for i in range(1, n):
        if atr[i] > 0:
            pdi[i] = pdm[i]/atr[i]*100
            mdi[i] = mdm[i]/atr[i]*100
    dx = np.zeros(n)
    for i in range(1, n):
        s = pdi[i]+mdi[i]
        if s > 0: dx[i] = abs(pdi[i]-mdi[i])/s*100
    adx = np.zeros(n)
    for i in range(14, n):
        adx[i] = np.mean(dx[max(0,i-13):i+1]) if i == 14 else (adx[i-1]*13+dx[i])/14
    f[:, N_BASE] = adx
    return f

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

def extract_samples(bars, s_ts, e_ts):
    ts = np.array(bars['ts'], int); n = len(ts)
    if n < 200: return None, None
    mask = (ts >= s_ts) & (ts < e_ts)
    if mask.sum() < 100: return None, None
    period = {k: [bars[k][i] for i in range(n) if mask[i]] for k in ['o','h','l','c','v']}
    period['ts'] = [bars['ts'][i] for i in range(n) if mask[i]]
    feat = feat36(period)
    lab = make_labels(period)
    if feat is None or lab is None: return None, None
    X, y = [], []
    for i in range(50, feat.shape[0]-FUTURE_BARS, SAMPLE_STRIDE):
        if lab[i] >= 0:
            X.append(feat[i]); y.append(lab[i])
    if not X: return None, None
    return np.array(X), np.array(y)

def wf_oos(d, symbols, train_s, train_e, test_s, test_e, params):
    Xtr, ytr = [], []
    with ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(extract_samples, d[s], train_s, train_e): s for s in symbols}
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
    p = dict(params); p['class_weight'] = cw
    model = lgb.LGBMClassifier(**p)
    model.fit(Xtr, ytr)
    booster = model.booster_
    # 测试集评估(复用生产 backtest_oos)
    all_t = []; wins = 0; gw = 0.0; gl = 0.0
    for sym in symbols:
        bars = d[sym]; ts = np.array(bars['ts'], int); n = len(ts)
        if n < 200: continue
        mask = (ts >= test_s) & (ts < test_e); vi = np.where(mask)[0]
        if len(vi) < 80: continue
        ss, ee = vi[0], vi[-1]+1
        cl = np.array(bars['c'], float)[ss:ee]; h = np.array(bars['h'], float)[ss:ee]
        l = np.array(bars['l'], float)[ss:ee]; v = np.array(bars['v'], float)[ss:ee]
        period = {'ts': bars['ts'][ss:ee], 'o': bars['o'][ss:ee], 'h': h, 'l': l, 'c': cl, 'v': v}
        feat = feat36(period)
        if feat is None: continue
        ap = atr_pct_series(h, l, cl, 14)
        for t in backtest_oos(cl, h, l, feat, ap, lambda f: booster.predict(f, raw_score=False), 0, len(cl), sym):
            pnl = t[2]; all_t.append(pnl)
            if pnl > 0: wins += 1; gw += pnl
            elif pnl < 0: gl += -pnl
    nt = len(all_t)
    if nt == 0: return None
    pf = (gw/gl) if gl > 0 else 9.9
    return dict(nt=nt, pf=pf, wr=wins/nt*100)

def main():
    print("="*60); print("实验方案2: 35维+ADX(单维) + 加强正则 + Walk-Forward"); print("="*60)
    d = json.load(open(CACHE_5M, encoding='utf-8'))['candles']
    symbols = list(d.keys())
    g_start = min(int(c['ts'][0]) for c in d.values() if c['ts'])
    D = 86400000
    # Walk-Forward 两段
    folds = [
        ('Fold1', g_start+0*D,  g_start+40*D, g_start+40*D, g_start+50*D),
        ('Fold2', g_start+10*D, g_start+50*D, g_start+50*D, g_start+60*D),
    ]
    # 加强正则: num_leaves 降 63->31, min_child_samples 升 20->50
    params = dict(objective='multiclass', num_class=3, n_estimators=2400,
                  learning_rate=0.03, num_leaves=31, min_child_samples=50,
                  subsample=0.8, colsample_bytree=0.8, reg_alpha=1.0, reg_lambda=1.0,
                  random_state=RANDOM_SEED, n_jobs=-1, verbose=-1)
    results = []
    for name, tr_s, tr_e, te_s, te_e in folds:
        print(f"\n[{name}] 训练[{tr_s//D}-{tr_e//D}d) 测试[{te_s//D}-{te_e//D}d)")
        r = wf_oos(d, symbols, tr_s, tr_e, te_s, te_e, params)
        if r:
            print(f"  {name}: 笔数={r['nt']} 日均={r['nt']/10:.0f} PF={r['pf']:.3f} WR={r['wr']:.1f}%")
            results.append(r)
    if results:
        avg_pf = np.mean([r['pf'] for r in results])
        avg_wr = np.mean([r['wr'] for r in results])
        avg_daily = np.mean([r['nt']/10 for r in results])
        print(f"\n=== Walk-Forward 平均(2段) ===")
        print(f"  日均={avg_daily:.0f} PF={avg_pf:.3f} WR={avg_wr:.1f}%")
        print(f"  对照生产(35维单次OOS): 日均=2640 PF=1.296 WR=54.5%")

if __name__ == '__main__':
    main()
