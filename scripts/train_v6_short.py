# -*- coding: utf-8 -*-
"""
ML训练流水线 v3 - 快速版
跳过Platt校准,直接导出; OOS评估采样10万样本
"""
import json
import os
import gc
import numpy as np
import pandas as pd
import lightgbm as lgb
from sklearn.model_selection import KFold
from sklearn.metrics import classification_report
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
CACHE_1H = os.path.join(BASE, '.cache_4h_v.json')
OUT_DIR = os.path.join(BASE, 'ml_v6_short_results')
os.makedirs(OUT_DIR, exist_ok=True)
OUTPUT_MODEL = os.path.join(BASE, 'ml_v6_short_results', 'model_v6_short.json')
OUTPUT_TXT = os.path.join(BASE, 'ml_v6_short_results', 'model_v6_short.txt')

FUTURE_BARS = 4   # 20min (短线: 原v6是12=60min)
TRAIN_DAYS = 50
VAL_DAYS = 10
FEE_PCT = 0.08
MIN_EDGE = 0.25
MIN_ATR = 0.08
SAMPLE_STRIDE = 3
RANDOM_SEED = 42
MAX_TRAIN_SAMPLES = 800000
MAX_VAL_SAMPLES = 100000

np.random.seed(RANDOM_SEED)

def ema(s, p):
    k = 2.0 / (p + 1)
    r = np.zeros_like(s, dtype=np.float64)
    if len(s) == 0: return r
    r[0] = s[0]
    for i in range(1, len(s)):
        r[i] = s[i] * k + r[i-1] * (1 - k)
    return r

def rsi(c, p=14):
    n = len(c)
    r = np.full(n, 50.0)
    if n < p + 1: return r
    ag, al = 0.0, 0.0
    for i in range(1, p + 1):
        d = c[i] - c[i-1]
        if d > 0: ag += d
        else: al -= d
    ag /= p; al /= p
    if al == 0: r[p] = 100.0
    else: r[p] = 100 - 100 / (1 + ag / al)
    for i in range(p + 1, n):
        d = c[i] - c[i-1]
        g, l = (d, 0.0) if d > 0 else (0.0, -d)
        ag = (ag * (p-1) + g) / p
        al = (al * (p-1) + l) / p
        r[i] = 100.0 if al == 0 else 100 - 100 / (1 + ag / al)
    return r

def calc_atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n)
    a[p] = np.mean(tr[1:p+1])
    k = 2.0 / (p + 1)
    for i in range(p+1, n):
        a[i] = (a[i-1] * (p-1) + tr[i]) / p
    return np.where(c > 0, a / c * 100, 0)

def compute_features(bars):
    n = len(bars['ts'])
    if n < 80: return None
    c = np.array(bars['c'], dtype=np.float64)
    o = np.array(bars['o'], dtype=np.float64)
    h = np.array(bars['h'], dtype=np.float64)
    l = np.array(bars['l'], dtype=np.float64)

    e20 = ema(c, 20); e50 = ema(c, 50); e80 = ema(c, 80)
    rs = rsi(c, 14); ap = calc_atr_pct(h, l, c, 14)
    e12 = ema(c, 12); e26 = ema(c, 26)
    dif = e12 - e26; dea = ema(dif, 9)
    bb_mean = pd.Series(c).rolling(20).mean().fillna(c[0]).values
    bb_std = pd.Series(c).rolling(20).std().fillna(0).values

    feat = []
    feat.append(np.where(e20>0, (c-e20)/e20*100, 0))
    feat.append(np.where(e50>0, (c-e50)/e50*100, 0))
    feat.append(np.where(e80>0, (c-e80)/e80*100, 0))
    feat.append(np.where(e50>0, (e20-e50)/e50*100, 0))
    feat.append(np.where(e80>0, (e50-e80)/e80*100, 0))
    feat.append(rs); feat.append(ap)
    feat.append(dif); feat.append(dea); feat.append(2*(dif-dea))
    feat.append(np.where(bb_mean>0, 4*bb_std/bb_mean*100, 0))
    feat.append(np.where(bb_std>0, (c-(bb_mean-2*bb_std))/(4*bb_std)*100-50, 0))
    for p in [1,3,6,12,24,48]:
        ret = np.zeros(n)
        if p < n: ret[p:] = (c[p:]-c[:-p])/c[:-p]*100
        feat.append(ret)
    feat.append(np.where(c>0, (h-l)/c*100, 0))
    feat.append(np.where((h-l)>0, (c-o)/(h-l)*100, 0))
    for p in [5, 10, 20]:
        mom = np.zeros(n)
        if p < n: mom[p:] = (c[p:]-c[:-p])/c[:-p]*100
        feat.append(mom)
    for p in [10, 20, 40]:
        vol = pd.Series(c).pct_change().rolling(p).std().fillna(0).values * 100
        feat.append(vol)
    ts = np.array(bars['ts'])
    hours = np.array([(t / 1000 / 3600) % 24 for t in ts])
    feat.append(np.sin(2 * np.pi * hours / 24))
    feat.append(np.cos(2 * np.pi * hours / 24))

    X = np.column_stack(feat)
    X = np.nan_to_num(X, nan=0.0, posinf=0.0, neginf=0.0)
    
    # 补齐到35维对齐Go ml_feature.go
    n = X.shape[0]
    extra = np.zeros((n, 7))
    
    # f[29]: price_acceleration (二阶差分)
    if n >= 3:
        extra[2:, 1] = ((c[2:] - c[1:-1]) - (c[1:-1] - c[:-2])) * 100
    
    # f[30]: rsi_change (RSI变化)
    if n >= 5:
        extra[5:, 2] = rs[5:] - rs[:-5]
    
    # f[31]: short_long_vol_ratio (短长波动率比) - 向量化
    if n >= 40:
        short_rets = np.where(c[n-10:n-1] > 0, (c[n-9:n] - c[n-10:n-1]) / c[n-10:n-1], 0)
        long_rets = np.where(c[n-40:n-1] > 0, (c[n-39:n] - c[n-40:n-1]) / c[n-40:n-1], 0)
        sS = np.std(short_rets)
        lS = np.std(long_rets)
        extra[:, 3] = sS / lS if lS > 0 else 1.0
    
    # f[32]: upper_shadow (上影线比) - 向量化
    hl_range = h - l
    upper = h - np.maximum(c, o)
    upper = np.maximum(upper, 0)
    valid = hl_range > 0
    extra[valid, 4] = upper[valid] / hl_range[valid] * 100
    
    # f[33]: lower_shadow (下影线比) - 向量化
    lower = np.minimum(c, o) - l
    lower = np.maximum(lower, 0)
    extra[valid, 5] = lower[valid] / hl_range[valid] * 100
    
    # f[28]和f[34]需要volume数据,cache里没有,保持0
    
    X = np.hstack([X, extra])
    return X

def make_labels(bars):
    n = len(bars['ts'])
    if n < FUTURE_BARS + 50: return None
    c = np.array(bars['c'], dtype=np.float64)
    labels = np.full(n, -1, dtype=np.int32)  # -1=无效
    for i in range(50, n - FUTURE_BARS, SAMPLE_STRIDE):
        future_long = (c[i + FUTURE_BARS] / c[i] - 1) * 100 - FEE_PCT
        future_short = (1 - c[i + FUTURE_BARS] / c[i]) * 100 - FEE_PCT
        if future_long > MIN_EDGE and future_long > future_short:
            labels[i] = 0  # long
        elif future_short > MIN_EDGE and future_short > future_long:
            labels[i] = 1  # short
        else:
            labels[i] = -1  # 噪音,不参与训练
    return labels

def main():
    print("="*60)
    print("ML v3 快速训练")
    print("="*60)

    print("\n[1/6] 加载缓存...")
    with open(CACHE_5M, encoding='utf-8') as f:
        raw5m = json.load(f)
    candles5m = raw5m['candles']
    print(f"  5m: {len(candles5m)}币")

    all_ts = []
    for sym in candles5m:
        if len(candles5m[sym].get('ts', [])) > 100:
            all_ts.append(candles5m[sym]['ts'][0])
    g_start = min(all_ts)
    train_end = g_start + TRAIN_DAYS * 86400000
    val_end = train_end + VAL_DAYS * 86400000
    print(f"  Train: {pd.to_datetime(g_start, unit='ms')} -> {pd.to_datetime(train_end, unit='ms')}")
    print(f"  Val:   {pd.to_datetime(train_end, unit='ms')} -> {pd.to_datetime(val_end, unit='ms')}")

    print("\n[2/6] 提取训练样本...")
    X_train_list, y_train_list = [], []
    for idx, sym in enumerate(sorted(candles5m.keys())):
        bars = candles5m[sym]
        ts = np.array(bars['ts'])
        n = len(ts)
        if n < 200: continue
        mask = ts < train_end
        if mask.sum() < 100: continue
        period_bars = {k: np.array(v)[mask].tolist() for k, v in bars.items()}
        X_feat = compute_features(period_bars)
        if X_feat is None: continue
        atr_arr = X_feat[:, 6]
        if np.median(atr_arr[-100:]) < MIN_ATR: continue
        labels = make_labels(period_bars)
        if labels is None: continue
        X_train_list.append(X_feat)
        y_train_list.append(labels)
        if idx % 100 == 0: gc.collect()

    X_train = np.vstack(X_train_list)
    y_train = np.concatenate(y_train_list)

    # [2026-08-24 改2分类] 去掉噪音标签(-1),只保留long(0)/short(1)
    valid = y_train >= 0
    X_train = X_train[valid]
    y_train = y_train[valid]

    # long类过采样平衡buy/sell
    long_idx = np.where(y_train == 0)[0]
    short_idx = np.where(y_train == 1)[0]
    if len(long_idx) < len(short_idx):
        n_dup = len(short_idx) - len(long_idx)
        dup_idx = np.random.choice(long_idx, n_dup, replace=True)
        X_train = np.vstack([X_train, X_train[dup_idx]])
        y_train = np.concatenate([y_train, y_train[dup_idx]])
        print(f"  long过采样: +{n_dup} (buy{len(long_idx)}→卖{len(short_idx)})")
    elif len(short_idx) < len(long_idx):
        n_dup = len(long_idx) - len(short_idx)
        dup_idx = np.random.choice(short_idx, n_dup, replace=True)
        X_train = np.vstack([X_train, X_train[dup_idx]])
        y_train = np.concatenate([y_train, y_train[dup_idx]])
        print(f"  short过采样: +{n_dup}")

    # 训练样本过多时随机采样
    if len(X_train) > MAX_TRAIN_SAMPLES:
        idx = np.random.choice(len(X_train), MAX_TRAIN_SAMPLES, replace=False)
        X_train = X_train[idx]
        y_train = y_train[idx]

    feature_count = X_train.shape[1]
    print(f"  训练集: {X_train.shape[0]}样本, {feature_count}维特征")
    unique, counts = np.unique(y_train, return_counts=True)
    print(f"  类别: {dict(zip(['LONG','SHORT'], counts))}")

    print("\n[3/6] 提取验证样本...")
    X_val_list, y_val_list = [], []
    for idx, sym in enumerate(sorted(candles5m.keys())):
        bars = candles5m[sym]
        ts = np.array(bars['ts'])
        n = len(ts)
        if n < 200: continue
        mask = (ts >= train_end) & (ts < val_end)
        if mask.sum() < 50: continue
        period_bars = {k: np.array(v)[mask].tolist() for k, v in bars.items()}
        X_feat = compute_features(period_bars)
        if X_feat is None: continue
        labels = make_labels(period_bars)
        if labels is None: continue
        X_val_list.append(X_feat)
        y_val_list.append(labels)

    X_val = np.vstack(X_val_list)
    y_val = np.concatenate(y_val_list)
    # 去掉噪音标签(-1)
    valid_val = y_val >= 0
    X_val = X_val[valid_val]
    y_val = y_val[valid_val]
    if len(X_val) > MAX_VAL_SAMPLES:
        idx = np.random.choice(len(X_val), MAX_VAL_SAMPLES, replace=False)
        X_val = X_val[idx]
        y_val = y_val[idx]

    print(f"  验证集: {X_val.shape[0]}样本")

    print("\n[4/6] 训练LightGBM(2分类: LONG/SHORT)...")
    total = len(y_train)
    unique, counts = np.unique(y_train, return_counts=True)
    class_weight = {i: total / (2 * c) for i, c in enumerate(counts)}

    params = {
        'objective': 'binary',
        'metric': 'binary_logloss',
        'n_estimators': 500,
        'max_depth': 6,
        'learning_rate': 0.03,
        'num_leaves': 63,
        'min_child_samples': 30,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 0.5,
        'reg_lambda': 2.0,
        'min_child_samples': 50,
        'verbose': -1,
        'n_jobs': -1,
        'random_state': RANDOM_SEED,
        'class_weight': class_weight,
    }

    model = lgb.LGBMClassifier(**params)
    model.fit(X_train, y_train,
              eval_set=[(X_val, y_val)],
              eval_metric='binary_logloss',
              callbacks=[lgb.early_stopping(50), lgb.log_evaluation(0)])

    print("\n[5/6] OOS评估...")
    prob_val = model.predict_proba(X_val)
    pred_val = (prob_val[:,1] > 0.5).astype(int)
    print(classification_report(y_val, pred_val, target_names=['LONG(0)', 'SHORT(1)'], digits=3))

    long_mask = pred_val == 0
    short_mask = pred_val == 1
    if long_mask.sum() > 0:
        long_acc = (y_val[long_mask] == 0).mean()
        print(f"\n  LONG: {long_mask.sum()}信号, 准确率={long_acc*100:.1f}%")
    if short_mask.sum() > 0:
        short_acc = (y_val[short_mask] == 1).mean()
        print(f"  SHORT: {short_mask.sum()}信号, 准确率={short_acc*100:.1f}%")

    # 概率统计
    print(f"\n  SHORT概率: mean={prob_val[:,1].mean():.3f} max={prob_val[:,1].max():.3f}")

    print("\n[6/6] 导出模型...")
    booster = model.booster_
    mj = booster.dump_model()
    booster.save_model(OUTPUT_TXT)

    export = {
        'version': '3.0-binary',
        'description': '2分类入场决策: LONG/SHORT (prob=short概率, >0.5做空, <0.5做多)',
        'signal_source': 'ml_binary',
        'feature_count': feature_count,
        'feature_names': [f'f{i}' for i in range(feature_count)],
        'class_names': ['LONG', 'SHORT'],
        'num_class': 2,
        'trees': mj['tree_info'],
        'tree_count': len(mj['tree_info']),
        'platt_A': [[1.0, 0.0], [0.0, 1.0]],
        'platt_B': [0.0, 0.0],
        'best_thresholds': {
            'long': 0.50,
            'short': 0.50,
            'hold': 0.0,
        },
        'params': {
            'future_bars': FUTURE_BARS,
            'fee_pct': FEE_PCT,
            'min_edge': MIN_EDGE,
            'min_atr': MIN_ATR,
            'sample_stride': SAMPLE_STRIDE,
        }
    }

    with open(OUTPUT_MODEL, 'w', encoding='utf-8') as f:
        json.dump(export, f, ensure_ascii=False)
    fsize = os.path.getsize(OUTPUT_MODEL)
    print(f"  保存: {OUTPUT_MODEL} ({fsize/1024/1024:.1f}MB)")
    print(f"  树数量: {booster.num_trees()}")

    # 自检
    print("\n自检:")
    train_acc = (model.predict(X_train[:50000]) == y_train[:50000]).mean()
    val_acc = (model.predict(X_val) == y_val).mean()
    print(f"  train_acc={train_acc:.4f} val_acc={val_acc:.4f} gap={train_acc-val_acc:.4f}")
    print(f"  ✓ 特征维度: {feature_count}")
    print(f"  ✓ 模型大小: {fsize/1024/1024:.1f}MB")
    print(f"  ✓ 2分类模型 (prob>0.5=SHORT, prob<0.5=LONG)")

    print("\n" + "="*60)
    print("ML v3 训练完成")
    print("="*60)

if __name__ == '__main__':
    main()
