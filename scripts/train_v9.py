#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v9 — 回归模型 + 60天 + 动态阈值
- 预测未来4根5m收益%
- 动态阈值搜索最优开仓门槛
- 回测对齐Go引擎: SL=ATR*8, TP=SL*1.5, MAX_HOLD=180, FEE=0.08
"""
import json, os, pickle
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT = os.path.join(HERE, 'ml_v9_results')
os.makedirs(OUT, exist_ok=True)

TRAIN_DAYS = 60
VAL_DAYS = 5
FUTURE_BARS = 4  # 20分钟
FEE_PCT = 0.08
MAX_HOLD = 180
SL_ATR_MULT = 8.0
TP_ATR_MULT = 1.5
SL_FLOOR = 1.5
TP_FLOOR = 2.0
MAX_SAMPLES = 800000

def ema(s, p):
    n = len(s)
    if n < p: return np.zeros(n)
    k = 2.0 / (p + 1)
    out = np.zeros(n)
    out[p-1] = np.mean(s[:p])
    for i in range(p, n):
        out[i] = s[i] * k + out[i-1] * (1 - k)
    return out

def calc_rsi(c, p=14):
    n = len(c)
    if n < p+1: return np.full(n, 50.0)
    d = np.diff(c)
    g, l = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:p]), np.mean(l[:p])
    r = np.full(n, 50.0)
    for i in range(p, n):
        ag = (ag*(p-1) + g[i-1])/p
        al = (al*(p-1) + l[i-1])/p
        r[i] = 100 - 100/(1+ag/al) if al > 0 else 100
    return r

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
    r14 = calc_rsi(cl, 14); ap = atr_pct(h, l, cl, 14)
    dif = e12 - e26; dea = ema(dif, 9); hist = 2*(dif - dea)
    bm = np.zeros(n); bs = np.zeros(n)
    for i in range(20, n):
        bm[i] = np.mean(cl[i-20:i]); bs[i] = np.std(cl[i-20:i])
    f = np.zeros((n, 35), dtype=np.float64)
    f[:,0] = np.where(e20>0, (cl-e20)/e20*100, 0)
    f[:,1] = np.where(e50>0, (cl-e50)/e50*100, 0)
    f[:,2] = np.where(e80>0, (cl-e80)/e80*100, 0)
    f[:,5] = r14; f[:,6] = ap; f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    f[:,10] = np.where(bm>0, (bm-bs)/bm*100, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,12+pi] = ret
    return np.nan_to_num(f, 0)

def make_labels_regression(cl, future_bars=FUTURE_BARS, fee_pct=FEE_PCT):
    """回归标签: 未来N根bar净收益%"""
    n = len(cl)
    if n < future_bars + 80: return None
    labels = np.zeros(n, dtype=np.float64)
    for i in range(80, n - future_bars):
        labels[i] = (cl[i + future_bars] / cl[i] - 1) * 100 - fee_pct
    return labels

def main():
    print("=" * 60)
    print("v9 — 回归模型 + 60天 + 动态阈值")
    print("=" * 60)
    
    print("\n[1/4] 加载缓存...")
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    print(f"  {len(candles)} 币")
    
    g_start = min(candles[sym]['ts'][0] for sym in candles if len(candles[sym]['ts']) > 100)
    train_end = g_start + TRAIN_DAYS * 86400000
    val_end = train_end + VAL_DAYS * 86400000
    
    print(f"\n[2/4] 处理币...")
    X_train_list, y_train_list = [], []
    X_val_list, y_val_list = [], []
    train_syms = []
    
    for idx, sym in enumerate(sorted(candles.keys())):
        c = candles[sym]
        n = len(c['ts'])
        if n < 200: continue
        
        ts = np.array(c['ts'])
        cl = np.array(c['c'], dtype=np.float64)
        
        features = compute_features(c)
        if features is None: continue
        
        labels = make_labels_regression(cl)
        if labels is None: continue
        
        mask_train = ts < train_end
        mask_val = (ts >= train_end) & (ts < val_end)
        
        if mask_train.sum() < 100 or mask_val.sum() < 50:
            continue
        
        X_train_list.append(features[mask_train])
        y_train_list.append(labels[mask_train])
        X_val_list.append(features[mask_val])
        y_val_list.append(labels[mask_val])
        train_syms.append(sym)
        
        if idx % 100 == 0:
            print(f"  [{idx}/{len(candles)}] {len(train_syms)} ok")
    
    print(f"  有效币: {len(train_syms)}")
    
    X_train = np.vstack(X_train_list).astype(np.float32)
    y_train = np.concatenate(y_train_list)
    X_val = np.vstack(X_val_list).astype(np.float32)
    y_val = np.concatenate(y_val_list)
    
    print(f"\n  样本: Train={X_train.shape[0]}, Val={X_val.shape[0]}")
    print(f"  标签: mean={y_train.mean():.3f}%, std={y_train.std():.3f}%")
    
    # 限制训练样本
    if X_train.shape[0] > MAX_SAMPLES:
        idx = np.random.choice(X_train.shape[0], MAX_SAMPLES, replace=False)
        X_train = X_train[idx]
        y_train = y_train[idx]
    
    # 训练
    print(f"\n[3/4] 训练回归模型...")
    params = {
        'n_estimators': 612,
        'learning_rate': 0.05,
        'max_depth': 6,
        'num_leaves': 63,
        'min_child_samples': 20,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 0.1,
        'reg_lambda': 1.0,
        'random_state': 42,
        'verbose': -1,
    }
    
    model = lgb.LGBMRegressor(objective='regression', **params)
    model.fit(X_train, y_train)
    
    val_pred = model.predict(X_val)
    val_rmse = np.sqrt(((val_pred - y_val)**2).mean())
    val_mae = np.abs(val_pred - y_val).mean()
    print(f"  Val RMSE: {val_rmse:.4f}, MAE: {val_mae:.4f}")
    
    # 动态阈值搜索
    print(f"\n[4/4] 搜索最优阈值...")
    best_pf = 0
    best_thresholds = (0.3, 0.3)
    
    for long_thr in np.arange(0.1, 0.5, 0.05):
        for short_thr in np.arange(0.1, 0.5, 0.05):
            trades = []
            for i in range(len(val_pred)):
                pred = val_pred[i]
                actual = y_val[i]
                
                if pred > long_thr:
                    trades.append({'direction': 'buy', 'actual': actual})
                elif pred < -short_thr:
                    trades.append({'direction': 'sell', 'actual': -actual})
            
            if len(trades) < 50:
                continue
            
            wins = [t['actual'] for t in trades if t['actual'] > 0]
            losses = [t['actual'] for t in trades if t['actual'] < 0]
            
            if not losses:
                continue
            
            pf = sum(wins) / abs(sum(losses)) if sum(losses) != 0 else 0
            if pf > best_pf:
                best_pf = pf
                best_thresholds = (long_thr, short_thr)
    
    print(f"  最优阈值: long>{best_thresholds[0]:.2f}, short>{best_thresholds[1]:.2f}")
    print(f"  验证PF: {best_pf:.3f}")
    
    # 保存
    out_path = os.path.join(OUT, 'models_v9.pkl')
    pickle.dump({
        'model': model,
        'symbols': train_syms,
        'config': {
            'train_days': TRAIN_DAYS,
            'val_days': VAL_DAYS,
            'future_bars': FUTURE_BARS,
            'fee_pct': FEE_PCT,
        },
        'thresholds': best_thresholds,
        'results': {
            'val_rmse': val_rmse,
            'val_mae': val_mae,
            'val_pf': best_pf,
        }
    }, open(out_path, 'wb'))
    
    print(f"\n  保存: {out_path}")
    print(f"  完成!")

if __name__ == '__main__':
    main()
