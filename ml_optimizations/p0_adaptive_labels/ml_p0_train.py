# -*- coding: utf-8 -*-
"""
P0 — 自适应标签实验
核心改动：标签从固定FUTURE_BARS=12 → 在[3,6,9,12,15,18]中取最优horizon
其他所有参数与v6基线完全一致
"""
import json, os, gc, sys
import numpy as np
import lightgbm as lgb
from sklearn.metrics import classification_report
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS_DIR = os.path.join(BASE, '..', '..', 'scripts')
sys.path.insert(0, SCRIPTS_DIR)
from feat_align import extract_ml_features_aligned
CACHE_5M = os.path.join(SCRIPTS_DIR, '.cache_5m_60d.json')
OUT_DIR = BASE
OUTPUT_MODEL = os.path.join(OUT_DIR, 'model_p0.json')
OUTPUT_TXT = os.path.join(OUT_DIR, 'model_p0.txt')
OUTPUT_SYMS = os.path.join(OUT_DIR, 'symbols_p0_full.json')
OUTPUT_THRESH = os.path.join(OUT_DIR, 'thresholds_p0.json')
OUTPUT_RESULTS = os.path.join(OUT_DIR, 'results_p0.json')

# === P0 核心参数 ===
FUTURE_BARS_LIST = [3, 6, 9, 12, 15, 18]  # 自适应horizon候选
MAX_HOLD_BARS = 18  # 最大持仓根数(对齐生产)

# === 与v6完全一致的参数 ===
TRAIN_DAYS = 40
VAL_DAYS = 10
FEE_PCT = 0.05  # OKX合约taker手续费0.05%
MIN_EDGE = 0.3  # 0.4→0.3：降低门槛，让更多样本可交易
MIN_ATR = 0.8
SAMPLE_STRIDE = 3
RANDOM_SEED = 42
MAX_TRAIN_SAMPLES = 800000
MAX_VAL_SAMPLES = 100000

# 回测参数 (对齐生产)
TP_MULT = 8.0
SL_FLOOR = 1.5
SL_CAP = 12.0
MAX_HOLD = 18

np.random.seed(RANDOM_SEED)


def calc_atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n)
    a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n):
        a[i] = (a[i-1] * (p-1) + tr[i]) / p
    return np.where(c > 0, a / c * 100, 0)


def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int)
    f = extract_ml_features_aligned(ts, c['o'], c['h'], c['l'], c['c'], c['v'])
    if f is None: return None
    return f[:n, :35]


def make_labels_adaptive(bars):
    """
    P0核心：自适应horizon标签
    对每个样本，在FUTURE_BARS_LIST中取最优收益作为标签
    同时记录最优horizon用于分析
    """
    n = len(bars['ts'])
    if n < MAX_HOLD_BARS + 50: return None, None
    c = np.array(bars['c'], dtype=np.float64)
    labels = np.full(n, -1, dtype=np.int32)
    horizons = np.full(n, 0, dtype=np.int32)
    
    for i in range(50, n - MAX_HOLD_BARS, SAMPLE_STRIDE):
        best_ret = -999
        best_dir = 2  # default HOLD
        best_h = 0
        
        for horizon in FUTURE_BARS_LIST:
            if i + horizon >= n:
                break
            ret_long = (c[i+horizon] / c[i] - 1) * 100 - FEE_PCT
            ret_short = (1 - c[i+horizon] / c[i]) * 100 - FEE_PCT
            
            if ret_long > best_ret:
                best_ret = ret_long
                best_dir = 0  # LONG
                best_h = horizon
            if ret_short > best_ret:
                best_ret = ret_short
                best_dir = 1  # SHORT
                best_h = horizon
        
        # 如果最优收益仍小于MIN_EDGE，标为HOLD
        if abs(best_ret) < MIN_EDGE:
            best_dir = 2
            best_h = 0
        
        labels[i] = best_dir
        horizons[i] = best_h
    
    return labels, horizons


def backtest_oos(cl, h, l, feat, ap, pred_fn, s, e, sym):
    """OOS回测, 严格对齐生产"""
    trades = []
    idx = np.arange(s, min(e, len(cl)-1))
    if len(idx) == 0: return trades
    feats_seg = feat[s:min(e, len(cl)-1)]
    probs = pred_fn(feats_seg)
    for k, i in enumerate(idx):
        lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
        thr_l = 0.50; thr_s = 0.50
        atr_v = ap[i] if i < len(ap) else 1.0
        if atr_v > 1.5:
            thr_l += 0.05; thr_s += 0.05
        if hp > 0.90: continue
        longP = (lp >= thr_l) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= thr_s) and (sp >= lp) and (sp >= hp)
        if not longP and not shortP: continue
        direction = 'buy' if longP else 'sell'
        conf = max(lp, sp)
        if conf > 0.7: sl_mult = 12.0
        elif conf > 0.55: sl_mult = 10.0
        elif conf > 0.4: sl_mult = 8.0
        else: sl_mult = 6.0
        sl_pct = min(max(atr_v * sl_mult, SL_FLOOR), SL_CAP)
        tp_pct = min(max(atr_v * TP_MULT, 2.0), SL_CAP)
        if direction == 'buy':
            slp = cl[i] * (1 - sl_pct/100); tpp = cl[i] * (1 + tp_pct/100)
            j_end = min(i + MAX_HOLD + 1, len(cl))
            hit_sl = np.argmax(l[i+1:j_end] <= slp) if j_end > i+1 else 0
            hit_tp = np.argmax(h[i+1:j_end] >= tpp) if j_end > i+1 else 0
        else:
            slp = cl[i] * (1 + sl_pct/100); tpp = cl[i] * (1 - tp_pct/100)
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
    print("="*60)
    print("P0 — 自适应标签实验")
    print("="*60)
    
    # [1] 加载缓存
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
    
    # [2] 训练集
    print("\n[2/6] 提取训练样本(自适应标签)...")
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
            if arr.ndim == 0: continue
            period_bars[k] = arr[mask].tolist()
        X_feat = feat35(period_bars)
        if X_feat is None: return None, None
        atr_arr = X_feat[:, 6]
        if np.median(atr_arr[-100:]) < MIN_ATR: return None, None
        labels, horizons = make_labels_adaptive(period_bars)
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
    
    # [3] 验证集
    print("\n[3/6] 提取验证样本...")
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
            if arr.ndim == 0: continue
            period_bars[k] = arr[mask].tolist()
        X_feat = feat35(period_bars)
        if X_feat is None: return None, None
        labels, _ = make_labels_adaptive(period_bars)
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
    
    # [4] 训练 (与v6完全一致的超参数)
    print("\n[4/6] 训练LightGBM(3分类)...")
    total = len(y_train)
    unique, counts = np.unique(y_train, return_counts=True)
    class_weight = {int(i): total / (len(counts) * c) for i, c in enumerate(counts)}
    
    params = {
        'objective': 'multiclass',
        'num_class': 3,
        'metric': 'multi_logloss',
        'n_estimators': 5000,
        'max_depth': 8,
        'learning_rate': 0.02,
        'num_leaves': 63,
        'min_child_samples': 50,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 1.0,
        'reg_lambda': 1.0,
        'verbose': -1,
        'n_jobs': -1,
        'random_state': RANDOM_SEED,
        'class_weight': class_weight,
    }
    
    model = lgb.LGBMClassifier(**params)
    model.fit(X_train, y_train,
              eval_set=[(X_val, y_val)],
              eval_metric='multi_logloss',
              callbacks=[lgb.early_stopping(200), lgb.log_evaluation(0)])
    
    # [5] OOS评估
    print("\n[5/6] OOS评估...")
    prob_val = model.predict_proba(X_val)
    pred_val = np.argmax(prob_val, axis=1)
    print(classification_report(y_val, pred_val, target_names=['LONG(0)', 'SHORT(1)', 'HOLD(2)'], digits=3))
    val_acc = (pred_val == y_val).mean()
    
    # 导出模型
    booster = model.booster_
    mj = booster.dump_model()
    booster.save_model(OUTPUT_TXT)
    
    export = {
        'version': 'p0_adaptive_labels',
        'description': 'P0: 自适应horizon标签 [3,6,9,12,15,18]',
        'feature_count': feature_count,
        'class_names': ['LONG', 'SHORT', 'HOLD'],
        'num_class': 3,
        'trees': mj['tree_info'],
        'tree_count': len(mj['tree_info']),
        'platt_A': [1.0, 1.0, 1.0],
        'platt_B': [0.0, 0.0, 0.0],
        'best_thresholds': {'long': 0.50, 'short': 0.50, 'hold': 0.70},
        'params': {
            'future_bars_list': FUTURE_BARS_LIST,
            'fee_pct': FEE_PCT,
            'min_edge': MIN_EDGE,
            'train_days': TRAIN_DAYS,
            'val_days': VAL_DAYS,
        }
    }
    with open(OUTPUT_MODEL, 'w', encoding='utf-8') as f:
        json.dump(export, f, ensure_ascii=False)
    print(f"  保存: {OUTPUT_MODEL} ({os.path.getsize(OUTPUT_MODEL)/1024/1024:.1f}MB)")
    print(f"  树数量: {booster.num_trees()}")
    
    # [6] OOS回测 + 筛选PF>=1.4币
    print("\n[6/6] OOS回测 + 筛选PF>=1.4币...")
    OOS_END = g_start + int(60 * 86400000)
    OOS_START = OOS_END - int(10 * 86400000)
    
    def bt_worker(sym):
        c = candles5m[sym]
        ts = np.array(c['ts'])
        n = len(ts)
        if n < 200: return sym, []
        mask = (ts >= OOS_START) & (ts < OOS_END)
        vi = np.where(mask)[0]
        if len(vi) < 80: return sym, []
        seg = {}
        for k, v in c.items():
            arr = np.asarray(v)
            if arr.ndim == 0: continue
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
    
    PF_THRESHOLD = 1.4
    MIN_TRADES = 10
    MAX_COINS = 200
    passed = {s: v for s, v in coin_stats.items()
              if v['pf'] >= PF_THRESHOLD and v['t'] >= MIN_TRADES}
    passed = dict(sorted(passed.items(), key=lambda x: -x[1]['pf'])[:MAX_COINS])
    
    print(f"\n  OOS结果: {len(coin_stats)}币有交易, PF>=1.4入选: {len(passed)}币")
    
    # 计算聚合指标
    if passed:
        pt = [t for t in all_trades if t[0] in passed]
        if pt:
            pn = [t[2] for t in pt]
            w = [p for p in pn if p > 0]
            lo = [p for p in pn if p < 0]
            pf = abs(sum(w)/sum(lo)) if lo and sum(lo) != 0 else 9.9
            wr = len(w)/len(pn)*100
            n_buy = sum(1 for t in pt if t[1]=='buy')
            n_sell = len(pt) - n_buy
            print(f"  入选币聚合: 交易={len(pt)} PF={pf:.3f} WR={wr:.1f}%")
            print(f"  买卖分布: buy={n_buy}({n_buy/len(pt)*100:.1f}%) sell={n_sell}({n_sell/len(pt)*100:.1f}%)")
            buy_sell_stats = {'buy': n_buy, 'sell': n_sell}
        else:
            pf = 0; wr = 0
    else:
        pf = 0; wr = 0
    
    # 保存入选币
    out_syms_dict = {s: {'pf': round(v['pf'], 3), 'wr': round(v['wr'], 1), 't': v['t']}
                     for s, v in passed.items()}
    with open(OUTPUT_SYMS, 'w', encoding='utf-8') as f:
        json.dump({'pf14': out_syms_dict}, f, ensure_ascii=False, indent=2)
    
    # 保存阈值
    thresh = {
        'global': {'long': 0.50, 'short': 0.50, 'hold': 0.9},
        'per_coin': {s: {'long': 0.50, 'short': 0.50} for s in passed}
    }
    with open(OUTPUT_THRESH, 'w', encoding='utf-8') as f:
        json.dump(thresh, f, ensure_ascii=False, indent=2)
    
    # 保存结果
    results = {
        'experiment': 'P0_adaptive_labels',
        'val_accuracy': float(val_acc),
        'oos_pf': float(pf),
        'oos_wr': float(wr),
        'oos_trades': len(pt) if passed else 0,
        'coins_passed': len(passed),
        'feature_count': feature_count,
        'tree_count': booster.num_trees(),
        'train_samples': int(X_train.shape[0]),
        'val_samples': int(X_val.shape[0]),
        'class_distribution': {names[int(i)]: int(c) for i, c in zip(unique, counts)},
        'buy_sell_distribution': buy_sell_stats,
    }
    with open(OUTPUT_RESULTS, 'w', encoding='utf-8') as f:
        json.dump(results, f, ensure_ascii=False, indent=2)
    
    print("\n" + "="*60)
    print(f"P0 实验完成")
    print(f"  val_acc={val_acc:.4f}")
    print(f"  OOS PF={pf:.3f}, WR={wr:.1f}%")
    print(f"  入选币: {len(passed)}")
    print("="*60)
    
    return results


if __name__ == '__main__':
    main()
