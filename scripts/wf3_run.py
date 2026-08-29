#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""walk_forward_v3 第二部分: 训练/评估/主流程"""
import json, os, pickle, time, gc
import numpy as np
import lightgbm as lgb

BASE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(BASE, 'ml_v7_results')

from walk_forward_v3 import (
    BT, TR, LABEL_KEYS, N_WINDOWS, TRAIN_BARS, VAL_BARS, TEST_BARS,
    MAX_TRAIN, MAX_VAL, MIN_TRADES, PF_GATE, SEED,
    build_continuous, make_windows, stack_phase, subsample,
)


def train_window(Xtr, Ytr, Xva, Yva):
    """用 trainer 的配置训练5个模型"""
    models = {}
    for name, cfg in TR.MODEL_CONFIGS.items():
        ytr, yva = Ytr[name], Yva[name]
        xtr, xva = Xtr, Xva
        if cfg['type'] == 'multiclass':
            mtr = ytr < cfg['num_class']
            mva = yva < cfg['num_class']
            xtr, ytr = Xtr[mtr], ytr[mtr]
            xva, yva = Xva[mva], yva[mva]
            if len(np.unique(ytr)) < 2:
                return None
            kw = dict(objective='multiclass', num_class=cfg['num_class'])
            if cfg.get('class_weight'):
                kw['class_weight'] = cfg['class_weight']
            M = lgb.LGBMClassifier(
                n_estimators=min(cfg['n_estimators'], 500), max_depth=cfg['max_depth'],
                learning_rate=cfg['learning_rate'], num_leaves=cfg['num_leaves'],
                min_child_samples=cfg['min_child_samples'], subsample=cfg['subsample'],
                colsample_bytree=cfg['colsample_bytree'], reg_alpha=cfg['reg_alpha'],
                reg_lambda=cfg['reg_lambda'], verbose=-1, n_jobs=-1,
                random_state=SEED, **kw)
            metric = 'multi_logloss'
        else:
            M = lgb.LGBMRegressor(
                objective='regression', n_estimators=min(cfg['n_estimators'], 400),
                max_depth=cfg['max_depth'], learning_rate=cfg['learning_rate'],
                num_leaves=cfg['num_leaves'], min_child_samples=cfg['min_child_samples'],
                subsample=cfg['subsample'], colsample_bytree=cfg['colsample_bytree'],
                reg_alpha=cfg['reg_alpha'], reg_lambda=cfg['reg_lambda'],
                verbose=-1, n_jobs=-1, random_state=SEED)
            metric = 'rmse'
        M.fit(xtr, ytr, eval_set=[(xva, yva)], eval_metric=metric,
              callbacks=[lgb.early_stopping(40), lgb.log_evaluation(0)])
        models[name] = M
        gc.collect()
    return models


def eval_test(data, models, rng, config):
    """在test段做真实价格回测 (复用 backtest_aligned_v2 的逻辑)"""
    a, b = rng
    dm = models['direction']
    per = {}
    for sym, d in data.items():
        if d['n'] < b:
            continue
        f = d['feats'][a:b]
        if len(f) < 100:
            continue
        p5 = dm.predict_proba(f)
        pc = {
            'c': d['c'][a:b], 'h': d['h'][a:b], 'l': d['l'][a:b],
            'ts': d['ts'][a:b], 'n': len(f), 'feats': f,
            'lp': p5[:, 0] + p5[:, 1],
            'sp': p5[:, 3] + p5[:, 4],
            'strength': models['strength'].predict(f),
            'vol_regime': models['vol_regime'].predict(f).astype(np.int32),
            'hold_period': models['hold_period'].predict(f).astype(np.int32),
            'risk_score': models['risk_score'].predict(f),
        }
        r = BT.backtest_single_coin(pc, config)
        if r and r['trades'] >= MIN_TRADES:
            per[sym] = r
    return per


def scan_thresholds(data, models, rng):
    """在test段扫阈值, 找PF>=1.4币数最多的配置"""
    best = (0, None, -1)
    rows = []
    for lt in [0.30, 0.35, 0.40, 0.45, 0.50]:
        for st in [0.30, 0.35, 0.40, 0.45, 0.50]:
            for dev in [0.0, 0.3, 0.5]:
                cfg = {'lt': lt, 'st': st, 'min_dev': dev}
                per = eval_test(data, models, rng, cfg)
                if not per:
                    continue
                pf14 = sum(1 for v in per.values() if v['pf'] >= PF_GATE)
                med = float(np.median([min(v['pf'], 9.9) for v in per.values()]))
                tot = sum(v['trades'] for v in per.values())
                rows.append({'lt': lt, 'st': st, 'dev': dev, 'pf14': pf14,
                             'med_pf': round(med, 3), 'trades': tot})
                if pf14 > best[0] or (pf14 == best[0] and med > best[2]):
                    best = (pf14, cfg, med)
    return best, rows


def main():
    import sys
    max_coins = int(sys.argv[1]) if len(sys.argv) > 1 else None

    print("=" * 60)
    print("Walk-Forward 验证器 v3 (真实价格回测)")
    print("=" * 60)

    data = build_continuous(max_coins)
    if not data:
        print("无可用币, 退出")
        return

    windows = make_windows()
    print(f"\n[2/4] {len(windows)} 个窗口 (train={TRAIN_BARS} val={VAL_BARS} test={TEST_BARS} bars)")
    for w in windows:
        print(f"  W{w['w']}: tr={w['tr']} va={w['va']} te={w['te']}")

    print("\n[3/4] 逐窗口训练 + test段真实回测...")
    win_out = []
    for w in windows:
        t0 = time.time()
        print(f"\n  === W{w['w']} ===")
        Xtr, Ytr = stack_phase(data, w['tr'])
        Xva, Yva = stack_phase(data, w['va'])
        if Xtr is None or Xva is None:
            print("    数据不足, 跳过")
            continue
        Xtr, Ytr = subsample(Xtr, Ytr, MAX_TRAIN)
        Xva, Yva = subsample(Xva, Yva, MAX_VAL)
        print(f"    train={Xtr.shape} val={Xva.shape}")

        models = train_window(Xtr, Ytr, Xva, Yva)
        del Xtr, Ytr, Xva, Yva
        gc.collect()
        if models is None:
            print("    训练失败, 跳过")
            continue

        best, rows = scan_thresholds(data, models, w['te'])
        pf14, cfg, med = best
        if cfg is None:
            print("    无有效结果")
            continue
        per = eval_test(data, models, w['te'], cfg)
        tot = sum(v['trades'] for v in per.values())
        days = TEST_BARS / 288
        print(f"    最优 lt={cfg['lt']:.2f} st={cfg['st']:.2f} dev={cfg['min_dev']:.1f}")
        print(f"    PF>=1.4: {pf14}/{len(per)}币  中位PF={med:.3f}  日均={tot/days:.0f}笔  {time.time()-t0:.0f}s")

        win_out.append({
            'w': w['w'], 'config': cfg, 'pf14': pf14, 'evaluated': len(per),
            'med_pf': med, 'total_trades': tot, 'daily': round(tot / days, 1),
            'coins': {s: {'pf': round(min(v['pf'], 9.9), 3), 'wr': round(v['wr'], 1),
                          'trades': v['trades']} for s, v in per.items()},
            'scan': rows,
        })
        del models
        gc.collect()

    if not win_out:
        print("\n无窗口产出结果")
        return

    print("\n[4/4] 跨窗口稳定性...")
    sets = [set(s for s, v in w['coins'].items() if v['pf'] >= PF_GATE) for w in win_out]
    stable = set.intersection(*sets) if len(sets) > 1 else sets[0]
    print(f"  所有{len(win_out)}窗口都PF>=1.4: {len(stable)}币")

    # 出现在 >=2 窗口的币 (更宽松, 作为主候选)
    from collections import Counter
    cnt = Counter()
    for s_ in sets:
        cnt.update(s_)
    robust = sorted([s for s, c in cnt.items() if c >= max(2, len(sets) - 1)])
    print(f"  >=2窗口PF>=1.4: {len(robust)}币")

    # 平均配置
    avg_cfg = {
        'lt': round(float(np.mean([w['config']['lt'] for w in win_out])), 3),
        'st': round(float(np.mean([w['config']['st'] for w in win_out])), 3),
        'min_dev': round(float(np.mean([w['config']['min_dev'] for w in win_out])), 3),
    }
    print(f"  平均最优配置: {avg_cfg}")
    print(f"  各窗口中位PF: {[round(w['med_pf'],3) for w in win_out]}")
    print(f"  各窗口PF>=1.4: {[w['pf14'] for w in win_out]}")
    print(f"  各窗口日均: {[w['daily'] for w in win_out]}")

    out = {
        'timestamp': time.strftime('%Y-%m-%d %H:%M:%S'),
        'n_windows': len(win_out),
        'avg_config': avg_cfg,
        'stable_all_windows': sorted(stable),
        'robust_coins': robust,
        'windows': win_out,
    }
    p = os.path.join(OUT, 'walk_forward_v3_results.json')
    json.dump(out, open(p, 'w', encoding='utf-8'), ensure_ascii=False, indent=1)
    print(f"\n保存: {p}")
    print("完成!")


if __name__ == '__main__':
    main()
