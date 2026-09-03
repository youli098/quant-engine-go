# -*- coding: utf-8 -*-
"""
多周期特征回测实验 (增强版)
[2026-09-03] 验证: 5m 35维基底 + 1H/4H 多周期上下文(各3维=6维) -> 41维 能否提升 OOS PF.

本脚本严格围绕用户两道红线设计:
  [红线1 未来函数] MP_LEAK=1 时, 多周期对齐改用 searchsorted(side='left')(取>ts5m的最近bar=未来),
      制造未来泄漏对照组. 若泄漏版PF >> 正确对齐版, 则证明正确对齐无泄漏且特征真实有效.
  [红线2 过拟合] MP_MULTISEED=1 跑 [42,7,123] 三seed, 看PF是否都高且一致;
      MP_SLIP>0 在开/平仓价注入滑点, 逼近真实成交(排除理想成交下的PF虚高).

多周期 6 维 (全部百分比/归一化, 跨币可比, 无未来泄漏):
  f35 h1_dev_ema20 = (ema20(1H)-close(1H))/close*100   当前1H偏离
  f36 h1_rsi14     = RSI(14) on 1H
  f37 h1_atr_pct   = ATR%(14) on 1H                      长周期波动regime
  f38 h1_trend     = (ema20(1H)-ema50(1H))/ema50*100     1H趋势
  f39 h4_dev_ema20 = (ema20(4H)-close(4H))/close*100
  f40 h4_rsi14     = RSI(14) on 4H

对齐(无泄漏): 每根5m ts 取 <=ts 的最新1H/4H bar(前向填充), 指标只用该bar及之前数据.

环境变量:
  MP_MODE=35|41        特征维数(35=基线, 41=多周期)
  MP_SEED=42           单seed
  MP_MULTISEED=1       跑 [42,7,123] 三seed取均值/方差
  MP_SLIP=0.05         单边滑点百分比(0=理想成交). 成交成本≈2*slip+FEE_PCT
  MP_LEAK=1            未来泄漏对照(仅多周期对齐, 5m自身特征不受影响)
  MP_DEDUP=1           统计去重叠真实信号数(连续同向触发段合并=持仓互斥上界)
"""
import json, os, sys, gc
import numpy as np
import lightgbm as lgb
from datetime import datetime
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, BASE)
from ml_train_v6 import (make_labels, ema, ema_series, rsi, calc_atr_pct, feat35,
                         TRAIN_DAYS, VAL_DAYS, FUTURE_BARS, TB_WINDOW, FEE_PCT,
                         MIN_EDGE, MIN_ATR, SAMPLE_STRIDE, RANDOM_SEED,
                         MAX_TRAIN_SAMPLES, MAX_VAL_SAMPLES, TP_MULT, SL_FLOOR, SL_CAP, MAX_HOLD)
from feat_align import extract_ml_features_aligned

CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
CACHE_1H = os.path.join(BASE, '.cache_1H_60d.json')
CACHE_4H = os.path.join(BASE, '.cache_4H_60d.json')
OUT_DIR = os.path.join(BASE, 'ml_v6_results')
MODEL_BASE = os.path.join(OUT_DIR, 'model_v6.txt')  # 自举用当前部署版(35维)


# ---------- 多周期特征 ----------
def mp_features(ts5m, c1h, c4h, leak=False):
    """返回 (n,6) 多周期特征, 对齐到 ts5m.
    leak=False: 用 <=ts5m 最近bar(无未来泄漏);
    leak=True:  用 >ts5m 最近bar(未来泄漏对照)."""
    n = len(ts5m)
    out = np.zeros((n, 6), dtype=np.float64)
    ts5m = np.asarray(ts5m, int)
    if c1h and len(c1h.get('ts', [])) > 1:
        t1 = np.array(c1h['ts'], int); c1 = np.array(c1h['c'], float)
        h1 = np.array(c1h['h'], float); l1 = np.array(c1h['l'], float)
        e20 = ema_series(c1, 20); e50 = ema_series(c1, 50); r14 = rsi(c1, 14)
        a14 = calc_atr_pct(h1, l1, c1, 14)
        if leak:
            idx = np.searchsorted(t1, ts5m, side='left')   # 第一个 >= ts5m (未来)
            idx = np.minimum(idx, len(t1) - 1)
        else:
            idx = np.searchsorted(t1, ts5m, side='right') - 1  # 最后一个 <= ts5m
        m = idx >= 0
        jm = idx[m]
        out[m, 0] = np.where(c1[jm] != 0, (e20[jm] - c1[jm]) / c1[jm] * 100, 0.0)
        out[m, 1] = r14[jm]
        out[m, 2] = a14[jm]
        out[m, 3] = np.where(e50[jm] != 0, (e20[jm] - e50[jm]) / e50[jm] * 100, 0.0)
    if c4h and len(c4h.get('ts', [])) > 1:
        t4 = np.array(c4h['ts'], int); c4 = np.array(c4h['c'], float)
        h4 = np.array(c4h['h'], float); l4 = np.array(c4h['l'], float)
        e20b = ema_series(c4, 20); r14b = rsi(c4, 14)
        if leak:
            idx = np.searchsorted(t4, ts5m, side='left')
            idx = np.minimum(idx, len(t4) - 1)
        else:
            idx = np.searchsorted(t4, ts5m, side='right') - 1
        m = idx >= 0
        jm = idx[m]
        out[m, 4] = np.where(c4[jm] != 0, (e20b[jm] - c4[jm]) / c4[jm] * 100, 0.0)
        out[m, 5] = r14b[jm]
    return out


def feat41(bars5m, c1h, c4h, leak=False):
    n = len(bars5m['ts'])
    if n < 80:
        return None
    f5 = feat35(bars5m)
    if f5 is None:
        return None
    mp = mp_features(bars5m['ts'], c1h, c4h, leak)
    return np.concatenate([f5, mp[:n]], axis=1)


# ---------- 增强回测(支持滑点 + 去重叠) ----------
def backtest_oos_mp(cl, h, l, feat, ap, pred_fn, s, e, sym, slip=0.0, dedup=False):
    """返回 (trades, real_signals).
    - 默认(每根独立): 与ml_train_v6.backtest_oos一致(会放大笔数)
    - slip: 单边滑点比例, 开/平仓价各偏移一次 -> 成交成本≈2*slip+FEE_PCT
    - real_signals: 去重叠真实信号数(连续同向触发段合并=持仓互斥上界)"""
    trades = []; real_signals = 0; last_trig = 0
    idx = np.arange(s, min(e, len(cl) - 1))
    if len(idx) == 0:
        return trades, real_signals
    feats_seg = feat[s:min(e, len(cl) - 1)]
    probs = pred_fn(feats_seg)
    for k, i in enumerate(idx):
        lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
        thr_l = 0.50; thr_s = 0.50
        atr_v = ap[i] if i < len(ap) else 1.0
        if atr_v > 1.5:
            thr_l += 0.05; thr_s += 0.05
        if hp > 0.90:
            cur = 0
        else:
            longP = (lp >= thr_l) and (lp >= sp) and (lp >= hp)
            shortP = (sp >= thr_s) and (sp >= lp) and (sp >= hp)
            cur = 1 if longP else (2 if shortP else 0)
        # 去重叠真实信号: 方向变化或从中断恢复即新段
        if cur != 0 and cur != last_trig:
            real_signals += 1
        last_trig = 0 if cur == 0 else cur
        if cur == 0:
            continue
        direction = 'buy' if cur == 1 else 'sell'
        conf = max(lp, sp)
        if conf > 0.7: sl_mult = 12.0
        elif conf > 0.55: sl_mult = 10.0
        elif conf > 0.4: sl_mult = 8.0
        else: sl_mult = 6.0
        sl_pct = min(max(atr_v * sl_mult, SL_FLOOR), SL_CAP)
        tp_pct = min(max(atr_v * TP_MULT, 2.0), SL_CAP)
        if atr_v > 3.0: max_hold = 6
        elif atr_v > 2.0: max_hold = 10
        elif atr_v > 1.0: max_hold = 18
        else: max_hold = 30
        if direction == 'buy':
            entry = cl[i] * (1 + slip)
            slp = entry * (1 - sl_pct / 100); tpp = entry * (1 + tp_pct / 100)
            j_end = min(i + max_hold + 1, len(cl))
            hit_sl = np.argmax(l[i + 1:j_end] <= slp) if j_end > i + 1 else 0
            hit_tp = np.argmax(h[i + 1:j_end] >= tpp) if j_end > i + 1 else 0
        else:
            entry = cl[i] * (1 - slip)
            slp = entry * (1 + sl_pct / 100); tpp = entry * (1 - tp_pct / 100)
            j_end = min(i + max_hold + 1, len(cl))
            hit_sl = np.argmax(h[i + 1:j_end] >= slp) if j_end > i + 1 else 0
            hit_tp = np.argmax(l[i + 1:j_end] <= tpp) if j_end > i + 1 else 0
        if hit_sl == 0 and hit_tp == 0:
            raw_exit = cl[min(i + max_hold, len(cl) - 1)]
        elif hit_sl > 0 and (hit_tp == 0 or hit_sl < hit_tp):
            raw_exit = slp
        else:
            raw_exit = tpp
        exit_px = raw_exit * (1 - slip) if direction == 'buy' else raw_exit * (1 + slip)
        pnl = (exit_px / entry - 1) * 100 - FEE_PCT if direction == 'buy' \
            else (1 - exit_px / entry) * 100 - FEE_PCT
        trades.append((sym, direction, pnl))
    return trades, real_signals


def main():
    MODE = int(os.environ.get('MP_MODE', '41'))
    SEED = int(os.environ.get('MP_SEED', '42'))
    SLIP = float(os.environ.get('MP_SLIP', '0')) / 100.0
    LEAK = os.environ.get('MP_LEAK', '0') == '1'
    DEDUP = os.environ.get('MP_DEDUP', '0') == '1'
    MULTISEED = os.environ.get('MP_MULTISEED', '0') == '1'
    WF = os.environ.get('MP_WF', '0') == '1'
    seeds = [42, 7, 123] if MULTISEED else [SEED]
    tag = f"MODE={MODE} slip={SLIP*100:.3f}% leak={LEAK} dedup={DEDUP} seeds={seeds}"
    print("=" * 60)
    print("多周期实验(增强) ", tag)
    print("=" * 60)

    # [1] 加载缓存(一次)
    candles5m = json.load(open(CACHE_5M, encoding='utf-8'))['candles']
    candles1H = json.load(open(CACHE_1H, encoding='utf-8'))['candles'] if os.path.exists(CACHE_1H) else {}
    candles4H = json.load(open(CACHE_4H, encoding='utf-8'))['candles'] if os.path.exists(CACHE_4H) else {}
    print(f"  5m:{len(candles5m)} 1H:{len(candles1H)} 4H:{len(candles4H)}")
    all_ts = [candles5m[s]['ts'][0] for s in candles5m if len(candles5m[s].get('ts', [])) > 100]
    g_start = min(all_ts)
    last_ts = max(candles5m[s]['ts'][-1] for s in candles5m if len(candles5m[s].get('ts', [])) > 100)
    span_days = (last_ts - g_start) / 86400000.0
    print(f"  数据跨度: {span_days:.2f} 天")

    # ---- walk-forward 折叠定义 ----
    # 每项 = (训练天数, 验证天数, 测试窗起始日, 测试窗结束日)，均相对 g_start
    # 扩张窗口(expanding window)：训练集随时间推移不断变长，测试窗互不重叠。
    # 目的：检验边缘是否只在某一段行情(regime)成立。若各折叠 PF 都高且一致
    #       → 排除整窗 regime 过拟合；若只有某一段高 → 说明是窗口运气。
    if WF:
        FOLDS = [
            (32, 6, 38, 45),
            (39, 6, 45, 52),
            (46, 6, 52, 59),
            (53, 5, 59, span_days),
        ]
    else:
        FOLDS = [(TRAIN_DAYS, VAL_DAYS, 50, 60)]

    def windows(fold):
        tr_d, va_d, ts_d, te_d = fold
        tr_end = g_start + int(tr_d * 86400000)
        va_end = tr_end + int(va_d * 86400000)
        o_s = g_start + int(ts_d * 86400000)
        o_e = g_start + int(te_d * 86400000)
        assert o_s >= va_end, f"OOS/VAL重叠 fold={fold}"
        return tr_end, va_end, o_s, o_e

    def feat_fn(bars5m, c1h, c4h):
        return feat41(bars5m, c1h, c4h, LEAK) if MODE == 41 else feat35(bars5m)

    def run_mode(seed, fold, fi=0):
        train_end, val_end, OOS_START, OOS_END = windows(fold)
        print(f"\n----- fold{fi} seed={seed} | train={fold[0]}d val={fold[1]}d "
              f"test=[第{fold[2]:.1f}d, 第{fold[3]:.1f}d) -----")
        np.random.seed(seed)
        # [2] 训练样本
        def extract_train(sym):
            bars = candles5m[sym]; ts = np.array(bars['ts']); n = len(ts)
            if n < 200: return None
            mask = ts < train_end
            if mask.sum() < 100: return None
            period_bars = {k: np.asarray(v)[mask].tolist() for k, v in bars.items() if np.asarray(v).ndim > 0}
            c1h = candles1H.get(sym); c4h = candles4H.get(sym)
            X_feat = feat_fn(period_bars, c1h, c4h)
            if X_feat is None: return None
            atr_arr = X_feat[:, 6]
            if np.median(atr_arr[-100:]) < MIN_ATR: return None
            return X_feat, period_bars, atr_arr
        train_data = []
        with ThreadPoolExecutor(max_workers=32) as ex:
            futs = {ex.submit(extract_train, s): s for s in sorted(candles5m.keys())}
            for fut in as_completed(futs):
                r = fut.result()
                if r is not None: train_data.append(r)
        # 自举: 35维模型定 slMult
        self_booster = lgb.Booster(model_file=MODEL_BASE)
        def get_conf(X_feat):
            p = self_booster.predict(X_feat[:, :35])
            return np.maximum(p[:, 0], p[:, 1])
        X_train_list, y_train_list = [], []
        for X_feat, period_bars, atr_arr in train_data:
            labels = make_labels(period_bars, atr_arr, get_conf(X_feat))
            if labels is not None:
                X_train_list.append(X_feat); y_train_list.append(labels)
        del train_data
        X_train = np.vstack(X_train_list); y_train = np.concatenate(y_train_list)
        valid = y_train >= 0; X_train = X_train[valid]; y_train = y_train[valid]
        if len(X_train) > MAX_TRAIN_SAMPLES:
            idx = np.random.choice(len(X_train), MAX_TRAIN_SAMPLES, replace=False)
            X_train = X_train[idx]; y_train = y_train[idx]
        fc = X_train.shape[1]
        # [3] 验证样本
        def extract_val(sym):
            bars = candles5m[sym]; ts = np.array(bars['ts']); n = len(ts)
            if n < 200: return None
            mask = (ts >= train_end) & (ts < val_end)
            if mask.sum() < 50: return None
            period_bars = {k: np.asarray(v)[mask].tolist() for k, v in bars.items() if np.asarray(v).ndim > 0}
            X_feat = feat_fn(period_bars, candles1H.get(sym), candles4H.get(sym))
            if X_feat is None: return None
            return X_feat, period_bars, X_feat[:, 6]
        val_data = []
        with ThreadPoolExecutor(max_workers=32) as ex:
            futs = {ex.submit(extract_val, s): s for s in sorted(candles5m.keys())}
            for fut in as_completed(futs):
                r = fut.result()
                if r is not None: val_data.append(r)
        X_val_list, y_val_list = [], []
        for X_feat, period_bars, atr_arr in val_data:
            labels = make_labels(period_bars, atr_arr, get_conf(X_feat))
            if labels is not None:
                X_val_list.append(X_feat); y_val_list.append(labels)
        del val_data
        X_val = np.vstack(X_val_list); y_val = np.concatenate(y_val_list)
        valid_val = y_val >= 0; X_val = X_val[valid_val]; y_val = y_val[valid_val]
        # [4] 训练
        total = len(y_train); uniq, counts = np.unique(y_train, return_counts=True)
        class_weight = {int(i): total / (len(counts) * c) for i, c in enumerate(counts)}
        params = dict(objective='multiclass', num_class=3, metric='multi_logloss',
                      n_estimators=1500, max_depth=8, learning_rate=0.05, num_leaves=127,
                      min_child_samples=20, subsample=0.8, colsample_bytree=0.8,
                      reg_alpha=0.5, reg_lambda=0.5, verbose=-1, n_jobs=-1,
                      random_state=seed, class_weight=class_weight)
        model = lgb.LGBMClassifier(**params)
        model.fit(X_train, y_train, eval_set=[(X_val, y_val)], eval_metric='multi_logloss',
                  callbacks=[lgb.early_stopping(50), lgb.log_evaluation(0)])
        booster = model.booster_
        booster.save_model(os.path.join(BASE, f'exp_mp_model_{MODE}_{seed}_f{fi}.txt'))

        # [5] OOS回测(全段 + 前后半段), 含真实信号统计
        def bt_worker(sym, oos_s, oos_e):
            c = candles5m[sym]; ts = np.array(c['ts']); n = len(ts)
            if n < 200: return sym, [], 0
            mask = (ts >= oos_s) & (ts < oos_e)
            vi = np.where(mask)[0]
            if len(vi) < 80: return sym, [], 0
            seg = {k: np.asarray(v)[vi[0]:vi[-1] + 1].tolist() for k, v in c.items() if np.asarray(v).ndim > 0}
            cl = np.array(seg['c'], float); h = np.array(seg['h'], float); l = np.array(seg['l'], float)
            ap = calc_atr_pct(h, l, cl, 14)
            c1h = candles1H.get(sym); c4h = candles4H.get(sym)
            feat = feat_fn(seg, c1h, c4h)
            if feat is None or len(feat) == 0: return sym, [], 0
            tr, rs = backtest_oos_mp(cl, h, l, feat, ap, model.predict_proba, 0, len(feat), sym, SLIP, DEDUP)
            return sym, tr, rs

        def run_oos(oos_s, oos_e, label):
            all_trades = []; coin_stats = {}; all_real = 0
            with ThreadPoolExecutor(max_workers=32) as ex:
                futs = [ex.submit(bt_worker, s, oos_s, oos_e) for s in sorted(candles5m.keys())]
                for fut in as_completed(futs):
                    sym, tr, rs = fut.result()
                    all_trades.extend(tr)
                    all_real += rs
                    if len(tr) >= 3:
                        pn = [t[2] for t in tr]
                        w = [p for p in pn if p > 0]; lo = [p for p in pn if p < 0]
                        pf = abs(sum(w) / sum(lo)) if lo and sum(lo) != 0 else 9.9
                        coin_stats[sym] = {'t': len(tr), 'pf': pf, 'wr': len(w) / len(pn) * 100}
            PF_THRESHOLD = 1.4; MIN_TRADES = 10; MAX_COINS = 200
            passed = {s: v for s, v in coin_stats.items() if v['pf'] >= PF_THRESHOLD and v['t'] >= MIN_TRADES}
            passed = dict(sorted(passed.items(), key=lambda x: -x[1]['pf'])[:MAX_COINS])
            agg_pf = wr = 0.0
            if passed and all_trades:
                pt = [t for t in all_trades if t[0] in passed]
                pn = [t[2] for t in pt]; w = [p for p in pn if p > 0]; lo = [p for p in pn if p < 0]
                agg_pf = abs(sum(w) / sum(lo)) if lo and sum(lo) != 0 else 9.9
                wr = len(w) / len(pn) * 100 if pn else 0.0
            # [重要] 全币种聚合, 不做任何入选筛选
            # 上面的 passed 是"按测试窗自身PF挑币" → 组合层面存在选择偏差(挑到的是该窗口表现最好的币),
            # 会让 PF 虚高。全币种口径才是无偏估计: 等价于"信号来了就交易, 不做事后挑币"。
            all_pf = all_wr = 0.0
            if all_trades:
                apn = [t[2] for t in all_trades]
                aw = [p for p in apn if p > 0]; al = [p for p in apn if p < 0]
                all_pf = abs(sum(aw) / sum(al)) if al and sum(al) != 0 else 9.9
                all_wr = len(aw) / len(apn) * 100 if apn else 0.0
            print(f"  [{label}] 入选{len(passed)}币 PF={agg_pf:.3f} WR={wr:.1f}% 总笔数={len(all_trades)} 去重叠信号≈{all_real}")
            print(f"      └ 全币种无筛选: PF={all_pf:.3f} WR={all_wr:.1f}% ({len(all_trades)}笔 / {len(coin_stats)}币)")
            # 入选比统计: ncoins=有交易的币数(≥3笔), qualified=满足 PF≥1.4且≥10笔的币数(未截断)
            # passed 被 MAX_COINS 截断过, qualified 才是真实通过率
            ncoins = len(coin_stats)
            qualified = len([s for s, v in coin_stats.items()
                             if v['pf'] >= PF_THRESHOLD and v['t'] >= MIN_TRADES])
            return agg_pf, len(passed), len(all_trades), wr, all_real, all_pf, all_wr, ncoins, qualified

        pf_full, np_full, nt_full, wr_full, rs_full, allpf, allwr, ncoins, qualified = run_oos(OOS_START, OOS_END, f'fold{fi}测试窗')
        if WF:
            # walk-forward 下每个折叠本身就是独立时间段，再切半段无意义(且省 2/3 回测耗时)
            pf_h1 = pf_h2 = pf_full
        else:
            half = int(5 * 86400000)
            pf_h1, _, _, _, _, _, _, _, _ = run_oos(OOS_START, OOS_START + half, '前半[50d,55d)')
            pf_h2, _, _, _, _, _, _, _, _ = run_oos(OOS_START + half, OOS_END, '后半[55d,60d)')
        return dict(seed=seed, dims=fc, pf_full=pf_full, pf_first=pf_h1, pf_second=pf_h2,
                    passed=np_full, traded=nt_full, wr=wr_full, real_signals=rs_full,
                    all_pf=allpf, all_wr=allwr, ncoins=ncoins, qualified=qualified)

    results = []
    for fi, fold in enumerate(FOLDS):
        for sd in seeds:
            r = run_mode(sd, fold, fi)
            r['fold'] = fi
            r['fold_def'] = list(fold)
            results.append(r)

    pfs = [r['pf_full'] for r in results]
    if WF:
        print("\n" + "=" * 62)
        print(f">>> WALK-FORWARD 汇总  MODE={MODE} (扩张窗口, {len(FOLDS)}折叠, 测试窗互不重叠)")
        print("=" * 62)
        for r in results:
            fd = r['fold_def']
            rate = 100.0 * r['qualified'] / r['ncoins'] if r['ncoins'] else 0.0
            print(f"  fold{r['fold']} 测试窗[第{fd[2]:.1f}d,第{fd[3]:.1f}d)  入选{r['passed']}币 PF={r['pf_full']:.3f} "
                  f"WR={r['wr']:.1f}% | 全币种PF={r['all_pf']:.3f} WR={r['all_wr']:.1f}% | 真实信号{r['real_signals']}")
            print(f"        入选比: {r['qualified']}/{r['ncoins']} = {rate:.1f}% "
                  f"(合格{r['qualified']}币, 取PF最高{r['passed']}币; 有交易{r['ncoins']}币)")
        print(f"  {'-'*58}")
        print(f"  跨折叠 入选口径: 均值={np.mean(pfs):.3f} 标准差={np.std(pfs):.3f} "
              f"最小={min(pfs):.3f} 最大={max(pfs):.3f}")
        apfs = [r['all_pf'] for r in results]
        print(f"  跨折叠 全币种口径: 均值={np.mean(apfs):.3f} 标准差={np.std(apfs):.3f} "
              f"最小={min(apfs):.3f} 最大={max(apfs):.3f}")
        print(f"  (入选口径含'按测试窗PF挑币'的选择偏差, 会虚高; 全币种口径无偏, 更接近实盘)")
        stable = np.std(pfs) < 0.25 * max(np.mean(pfs), 1e-9)
        print(f"  判定: {'各折叠一致(标准差<均值25%) → regime 稳健' if stable else '折叠间差异大 → 疑似 regime 运气/窗口依赖'}")
    elif MULTISEED:
        print(f"\n>>> MODE={MODE} 三seed PF: {pfs} 均值={np.mean(pfs):.3f} 标准差={np.std(pfs):.3f}")
    else:
        print(f"\n>>> MODE={MODE} seed={seeds[0]} PF全段={pfs[0]:.3f} "
              f"前半={results[0]['pf_first']:.3f} 后半={results[0]['pf_second']:.3f}")

    out = {
        'mode': MODE, 'leak': LEAK, 'slip_pct': SLIP * 100, 'dedup': DEDUP,
        'walk_forward': WF, 'folds': [list(f) for f in FOLDS],
        'seeds': seeds, 'dims': results[0]['dims'],
        'pf_full': pfs, 'pf_mean': float(np.mean(pfs)), 'pf_std': float(np.std(pfs)),
        'pf_min': float(min(pfs)), 'pf_max': float(max(pfs)),
        'pf_first': [r['pf_first'] for r in results],
        'pf_second': [r['pf_second'] for r in results],
        'all_pf': [r['all_pf'] for r in results], 'all_wr': [r['all_wr'] for r in results],
        'ncoins': [r['ncoins'] for r in results], 'qualified': [r['qualified'] for r in results],
        'select_rate': [round(100.0 * r['qualified'] / r['ncoins'], 2) if r['ncoins'] else 0.0
                        for r in results],
        'passed': [r['passed'] for r in results],
        'traded': [r['traded'] for r in results],
        'real_signals': [r['real_signals'] for r in results],
        'wr': [r['wr'] for r in results],
    }
    fn = (f'exp_mp_mode{MODE}_slip{SLIP*100:.2f}_leak{int(LEAK)}_dedup{int(DEDUP)}'
          f'_wf{int(WF)}_result.json')
    with open(os.path.join(BASE, fn), 'w') as f:
        json.dump(out, f, indent=2)
    print(f"  [导出] {fn}")


if __name__ == '__main__':
    main()
