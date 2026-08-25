#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v6 复现脚本 — 确认代码逻辑正确
60天数据 + 3分类 + 阈值0.5/0.5 + 固定horizon
"""
import json, os, pickle, time
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT = os.path.join(HERE, 'ml_v6_repro')
os.makedirs(OUT, exist_ok=True)

TRAIN_DAYS = 60
VAL_DAYS = 5
FUTURE_BARS = 12  # 1小时
FEE_PCT = 0.08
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
    bu = bm + 2*bs; bl = bm - 2*bs
    f = np.zeros((n, 35), dtype=np.float64)
    f[:,0] = np.where(e20>0, (cl-e20)/e20*100, 0)
    f[:,1] = np.where(e50>0, (cl-e50)/e50*100, 0)
    f[:,2] = np.where(e80>0, (cl-e80)/e80*100, 0)
    f[:,3] = np.where(e50>0, (e20-e50)/e50*100, 0)
    f[:,4] = np.where(e80>0, (e50-e80)/e80*100, 0)
    f[:,5] = r14; f[:,6] = ap; f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    f[:,10] = np.where(bm>0, (bu-bl)/bm*100, 0)
    f[:,11] = np.where((bu-bl)>0, (cl-bl)/(bu-bl)*100-50, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,12+pi] = ret
    f[:,18] = np.where(cl>0, (h-l)/cl*100, 0)
    f[:,19] = np.where((h-l)>0, (cl-o)/(h-l)*100, 0)
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,20+pi] = mom
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n):
            rets = np.diff(np.log(cl[i-p:i]+1e-10))
            vol[i] = np.std(rets)*100 if len(rets) > 0 else 0
        f[:,23+pi] = vol
    hrs = np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26] = np.sin(2*np.pi*hrs/24); f[:,27] = np.cos(2*np.pi*hrs/24)
    accel = np.zeros(n)
    if n > 3: accel[2:] = (cl[2:]-cl[1:-1])-(cl[1:-1]-cl[:-2])
    f[:,29] = accel*100
    rc = np.zeros(n)
    if n > 5: rc[5:] = r14[5:]-r14[:-5]
    f[:,30] = rc
    vs = np.zeros(n); vl = np.zeros(n)
    for i in range(10, n): vs[i] = np.std(np.diff(np.log(cl[i-10:i]+1e-10)))
    for i in range(40, n): vl[i] = np.std(np.diff(np.log(cl[i-40:i]+1e-10)))
    f[:,31] = np.where(vl>0, vs/vl, 1.0)
    uw = np.where(h > np.maximum(o, cl), h-np.maximum(o, cl), 0)
    f[:,32] = np.where((h-l)>0, uw/(h-l)*100, 0)
    lw = np.where(np.minimum(o, cl) > l, np.minimum(o, cl)-l, 0)
    f[:,33] = np.where((h-l)>0, lw/(h-l)*100, 0)
    return np.nan_to_num(f, 0)

def make_labels_3class(cl, future_bars=FUTURE_BARS, fee_pct=FEE_PCT):
    n = len(cl)
    if n < future_bars + 80: return None
    labels = np.full(n, 2, dtype=np.int32)
    for i in range(80, n - future_bars):
        future_long = (cl[i + future_bars] / cl[i] - 1) * 100 - fee_pct
        future_short = (1 - cl[i + future_bars] / cl[i]) * 100 - fee_pct
        if future_long > 0.25 and future_long > future_short:
            labels[i] = 0
        elif future_short > 0.25 and future_short > future_long:
            labels[i] = 1
    return labels

def main():
    print("=" * 60)
    print("v6 复现 — 60天 + 3分类 + 阈值0.5/0.5")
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
        h = np.array(c['h'], dtype=np.float64)
        l = np.array(c['l'], dtype=np.float64)
        
        features = compute_features(c)
        if features is None: continue
        
        labels = make_labels_3class(cl)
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
    
    # 标签分布
    for name, labels in [("Train", y_train), ("Val", y_val)]:
        n = len(labels)
        print(f"  {name}: long={np.sum(labels==0)}({np.sum(labels==0)/n*100:.1f}%) short={np.sum(labels==1)}({np.sum(labels==1)/n*100:.1f}%) hold={np.sum(labels==2)}({np.sum(labels==2)/n*100:.1f}%)")
    
    # 限制训练样本
    if X_train.shape[0] > MAX_SAMPLES:
        idx = np.random.choice(X_train.shape[0], MAX_SAMPLES, replace=False)
        X_train = X_train[idx]
        y_train = y_train[idx]
    
    # 训练
    print(f"\n[3/4] 训练3分类...")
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
    
    model = lgb.LGBMClassifier(objective='multiclass', num_class=3, **params)
    model.fit(X_train, y_train)
    
    val_probs = model.predict_proba(X_val)
    val_pred = model.predict(X_val)
    val_acc = (val_pred == y_val).mean()
    
    print(f"  Val ACC: {val_acc:.4f}")
    
    # 保存
    out_path = os.path.join(OUT, 'model_v6_repro.pkl')
    pickle.dump({
        'model': model,
        'symbols': train_syms,
        'config': {
            'train_days': TRAIN_DAYS,
            'val_days': VAL_DAYS,
            'future_bars': FUTURE_BARS,
            'fee_pct': FEE_PCT,
        },
        'val_acc': val_acc,
    }, open(out_path, 'wb'))
    
    print(f"\n  保存: {out_path}")
    print(f"  完成!")

if __name__ == '__main__':
    main()
