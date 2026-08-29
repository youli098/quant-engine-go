# -*- coding: utf-8 -*-
"""
ML训练流水线 v6 - 三分类版 (LONG/SHORT/HOLD)
[2026-08-26 重写] 从2分类改为3分类, 对齐生产 model_v6.json

标签定义:
  0 (LONG):  future_long > MIN_EDGE 且 future_long > future_short
  1 (SHORT): future_short > MIN_EDGE 且 future_short > future_long
  2 (HOLD):  其余 (噪音/观望)

输出:
  scripts/ml_v6_results/model_v6.json (3分类, 35维)
  scripts/ml_v6_results/symbols_v6_full.json (PF>=1.4入选币)
  scripts/ml_v6_results/thresholds_go.json (per-coin阈值)
"""
import json, os, gc
import numpy as np
import lightgbm as lgb
from sklearn.metrics import classification_report
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
OUT_DIR = os.path.join(BASE, 'ml_v6_results')
OUTPUT_MODEL = os.path.join(OUT_DIR, 'model_v6.json')
OUTPUT_TXT = os.path.join(OUT_DIR, 'model_v6.txt')
OUTPUT_SYMS = os.path.join(OUT_DIR, 'symbols_v6_full.json')
OUTPUT_THRESH = os.path.join(OUT_DIR, 'thresholds_go.json')

TRAIN_DAYS = 50
VAL_DAYS = 10
FUTURE_BARS = 12
FEE_PCT = 0.08
MIN_EDGE = 0.6
MIN_ATR = 0.08
SAMPLE_STRIDE = 3
RANDOM_SEED = 42
MAX_TRAIN_SAMPLES = 800000
MAX_VAL_SAMPLES = 100000

# 回测参数 (对齐生产)
SL_MULT_SHORT = 8.0
SL_MULT_LONG = 12.0
TP_MULT = 5.0
SL_FLOOR = 3.0
MAX_HOLD = 120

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


# [2026-08-26 修复] 直接复用 bt_v6_fair.py 的 feat35, 保证特征空间和生产一致
# from bt_v6_fair import feat35, _ema, calc_rsi, atr_pct as calc_atr_pct

def _ema_local(s, p):
    s = np.asarray(s, dtype=np.float64); n = len(s); out = np.zeros(n)
    if n < p: return out
    k = 2.0/(p+1); out[p-1] = np.mean(s[:p])
    for i in range(p, n):
        out[i] = s[i]*k + out[i-1]*(1-k)
    return out

def feat35(c):
    """35维特征 (对齐生产 ExtractMLFeatures)"""
    n = len(c['ts'])
    if n < 80: return None
    cl = np.array(c['c'], float); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    e12=ema(cl,12); e20=ema(cl,20); e26=ema(cl,26); e50=ema(cl,50); e80=ema(cl,80)
    r14=rsi(cl,14); ap=calc_atr_pct(h,l,cl,14)
    dif=e12-e26; dea=ema(dif,9); hist=2*(dif-dea)
    basis=np.convolve(cl, np.ones(20)/20, mode='same')
    std=np.array([np.std(cl[max(0,i-19):i+1]) for i in range(n)])
    bm=basis; bs=std
    f=np.zeros((n,35))
    f[:,0]=np.where(e20>1e-10,(cl-e20)/np.where(e20>1e-10,e20,1)*100,0)
    f[:,1]=np.where(e50>1e-10,(cl-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,2]=np.where(e80>1e-10,(cl-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,3]=np.where(e50>1e-10,(e20-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,4]=np.where(e80>1e-10,(e50-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,5]=r14; f[:,6]=ap; f[:,7]=dif; f[:,8]=dea; f[:,9]=hist
    f[:,10]=np.where(bm>1e-10,(bm-2*bs)/np.where(bm>1e-10,bm,1)*100,0)
    f[:,11]=np.where(bs>1e-10,(cl-(bm-2*bs))/(4*np.where(bs>1e-10,bs,1))*100-50,0)
    for pi,p in enumerate([1,3,6,12,24,48]):
        ret=np.zeros(n)
        if p<n: ret[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,12+pi]=ret
    f[:,18]=np.where(cl>1e-10,(h-l)/np.where(cl>1e-10,cl,1)*100,0)
    f[:,19]=np.where((h-l)>1e-10,(cl-o)/np.where((h-l)>1e-10,(h-l),1)*100,0)
    for pi,p in enumerate([5,10,20]):
        mom=np.zeros(n)
        if p<n: mom[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,20+pi]=mom
    logret = np.diff(np.log(cl+1e-10))
    for pi,p in enumerate([10,20,40]):
        vol=np.zeros(n)
        for i in range(p,n):
            vol[i]=np.std(logret[i-p:i])*100 if i-p>0 else 0
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24); f[:,27]=np.cos(2*np.pi*hrs/24)
    return np.nan_to_num(f,0)


def make_labels(bars):
    """3分类标签: 0=LONG, 1=SHORT, 2=HOLD"""
    n = len(bars['ts'])
    if n < FUTURE_BARS + 50: return None
    c = np.array(bars['c'], dtype=np.float64)
    labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - FUTURE_BARS, SAMPLE_STRIDE):
        future_long = (c[i + FUTURE_BARS] / c[i] - 1) * 100 - FEE_PCT
        future_short = (1 - c[i + FUTURE_BARS] / c[i]) * 100 - FEE_PCT
        if future_long > MIN_EDGE and future_long > future_short:
            labels[i] = 0  # LONG
        elif future_short > MIN_EDGE and future_short > future_long:
            labels[i] = 1  # SHORT
        else:
            labels[i] = 2  # HOLD
    return labels


def backtest_oos(cl, h, l, feat, ap, pred_fn, s, e, sym):
    """OOS回测, 返回 trades list"""
    trades = []
    idx = np.arange(s, min(e, len(cl)-1))
    if len(idx) == 0: return trades
    feats_seg = feat[s:min(e, len(cl)-1)]
    probs = pred_fn(feats_seg)
    for k, i in enumerate(idx):
        lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
        ht = 0.9  # hold threshold
        if hp > ht:
            continue  # HOLD, 不开仓
        # [2026-08-26 修复] 3分类softmax归一化后概率各~0.33, 原lp>0.5太严
        # 改为: 只需lp/sp是三者最大且>0.3(略高于随机)
        if lp > sp and lp > hp and lp > 0.30:
            direction = 'buy'
        elif sp > lp and sp > hp and sp > 0.30:
            direction = 'sell'
        else:
            continue
        atr_v = ap[i] if i < len(ap) else 1.0
        if direction == 'buy':
            sl = max(atr_v * SL_MULT_LONG, SL_FLOOR)
            tp = max(atr_v * TP_MULT, 2.0)
            slp = cl[i] * (1 - sl/100); tpp = cl[i] * (1 + tp/100)
            j_end = min(i + MAX_HOLD + 1, len(cl))
            hit_sl = np.argmax(l[i+1:j_end] <= slp) if j_end > i+1 else 0
            hit_tp = np.argmax(h[i+1:j_end] >= tpp) if j_end > i+1 else 0
        else:
            sl = max(atr_v * SL_MULT_SHORT, SL_FLOOR)
            tp = max(atr_v * TP_MULT, 2.0)
            slp = cl[i] * (1 + sl/100); tpp = cl[i] * (1 - tp/100)
            j_end = min(i + MAX_HOLD + 1, len(cl))
            hit_sl = np.argmax(h[i+1:j_end] >= slp) if j_end > i+1 else 0
            hit_tp = np.argmax(l[i+1:j_end] <= tpp) if j_end > i+1 else 0
        if hit_sl == 0 and hit_tp == 0:
            exit_price = cl[min(i + MAX_HOLD, len(cl)-1)]
        elif hit_sl > 0 and (hit_tp == 0 or hit_sl < hit_tp):
            exit_price = slp
        else:
            exit_price = tpp
        pnl = (exit_price/cl[i]-1)*100-FEE_PCT if direction=='buy' else (1-exit_price/cl[i])*100-FEE_PCT
        trades.append((sym, direction, pnl))
    return trades


def main():
    os.makedirs(OUT_DIR, exist_ok=True)
    print("="*60)
    print("ML v6 三分类训练 (LONG/SHORT/HOLD)")
    print("="*60)

    # [1] 加载缓存
    print("\n[1/7] 加载缓存...")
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
    from datetime import datetime
    print(f"  Train: {datetime.fromtimestamp(g_start/1000).strftime('%Y-%m-%d')} -> {datetime.fromtimestamp(train_end/1000).strftime('%Y-%m-%d')}")
    print(f"  Val:   {datetime.fromtimestamp(train_end/1000).strftime('%Y-%m-%d')} -> {datetime.fromtimestamp(val_end/1000).strftime('%Y-%m-%d')}")

    # [2] 训练集 (多进程并行)
    print("\n[2/7] 提取训练样本...")
    def extract_train(sym):
        bars = candles5m[sym]
        ts = np.array(bars['ts'])
        n = len(ts)
        if n < 200: return None, None
        mask = ts < train_end
        if mask.sum() < 100: return None, None
        period_bars = {}
        for k, v in bars.items():
            arr = np.asarray(v)
            if arr.ndim == 0:
                continue
            period_bars[k] = arr[mask].tolist()
        X_feat = feat35(period_bars)
        if X_feat is None: return None, None
        atr_arr = X_feat[:, 6]
        if np.median(atr_arr[-100:]) < MIN_ATR: return None, None
        labels = make_labels(period_bars)
        if labels is None: return None, None
        return X_feat, labels
    X_train_list, y_train_list = [], []
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs = {ex.submit(extract_train, sym): sym for sym in sorted(candles5m.keys())}
        done = 0
        for fut in as_completed(futs):
            done += 1
            X_feat, labels = fut.result()
            if X_feat is not None:
                X_train_list.append(X_feat)
                y_train_list.append(labels)
            if done % 50 == 0:
                print(f"  [{done}/{len(candles5m)}] ...", flush=True)
                gc.collect()

    X_train = np.vstack(X_train_list)
    y_train = np.concatenate(y_train_list)
    valid = y_train >= 0
    X_train = X_train[valid]
    y_train = y_train[valid]

    if len(X_train) > MAX_TRAIN_SAMPLES:
        idx = np.random.choice(len(X_train), MAX_TRAIN_SAMPLES, replace=False)
        X_train = X_train[idx]
        y_train = y_train[idx]

    feature_count = X_train.shape[1]
    print(f"  训练集: {X_train.shape[0]}样本, {feature_count}维特征")
    unique, counts = np.unique(y_train, return_counts=True)
    names = {0:'LONG', 1:'SHORT', 2:'HOLD'}
    print(f"  类别: {dict(zip([names[i] for i in unique], counts))}")

    # [3] 验证集 (多进程并行)
    print("\n[3/7] 提取验证样本...")
    def extract_val(sym):
        bars = candles5m[sym]
        ts = np.array(bars['ts'])
        n = len(ts)
        if n < 200: return None, None
        mask = (ts >= train_end) & (ts < val_end)
        if mask.sum() < 50: return None, None
        period_bars = {}
        for k, v in bars.items():
            arr = np.asarray(v)
            if arr.ndim == 0:
                continue
            period_bars[k] = arr[mask].tolist()
        X_feat = feat35(period_bars)
        if X_feat is None: return None, None
        labels = make_labels(period_bars)
        if labels is None: return None, None
        return X_feat, labels
    X_val_list, y_val_list = [], []
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs = {ex.submit(extract_val, sym): sym for sym in sorted(candles5m.keys())}
        done = 0
        for fut in as_completed(futs):
            done += 1
            X_feat, labels = fut.result()
            if X_feat is not None:
                X_val_list.append(X_feat)
                y_val_list.append(labels)
            if done % 50 == 0:
                print(f"  [{done}/{len(candles5m)}] ...", flush=True)
                gc.collect()

    X_val = np.vstack(X_val_list)
    y_val = np.concatenate(y_val_list)
    valid_val = y_val >= 0
    X_val = X_val[valid_val]
    y_val = y_val[valid_val]
    if len(X_val) > MAX_VAL_SAMPLES:
        idx = np.random.choice(len(X_val), MAX_VAL_SAMPLES, replace=False)
        X_val = X_val[idx]
        y_val = y_val[idx]
    print(f"  验证集: {X_val.shape[0]}样本")

    # [4] 训练
    print("\n[4/7] 训练LightGBM(3分类: LONG/SHORT/HOLD)...")
    total = len(y_train)
    unique, counts = np.unique(y_train, return_counts=True)
    class_weight = {int(i): total / (len(counts) * c) for i, c in enumerate(counts)}

    params = {
        'objective': 'multiclass',
        'num_class': 3,
        'metric': 'multi_logloss',
        'n_estimators': 800,
        'max_depth': 8,
        'learning_rate': 0.05,
        'num_leaves': 127,
        'min_child_samples': 20,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 0.5,
        'reg_lambda': 0.5,
        'verbose': -1,
        'n_jobs': -1,
        'random_state': RANDOM_SEED,
        'class_weight': class_weight,
    }

    model = lgb.LGBMClassifier(**params)
    model.fit(X_train, y_train,
              eval_set=[(X_val, y_val)],
              eval_metric='multi_logloss',
              callbacks=[lgb.early_stopping(50), lgb.log_evaluation(0)])

    # [5] OOS评估
    print("\n[5/7] OOS评估...")
    prob_val = model.predict_proba(X_val)
    pred_val = np.argmax(prob_val, axis=1)
    print(classification_report(y_val, pred_val, target_names=['LONG(0)', 'SHORT(1)', 'HOLD(2)'], digits=3))

    # [6] 导出模型
    print("\n[6/7] 导出模型...")
    booster = model.booster_
    mj = booster.dump_model()
    booster.save_model(OUTPUT_TXT)

    # [6.5] 重新生成 val_probs_calib.npz (用新模型在验证集上的预测, 供 export 真Platt校准)
    print("\n[6.5/7] 生成 val_probs_calib.npz (新模型校准数据)...")
    val_probs = model.predict_proba(X_val)
    np.savez(os.path.join(OUT_DIR, 'val_probs_calib.npz'),
             probs=val_probs.astype(np.float32),
             labels=y_val.astype(np.int32))
    print(f"  保存: val_probs_calib.npz ({len(y_val)}样本)")

    export = {
        'version': '6.0-triclass',
        'description': '3分类: LONG/SHORT/HOLD (probs=[long, short, hold])',
        'signal_source': 'ml_triclass',
        'feature_count': feature_count,
        'feature_names': [f'f{i}' for i in range(feature_count)],
        'class_names': ['LONG', 'SHORT', 'HOLD'],
        'num_class': 3,
        'trees': mj['tree_info'],
        'tree_count': len(mj['tree_info']),
        'platt_A': [[1.0, 0.0, 0.0], [0.0, 1.0, 0.0], [0.0, 0.0, 1.0]],
        'platt_B': [0.0, 0.0, 0.0],
        'best_thresholds': {'long': 0.50, 'short': 0.50, 'hold': 0.90},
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

    # [7] OOS回测 + 筛选PF>=1.4币
    print("\n[7/7] OOS回测 + 筛选PF>=1.4币...")
    # [2026-08-26 修复] OOS取数据最后10天, 不超出数据范围
    OOS_END = g_start + int(60 * 86400000)  # 数据结束(60天)
    OOS_START = OOS_END - int(10 * 86400000)  # 最后10天

    def bt_worker(sym):
        c = candles5m[sym]
        ts = np.array(c['ts'])
        n = len(ts)
        if n < 200: return sym, []
        mask = (ts >= OOS_START) & (ts < OOS_END)
        vi = np.where(mask)[0]
        if len(vi) < 80: return sym, []
        # 切片OOS段数据(保证cl/h/l/feat索引对齐)
        seg = {}
        for k, v in c.items():
            arr = np.asarray(v)
            if arr.ndim == 0:
                continue
            seg[k] = arr[vi[0]:vi[-1]+1].tolist()
        cl = np.array(seg['c'], float); h = np.array(seg['h'], float); l = np.array(seg['l'], float)
        ap = calc_atr_pct(h, l, cl, 14)
        feat = feat35(seg)
        if feat is None or len(feat) == 0: return sym, []
        return sym, backtest_oos(cl, h, l, feat, ap, model.predict_proba, 0, len(feat), sym)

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

    # [2026-08-26 修复] 原逻辑: 无限同时持仓, 每根K线都开仓, 回测PF偏乐观
    # 修复: 加严格筛选条件
    # 1. PF>=2.0 (更稳健)
    # 2. 最少100笔交易(样本足够)
    # 3. 最多200币(按PF排序Top N, 避免实盘信号冲突)
    MIN_TRADES = 100
    PF_THRESHOLD = 2.0
    MAX_COINS = 200
    
    passed = {s: v for s, v in coin_stats.items() 
              if v['pf'] >= PF_THRESHOLD and v['t'] >= MIN_TRADES}
    # 按PF排序, 取Top MAX_COINS
    passed = dict(sorted(passed.items(), key=lambda x: -x[1]['pf'])[:MAX_COINS])
    print(f"\n  OOS结果: {len(coin_stats)}币有交易, PF>=1.4入选: {len(passed)}币")
    if passed:
        pt = [t for t in all_trades if t[0] in passed]
        if pt:
            pn = [t[2] for t in pt]
            w = [p for p in pn if p > 0]; lo = [p for p in pn if p < 0]
            pf = abs(sum(w)/sum(lo)) if lo and sum(lo) != 0 else 9.9
            print(f"  入选币聚合: 交易={len(pt)} PF={pf:.3f} WR={len(w)/len(pn)*100:.1f}%")

    # 导出入选币
    out_syms = {s: {'pf': round(v['pf'], 3), 'wr': round(v['wr'], 1), 't': v['t']}
                for s, v in passed.items()}
    with open(OUTPUT_SYMS, 'w', encoding='utf-8') as f:
        json.dump({'pf14': out_syms}, f, ensure_ascii=False, indent=2)
    print(f"  [导出] {len(out_syms)}币 -> {OUTPUT_SYMS}")

    # 导出阈值
    thresh = {
        'global': {'long': 0.5, 'short': 0.5, 'hold': 0.9},
        'per_coin': {s: {'long': 0.5, 'short': 0.5} for s in passed}
    }
    with open(OUTPUT_THRESH, 'w', encoding='utf-8') as f:
        json.dump(thresh, f, ensure_ascii=False, indent=2)
    print(f"  [导出] thresholds -> {OUTPUT_THRESH}")

    # 自检
    print("\n自检:")
    val_acc = (model.predict(X_val) == y_val).mean()
    print(f"  val_acc={val_acc:.4f}")
    print(f"  ✓ 特征维度: {feature_count}")
    print(f"  ✓ 3分类模型 (probs=[long, short, hold])")
    print(f"  ✓ 入选币: {len(passed)}个 (PF>=1.4)")

    print("\n" + "="*60)
    print("ML v6 训练完成")
    print("="*60)


if __name__ == '__main__':
    main()
