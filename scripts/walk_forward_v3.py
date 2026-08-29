#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Walk-Forward验证器 v3
- 连续时间轴 (不再用train/oos切片近似)
- 每窗口独立训练5个模型, 在未见过的test段做真实价格回测(对齐Go引擎)
- 输出: 每窗口PF>=1.4币表 + 跨窗口稳定币(交集) -> 前端候选
"""
import json, os, pickle, warnings, time, gc
import numpy as np
import importlib.util

warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
OUT = os.path.join(BASE, 'ml_v7_results')
os.makedirs(OUT, exist_ok=True)


def _load(name, fn):
    spec = importlib.util.spec_from_file_location(name, os.path.join(BASE, fn))
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


MLG = _load('mlg', 'multi_label_generator.py')
BT = _load('bt', 'backtest_aligned_v2.py')
TR = _load('tr', 'multi_model_trainer.py')

# ===== 窗口参数 (5m: 288根/天) =====
N_WINDOWS = 3
TRAIN_BARS = 20 * 288
VAL_BARS = 5 * 288
TEST_BARS = 10 * 288
STRIDE = TEST_BARS
MAX_TRAIN = 500000
MAX_VAL = 80000
HOLD_KEEP = 0.20          # HOLD样本保留比例
MIN_TRADES = 3
PF_GATE = 1.4
SEED = 42
np.random.seed(SEED)

LABEL_KEYS = ['direction', 'strength', 'vol_regime', 'hold_period', 'risk_score']


def build_continuous(max_coins=None):
    """按连续时间轴计算 feats/labels/price, 一次算完全程"""
    print("[1/4] 加载5m缓存 + 连续特征/标签...")
    with open(CACHE_5M, encoding='utf-8') as f:
        candles = json.load(f)['candles']

    need = STRIDE * (N_WINDOWS - 1) + TRAIN_BARS + VAL_BARS + TEST_BARS
    print(f"  需要最少 {need} 根K线/币")

    data = {}
    syms = sorted(candles.keys())
    if max_coins:
        syms = syms[:max_coins]
    t0 = time.time()
    for k, sym in enumerate(syms):
        b = candles[sym]
        n = len(b.get('ts', []))
        if n < need:
            continue
        feats = MLG.compute_features(b)
        labels = MLG.make_multi_labels(b)
        if feats is None or labels is None:
            continue
        m = feats.shape[0]
        data[sym] = {
            'feats': feats.astype(np.float32),
            'labels': {kk: labels[kk][:m] for kk in LABEL_KEYS},
            'c': np.asarray(b['c'], dtype=np.float64)[:m],
            'h': np.asarray(b['h'], dtype=np.float64)[:m],
            'l': np.asarray(b['l'], dtype=np.float64)[:m],
            'ts': np.asarray(b['ts'])[:m],
            'n': m,
        }
        if k % 50 == 0:
            print(f"  [{k}/{len(syms)}] {len(data)} ok {time.time()-t0:.0f}s")
            gc.collect()
    del candles
    gc.collect()
    print(f"  可用币: {len(data)}  耗时 {time.time()-t0:.0f}s")
    return data


def make_windows():
    ws = []
    for w in range(N_WINDOWS):
        s = w * STRIDE
        tr_e = s + TRAIN_BARS
        va_e = tr_e + VAL_BARS
        te_e = va_e + TEST_BARS
        ws.append({'w': w + 1, 'tr': (s, tr_e), 'va': (tr_e, va_e), 'te': (va_e, te_e)})
    return ws


def stack_phase(data, rng):
    """把所有币在 [a,b) 区间的样本堆叠, 对HOLD下采样"""
    a, b = rng
    Xs, Ys = [], {k: [] for k in LABEL_KEYS}
    rs = np.random.RandomState(SEED)
    for sym, d in data.items():
        if d['n'] < b:
            continue
        f = d['feats'][a:b]
        lab = {k: d['labels'][k][a:b] for k in LABEL_KEYS}
        keep = lab['direction'] != 2
        hold_idx = np.where(lab['direction'] == 2)[0]
        if len(hold_idx) > 0:
            pick = rs.choice(hold_idx, int(len(hold_idx) * HOLD_KEEP), replace=False)
            keep[pick] = True
        if keep.sum() < 10:
            continue
        Xs.append(f[keep])
        for k in LABEL_KEYS:
            Ys[k].append(lab[k][keep])
    if not Xs:
        return None, None
    X = np.vstack(Xs)
    Y = {k: np.concatenate(v) for k, v in Ys.items()}
    return X, Y


def subsample(X, Y, cap):
    if len(X) <= cap:
        return X, Y
    idx = np.random.RandomState(SEED).choice(len(X), cap, replace=False)
    return X[idx], {k: v[idx] for k, v in Y.items()}


# __PART2__
