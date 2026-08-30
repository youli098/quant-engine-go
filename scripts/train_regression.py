#!/usr/bin/env python3
"""
训练回归模型: 预测未来1小时涨跌幅(%)
特征: 对齐Go实盘35维因果特征 (feat_align.extract_ml_features_aligned)
标签: (c[i+FUTURE_BARS]/c[i]-1)*100 - FEE_PCT
输出: model_v6_reg.txt (LightGBM regression)
"""
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT_MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_reg.txt')

TRAIN_DAYS = 40; TEST_DAYS = 20; FUTURE_BARS = 12; FEE_PCT = 0.08; STRIDE = 3

def make_dataset(candles, g_start, g_end):
    feats, labels = [], []
    for sym in candles:
        c = candles[sym]
        if len(c.get('ts', [])) < 200: continue
        ts = np.array(c['ts'], int); o = np.array(c['o'], float); h = np.array(c['h'], float)
        l = np.array(c['l'], float); cl = np.array(c['c'], float); v = np.array(c.get('v', [0.0]*len(ts)), float)
        mask = (ts >= g_start) & (ts < g_end)
        vi = np.where(mask)[0]
        if len(vi) < 100: continue
        s, e = vi[0], vi[-1] + 1
        feat = extract_ml_features_aligned(ts[s:e], o[s:e], h[s:e], l[s:e], cl[s:e], v[s:e])
        if feat is None: continue
        feat = feat[:, :35]
        for i in range(50, len(feat) - FUTURE_BARS, STRIDE):
            if cl[i] <= 0: continue
            ret = (cl[i + FUTURE_BARS] / cl[i] - 1) * 100 - FEE_PCT
            feats.append(feat[i]); labels.append(ret)
    if not feats: return None, None
    return np.array(feats, dtype=np.float32), np.array(labels, dtype=np.float32)

def main():
    t0 = time.time()
    d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
    all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts', [])) > 100]
    g_start = min(all_ts)
    g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts', [])) > 100)
    
    # 单窗口训练（最快）
    tr_s = g_start + int(10 * 86400000)
    tr_e = tr_s + int(TRAIN_DAYS * 86400000)
    te_s = tr_e; te_e = te_s + int(TEST_DAYS * 86400000)
    
    print(f"训练集 {tr_s}-{tr_e}", flush=True)
    X_tr, y_tr = make_dataset(candles, tr_s, tr_e)
    if X_tr is None or len(X_tr) < 1000:
        print(f"训练数据不足: {len(X_tr) if X_tr is not None else 0}"); return
    print(f"训练样本: {len(X_tr)}", flush=True)
    
    X_te, y_te = make_dataset(candles, te_s, te_e)
    if X_te is None or len(X_te) < 500:
        print(f"测试数据不足"); return
    print(f"测试样本: {len(X_te)}", flush=True)
    
    params = {
        'objective': 'regression', 'metric': 'mae', 'learning_rate': 0.05,
        'num_leaves': 63, 'max_depth': 7, 'min_child_samples': 50,
        'subsample': 0.8, 'colsample_bytree': 0.8, 'reg_alpha': 0.1, 'reg_lambda': 0.1,
        'verbose': -1, 'n_jobs': -1,
    }
    train_data = lgb.Dataset(X_tr, label=y_tr)
    callbacks = [lgb.log_evaluation(0)]
    booster = lgb.train(params, train_data, num_boost_round=300, callbacks=callbacks)
    
    pred = booster.predict(X_te)
    mae = np.mean(np.abs(pred - y_te))
    rmse = np.sqrt(np.mean((pred - y_te)**2))
    corr = np.corrcoef(pred, y_te)[0, 1] if np.std(pred) > 0 and np.std(y_te) > 0 else 0.0
    
    # 交易模拟
    threshold = 0.2; trades = []
    for i in range(len(pred)):
        p = pred[i]; actual = y_te[i]
        if p > threshold: trades.append(actual)
        elif p < -threshold: trades.append(-actual)
    
    trades = np.array(trades) if trades else np.array([0])
    wr = np.mean(trades > 0) * 100
    wins = trades[trades > 0]; losses = trades[trades < 0]
    pf = abs(wins.sum() / losses.sum()) if len(losses) > 0 and losses.sum() != 0 else 9.9
    
    os.makedirs(os.path.dirname(OUT_MODEL), exist_ok=True)
    booster.save_model(OUT_MODEL)
    
    print(f"\n{'='*60}")
    print(f"回归模型训练完成")
    print(f"{'='*60}")
    print(f"MAE={mae:.3f}%  RMSE={rmse:.3f}%  Corr={corr:.3f}")
    print(f"预测均值={np.mean(pred):.3f}%  实际均值={np.mean(y_te):.3f}%")
    print(f"测试交易: {len(trades)}笔  WR={wr:.1f}%  PF={pf:.2f}")
    print(f"做多: {np.sum(pred > threshold)}  做空: {np.sum(pred < -threshold)}")
    print(f"保存: {OUT_MODEL}")
    print(f"耗时: {time.time()-t0:.0f}s")

if __name__ == '__main__':
    main()
