# -*- coding: utf-8 -*-
"""
[实验] 特征工程: 在原始35维基础上追加 ADX(趋势强度) + 量价背离(price-volume divergence)
目标: 验证"加特征"能否提升 WR / 减少底部追空, 不删原有特征(35->37维)
完全隔离: 不修改 feat_align.py / ml_train_v6.py, 模型写 model_v6_feat37.*
回测OOS口径对齐 ml_train_v6.backtest_oos
"""
import json, os, gc
import numpy as np
import lightgbm as lgb
from feat_align import extract_ml_features_aligned
from sklearn.metrics import classification_report
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
OUT_DIR = os.path.join(BASE, 'ml_v6_results')
OUTPUT_MODEL = os.path.join(OUT_DIR, 'model_v6_feat37.json')
OUTPUT_TXT = os.path.join(OUT_DIR, 'model_v6_feat37.txt')
MODEL_WF = os.path.join(OUT_DIR, 'model_v6_wf_feat37.txt')
OUTPUT_SYMS = os.path.join(OUT_DIR, 'symbols_v6_full_feat37.json')
OUTPUT_SYMS_JSON = os.path.join(OUT_DIR, 'symbols_v6_feat37.json')
OUTPUT_THRESH = os.path.join(OUT_DIR, 'thresholds_go_feat37.json')

TRAIN_DAYS = 40
VAL_DAYS = 10
FUTURE_BARS = 12
FEE_PCT = 0.08          # 与生产一致(0.08), 仅验证"加特征"本身的增量, 不混入FEE改动
MIN_EDGE = 0.4          # 与生产一致
MIN_ATR = 0.08
SAMPLE_STRIDE = 3
RANDOM_SEED = 42
MAX_TRAIN_SAMPLES = 800000
MAX_VAL_SAMPLES = 100000

# ============ 新增特征 (在35维之后追加) ============
N_BASE = 35
N_NEW = 2               # [35]=ADX, [36]=量价背离
N_FEAT = N_BASE + N_NEW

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

def append_new_features(base, c, h, l, v):
    """base: (n,35) 原特征. 返回 (n,37)."""
    n = len(c)
    f = np.zeros((n, N_FEAT))
    f[:, :N_BASE] = base
    # --- [35] ADX(14): 趋势强度, 区分真趋势 vs 噪声偏离 ---
    # +DI/-DI 基于 smoothed TR/DM
    up = np.zeros(n); dn = np.zeros(n)
    up[1:] = np.maximum(h[1:]-h[:-1], 0.0)
    dn[1:] = np.maximum(l[:-1]-l[1:], 0.0)
    tr = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    tr = np.concatenate([[0.0], tr])
    # Wilder smoothing
    pdm = np.zeros(n); mdm = np.zeros(n); atr = np.zeros(n)
    for i in range(1, n):
        pdm[i] = up[i] if up[i] > dn[i] else 0.0
        mdm[i] = dn[i] if dn[i] > up[i] else 0.0
        atr[i] = (atr[i-1]*(13) + tr[i]) / 14 if i > 1 else tr[i]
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
        if i == 14:
            adx[i] = np.mean(dx[1:15])
        else:
            adx[i] = (adx[i-1]*13 + dx[i])/14
    f[:, 35] = adx
    # --- [36] 量价背离: 价格创N根新高但量未创新高 -> 顶部衰竭; 反之为底部背离 ---
    # 用 rolling: 价格位置(0~100) vs 量位置(0~100), 差值为背离度
    N = 20
    if n >= N:
        cmin = np.minimum.accumulate(np.concatenate([[c[0]], c]))
        cmax = np.maximum.accumulate(np.concatenate([[c[0]], c]))
        vmin = np.minimum.accumulate(np.concatenate([[v[0]], v]))
        vmax = np.maximum.accumulate(np.concatenate([[v[0]], v]))
        price_pos = np.zeros(n)
        vol_pos = np.zeros(n)
        for i in range(1, n):
            lo = max(0, i-N)
            rng_c = c[i] - c[lo:N+i].min()
            rng_cw = c[lo:N+i].max() - c[lo:N+i].min()
            price_pos[i] = rng_c/rng_cw*100 if rng_cw > 0 else 50
            rng_v = v[i] - v[lo:N+i].min()
            rng_vw = v[lo:N+i].max() - v[lo:N+i].min()
            vol_pos[i] = rng_v/rng_vw*100 if rng_vw > 0 else 50
        f[:, 36] = price_pos - vol_pos   # >0: 价强量弱(顶背离); <0: 价弱量强(底背离)
    else:
        f[:, 36] = 0.0
    return f

def feat37(c):
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    cc = np.array(c['c'], float); v = np.array(c['v'], float)
    base = extract_ml_features_aligned(ts, o, h, l, cc, v)
    if base is None: return None
    base = base[:, :N_BASE]   # 严格取35, 与生产对齐
    f = append_new_features(base, cc, h, l, v)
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

# [对齐生产] 直接复用 ml_train_v6.backtest_oos, 保证与生产35维模型完全同口径
from ml_train_v6 import backtest_oos as _prod_backtest_oos
def backtest_oos(cl, h, l, feat, ap, pred_fn, s, e, sym):
    return _prod_backtest_oos(cl, h, l, feat, ap, pred_fn, s, e, sym)

def main():
    print("="*60); print("实验: 35维 + ADX + 量价背离 (37维)"); print("="*60)
    with open(CACHE_5M, encoding='utf-8') as f:
        candles = json.load(f)['candles']
    print(f"  5m: {len(candles)}币")
    all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[])) > 100]
    g_start = min(all_ts)
    train_end = g_start + TRAIN_DAYS*86400000
    val_end = train_end + VAL_DAYS*86400000
    w1 = (train_end, val_end)
    w2 = (val_end, val_end + 10*86400000)  # OOS [50d,60d)

    # 训练集提取
    print("\n[2/7] 提取训练样本(37维)...")
    Xtr, ytr = [], []
    def extract(sym):
        bars = candles[sym]; ts = np.array(bars['ts']); n = len(ts)
        if n < 200: return None, None
        mask = ts < train_end
        if mask.sum() < 100: return None, None
        period = {k: (np.array(bars[k], float) if k!='ts' else bars[k]) for k in ['o','h','l','c','v']}
        period['ts'] = bars['ts']
        period['ts'] = [bars['ts'][i] for i in range(n) if mask[i]]
        for kk in ['o','h','l','c','v']:
            period[kk] = [bars[kk][i] for i in range(n) if mask[i]]
        feat = feat37(period)
        lab = make_labels(period)
        if feat is None or lab is None: return None, None
        X, y = [], []
        for i in range(50, feat.shape[0]-FUTURE_BARS, SAMPLE_STRIDE):
            if lab[i] >= 0:
                X.append(feat[i]); y.append(lab[i])
        return (np.array(X) if X else None, np.array(y) if y else None)
    with ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(extract, s): s for s in candles}
        for fu in as_completed(futs):
            X, y = fu.result()
            if X is not None and len(X):
                Xtr.append(X); ytr.append(y)
    Xtr = np.vstack(Xtr); ytr = np.concatenate(ytr)
    if len(Xtr) > MAX_TRAIN_SAMPLES:
        idx = np.random.RandomState(RANDOM_SEED).permutation(len(Xtr))[:MAX_TRAIN_SAMPLES]
        Xtr, ytr = Xtr[idx], ytr[idx]
    print(f"  训练集: {Xtr.shape[0]}样本, {Xtr.shape[1]}维")

    # 验证集
    print("\n[3/7] 提取验证样本...")
    Xva, yva = [], []
    def extract_val(sym):
        bars = candles[sym]; ts = np.array(bars['ts']); n = len(ts)
        if n < 200: return None, None
        mask = (ts >= train_end) & (ts < val_end)
        if mask.sum() < 100: return None, None
        period = {k: [bars[k][i] for i in range(n) if mask[i]] for k in ['o','h','l','c','v']}
        period['ts'] = [bars['ts'][i] for i in range(n) if mask[i]]
        feat = feat37(period); lab = make_labels(period)
        if feat is None or lab is None: return None, None
        X, y = [], []
        for i in range(50, feat.shape[0]-FUTURE_BARS, SAMPLE_STRIDE):
            if lab[i] >= 0: X.append(feat[i]); y.append(lab[i])
        return (np.array(X) if X else None, np.array(y) if y else None)
    with ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(extract_val, s): s for s in candles}
        for fu in as_completed(futs):
            X, y = fu.result()
            if X is not None and len(X):
                Xva.append(X); yva.append(y)
    Xva = np.vstack(Xva); yva = np.concatenate(yva)
    if len(Xva) > MAX_VAL_SAMPLES:
        idx = np.random.RandomState(RANDOM_SEED).permutation(len(Xva))[:MAX_VAL_SAMPLES]
        Xva, yva = Xva[idx], yva[idx]
    print(f"  验证集: {Xva.shape[0]}样本")

    counts = np.bincount(ytr, minlength=3)
    class_weight = {int(i): len(ytr)/(3*c) for i, c in enumerate(counts)}
    print(f"  类别权重: {class_weight}")
    params = dict(objective='multiclass', num_class=3, n_estimators=2400, learning_rate=0.03,
                  num_leaves=63, min_child_samples=20, subsample=0.8, colsample_bytree=0.8,
                  reg_alpha=0.5, reg_lambda=0.5, class_weight=class_weight,
                  random_state=RANDOM_SEED, n_jobs=-1, verbose=-1)
    print("\n[4/7] 训练LightGBM(37维)...")
    model = lgb.LGBMClassifier(**params)
    model.fit(Xtr, ytr, eval_set=[(Xva, yva)], callbacks=[lgb.early_stopping(50), lgb.log_evaluation(0)])
    booster = model.booster_
    booster.save_model(OUTPUT_TXT)
    print(f"  树数: {booster.num_trees()}")

    # OOS评估
    print("\n[5/7] OOS评估...")
    wf = json.load(open(os.path.join(OUT_DIR, 'symbols_v6_wf.json'), encoding='utf-8'))['pf14']
    all_t = []; wins = 0; gw = 0.0; gl = 0.0
    for sym in wf:
        bars = candles[sym]; ts = np.array(bars['ts'], int); n = len(ts)
        if n < 200: continue
        for (s, e) in (w1, w2):
            mask = (ts >= s) & (ts < e); vi = np.where(mask)[0]
            if len(vi) < 80: continue
            ss, ee = vi[0], vi[-1]+1
            cl = np.array(bars['c'], float)[ss:ee]; h = np.array(bars['h'], float)[ss:ee]
            l = np.array(bars['l'], float)[ss:ee]; v = np.array(bars['v'], float)[ss:ee]
            period = {'ts': bars['ts'][ss:ee], 'o': bars['o'][ss:ee], 'h': h, 'l': l, 'c': cl, 'v': v}
            feat = feat37(period)
            if feat is None: continue
            ap = atr_pct_series(h, l, cl, 14)
            for t in backtest_oos(cl, h, l, feat, ap, lambda f: booster.predict(f, raw_score=False), 0, len(cl), sym):
                p = t[2]; all_t.append(p)
                if p > 0: wins += 1; gw += p
                elif p < 0: gl += -p
    nt = len(all_t); pf = (gw/gl) if gl > 0 else 9.9
    print(f"  OOS(40-60d) 币数={len(wf)} 笔数={nt} 日均={nt/20:.0f} PF={pf:.3f} WR={wins/nt*100:.1f}%")

    # 导出
    export = {
        'version': 'exp_feat37', 'description': '35维+ADX+量价背离 实验',
        'signal_source': 'ml_v6', 'feature_count': N_FEAT,
        'feature_names': [f'f{i}' for i in range(N_FEAT)],
        'num_class': 3, 'class_names': ['LONG','SHORT','HOLD'],
        'tree_count': booster.num_trees(), 'trees': None,
        'platt_A': [1.0,1.0,1.0], 'platt_B': [0.0,0.0,0.0],
        'best_thresholds': {'long':0.5,'short':0.5,'hold':0.9},
        'params': {'future_bars':FUTURE_BARS,'fee_pct':FEE_PCT,'min_edge':MIN_EDGE,'min_atr':MIN_ATR,'sample_stride':SAMPLE_STRIDE}
    }
    with open(OUTPUT_MODEL, 'w', encoding='utf-8') as f:
        json.dump(export, f, ensure_ascii=False)
    # 象征性导出 symbols (沿用原 WF 筛选逻辑过严, 仅占位)
    json.dump({'pf14': []}, open(OUTPUT_SYMS_JSON, 'w', encoding='utf-8'))
    print(f"\n[完成] 模型: {OUTPUT_TXT}")
    print(f"  对照生产(35维): PF=1.296 WR=54.5% 日均2640")

if __name__ == '__main__':
    main()
