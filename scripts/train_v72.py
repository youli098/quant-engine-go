#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v7.2 综合优化训练
- 30天训练 + 5天验证
- 418币 × 17300根
- 3分类 + 回归对比
- 缩短horizon到4根(20min)
- 动态阈值
- 仓位按ML置信度加权
- volume特征（34币有数据）
"""
import json, os, pickle, time
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(HERE, '.cache_5m_60d.json')
CACHE_5M_EXT = os.path.join(HERE, '.cache_5m_60d_extended.json')
OUT = os.path.join(HERE, 'ml_v72_results')
os.makedirs(OUT, exist_ok=True)

TRAIN_DAYS = 30
VAL_DAYS = 5
FUTURE_BARS = 4  # 20分钟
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

def compute_features(c, has_vol=False):
    """35维特征"""
    n = len(c['ts'])
    if n < 80: return None
    
    cl = np.array(c['c'], dtype=np.float64)
    o = np.array(c['o'], dtype=np.float64)
    h = np.array(c['h'], dtype=np.float64)
    l = np.array(c['l'], dtype=np.float64)
    v = np.array(c.get('vol', [0]*n), dtype=np.float64) if has_vol else np.zeros(n)
    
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
    
    # Volume features
    if has_vol and np.sum(v) > 0:
        vol_ma = np.zeros(n)
        for i in range(20, n): vol_ma[i] = np.mean(v[i-20:i])
        f[:,28] = np.where(vol_ma>0, (v/vol_ma-1)*100, 0)
        vol40 = np.zeros(n)
        for i in range(40, n): vol40[i] = np.mean(v[i-40:i])
        f[:,34] = np.where(vol40>0, (v/vol40-1)*100, 0)
    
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

def make_labels_3class(cl, h, l, future_bars=FUTURE_BARS, fee_pct=FEE_PCT):
    """3分类: 0=long, 1=short, 2=hold"""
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

def make_labels_regression(cl, future_bars=FUTURE_BARS, fee_pct=FEE_PCT):
    """回归: 未来N根bar净收益%"""
    n = len(cl)
    if n < future_bars + 80: return None
    labels = np.zeros(n, dtype=np.float64)
    for i in range(80, n - future_bars):
        labels[i] = (cl[i + future_bars] / cl[i] - 1) * 100 - fee_pct
    return labels

def find_optimal_thresholds(probs, labels, model_type='3cls'):
    """动态阈值搜索"""
    best_pf = 0
    best_thresholds = (0.45, 0.48)
    
    for long_thr in np.arange(0.15, 0.40, 0.05):
        for short_thr in np.arange(0.15, 0.40, 0.05):
            trades = []
            for i in range(len(probs)):
                lp = probs[i][0] if model_type == '3cls' else 0
                sp = probs[i][1] if model_type == '3cls' else 0
                hp = probs[i][2] if model_type == '3cls' else 0
                
                if model_type == 'reg':
                    val = probs[i]
                    if val > long_thr:
                        lp = 1; sp = 0; hp = 0
                    elif val < -short_thr:
                        lp = 0; sp = 1; hp = 0
                    else:
                        lp = 0; sp = 0; hp = 1
                
                if hp > 0.5:
                    continue
                
                if lp > long_thr and lp > sp and lp > hp:
                    direction = 'buy'
                    conf = lp
                elif sp > short_thr and sp > lp and sp > hp:
                    direction = 'sell'
                    conf = sp
                else:
                    continue
                
                # 计算实际收益
                actual = labels[i] if model_type == 'reg' else (1 if labels[i] == 0 else (-1 if labels[i] == 1 else 0))
                trades.append({'direction': direction, 'conf': conf, 'actual': actual})
            
            if len(trades) < 10:
                continue
            
            # 计算PF
            wins = [t['conf'] for t in trades if (t['direction'] == 'buy' and t['actual'] > 0) or (t['direction'] == 'sell' and t['actual'] < 0)]
            losses = [t['conf'] for t in trades if (t['direction'] == 'buy' and t['actual'] < 0) or (t['direction'] == 'sell' and t['actual'] > 0)]
            
            if not losses:
                continue
            
            pf = sum(wins) / abs(sum(losses)) if sum(losses) != 0 else 0
            if pf > best_pf:
                best_pf = pf
                best_thresholds = (long_thr, short_thr)
    
    return best_thresholds, best_pf

def main():
    print("=" * 60)
    print("v7.2 综合优化训练")
    print(f"  TRAIN_DAYS={TRAIN_DAYS}, VAL_DAYS={VAL_DAYS}, FUTURE_BARS={FUTURE_BARS}")
    print("=" * 60)
    
    # 加载缓存
    print("\n[1/5] 加载缓存...")
    d = json.load(open(CACHE_5M, encoding='utf-8'))
    candles = d['candles']
    print(f"  5m: {len(candles)} 币")
    
    # 加载扩展缓存（volume）
    has_vol_cache = {}
    if os.path.exists(CACHE_5M_EXT):
        d_ext = json.load(open(CACHE_5M_EXT, encoding='utf-8'))
        if 'candles' in d_ext:
            for sym, bars in d_ext['candles'].items():
                if isinstance(bars, list) and len(bars) > 0 and isinstance(bars[0], dict):
                    if 'vol' in bars[0]:
                        has_vol_cache[sym] = bars
            print(f"  5m_ext: {len(has_vol_cache)} 币有volume")
    
    # 时间分割
    g_start = min(candles[sym]['ts'][0] for sym in candles if len(candles[sym]['ts']) > 100)
    train_end = g_start + TRAIN_DAYS * 86400000
    val_end = train_end + VAL_DAYS * 86400000
    
    print(f"\n[2/5] 处理币...")
    X_train_list, y_train_3cls, y_train_reg = [], [], []
    X_val_list, y_val_3cls, y_val_reg = [], [], []
    train_syms = []
    
    for idx, sym in enumerate(sorted(candles.keys())):
        c = candles[sym]
        n = len(c['ts'])
        if n < 200: continue
        
        ts = np.array(c['ts'])
        cl = np.array(c['c'], dtype=np.float64)
        h = np.array(c['h'], dtype=np.float64)
        l = np.array(c['l'], dtype=np.float64)
        
        # 检查是否有volume数据
        has_vol = sym in has_vol_cache
        if has_vol:
            vol_bars = has_vol_cache[sym]
            # 构建 vol 数组
            vol_ts = np.array([x['ts'] for x in vol_bars])
            vol_vals = np.array([x.get('vol', 0) for x in vol_bars])
            # 映射到5m时间戳
            vol_map = dict(zip(vol_ts, vol_vals))
            vol_array = np.array([vol_map.get(t, 0) for t in ts])
            c_with_vol = {'ts': ts.tolist(), 'o': c['o'], 'h': h.tolist(), 'l': l.tolist(), 'c': cl.tolist(), 'vol': vol_array.tolist()}
        else:
            c_with_vol = c
        
        features = compute_features(c_with_vol, has_vol=has_vol)
        if features is None: continue
        
        labels_3cls = make_labels_3class(cl, h, l)
        labels_reg = make_labels_regression(cl)
        if labels_3cls is None or labels_reg is None: continue
        
        mask_train = ts < train_end
        mask_val = (ts >= train_end) & (ts < val_end)
        
        if mask_train.sum() < 100 or mask_val.sum() < 50:
            continue
        
        X_train_list.append(features[mask_train])
        y_train_3cls.append(labels_3cls[mask_train])
        y_train_reg.append(labels_reg[mask_train])
        X_val_list.append(features[mask_val])
        y_val_3cls.append(labels_3cls[mask_val])
        y_val_reg.append(labels_reg[mask_val])
        train_syms.append(sym)
        
        if idx % 100 == 0:
            print(f"  [{idx}/{len(candles)}] {len(train_syms)} ok")
    
    print(f"  有效币: {len(train_syms)}")
    
    X_train = np.vstack(X_train_list).astype(np.float32)
    y_train_3cls = np.concatenate(y_train_3cls)
    y_train_reg = np.concatenate(y_train_reg)
    X_val = np.vstack(X_val_list).astype(np.float32)
    y_val_3cls = np.concatenate(y_val_3cls)
    y_val_reg = np.concatenate(y_val_reg)
    
    print(f"\n  样本: Train={X_train.shape[0]}, Val={X_val.shape[0]}")
    
    # 标签分布
    for name, labels in [("Train", y_train_3cls), ("Val", y_val_3cls)]:
        n = len(labels)
        print(f"  {name}: long={np.sum(labels==0)}({np.sum(labels==0)/n*100:.1f}%) short={np.sum(labels==1)}({np.sum(labels==1)/n*100:.1f}%) hold={np.sum(labels==2)}({np.sum(labels==2)/n*100:.1f}%)")
    
    # 训练参数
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
    
    # === 模型1: 3分类 ===
    print(f"\n[3/5] 训练3分类模型...")
    model_3cls = lgb.LGBMClassifier(objective='multiclass', num_class=3, **params)
    model_3cls.fit(X_train, y_train_3cls)
    
    val_probs_3cls = model_3cls.predict_proba(X_val)
    val_pred_3cls = model_3cls.predict(X_val)
    val_acc_3cls = (val_pred_3cls == y_val_3cls).mean()
    
    print(f"  Val ACC: {val_acc_3cls:.4f}")
    
    # 动态阈值搜索
    print(f"\n[4/5] 搜索最优阈值...")
    best_thr, best_pf = find_optimal_thresholds(val_probs_3cls, y_val_3cls, '3cls')
    print(f"  最优阈值: long>{best_thr[0]:.2f}, short>{best_thr[1]:.2f} (验证PF={best_pf:.3f})")
    
    # 预测分布
    n = len(val_pred_3cls)
    print(f"  Val pred: long={np.sum(val_pred_3cls==0)}({np.sum(val_pred_3cls==0)/n*100:.1f}%) short={np.sum(val_pred_3cls==1)}({np.sum(val_pred_3cls==1)/n*100:.1f}%) hold={np.sum(val_pred_3cls==2)}({np.sum(val_pred_3cls==2)/n*100:.1f}%)")
    
    # === 模型2: 回归 ===
    print(f"\n[5/5] 训练回归模型...")
    model_reg = lgb.LGBMRegressor(objective='regression', **params)
    model_reg.fit(X_train[:MAX_SAMPLES], y_train_reg[:MAX_SAMPLES])
    
    val_pred_reg = model_reg.predict(X_val)
    
    # 回归 → 动态阈值
    reg_vals = []
    for i in range(len(val_pred_reg)):
        val = val_pred_reg[i]
        actual = y_val_reg[i]
        reg_vals.append({'pred': val, 'actual': actual})
    
    # 搜索最优阈值
    best_reg_pf = 0
    best_reg_thr = (0.3, 0.3)
    for long_thr in np.arange(0.1, 0.5, 0.05):
        for short_thr in np.arange(0.1, 0.5, 0.05):
            wins = []
            losses = []
            for rv in reg_vals:
                if rv['pred'] > long_thr:
                    if rv['actual'] > 0:
                        wins.append(rv['actual'])
                    else:
                        losses.append(rv['actual'])
                elif rv['pred'] < -short_thr:
                    if rv['actual'] < 0:
                        wins.append(abs(rv['actual']))
                    else:
                        losses.append(rv['actual'])
            
            if not losses:
                continue
            
            pf = sum(wins) / abs(sum(losses)) if sum(losses) != 0 else 0
            if pf > best_reg_pf:
                best_reg_pf = pf
                best_reg_thr = (long_thr, short_thr)
    
    print(f"  回归最优阈值: long>{best_reg_thr[0]:.2f}, short>{best_reg_thr[1]:.2f} (验证PF={best_reg_pf:.3f})")
    
    # 保存
    out_path = os.path.join(OUT, 'models_v72.pkl')
    pickle.dump({
        'model_3cls': model_3cls,
        'model_reg': model_reg,
        'symbols': train_syms,
        'config': {
            'train_days': TRAIN_DAYS,
            'val_days': VAL_DAYS,
            'future_bars': FUTURE_BARS,
            'fee_pct': FEE_PCT,
            'n_estimators': 612,
        },
        'thresholds': {
            '3cls': best_thr,
            'reg': best_reg_thr,
        },
        'results': {
            '3cls_val_acc': val_acc_3cls,
            '3cls_val_pf': best_pf,
            'reg_val_pf': best_reg_pf,
        }
    }, open(out_path, 'wb'))
    
    print(f"\n  保存: {out_path}")
    print(f"  完成!")

if __name__ == '__main__':
    main()
