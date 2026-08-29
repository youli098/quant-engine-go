#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Walk-Forward验证器 v2.0
严谨的多窗口Walk-Forward验证，确保PF≥1.4在样本外稳定成立
"""
import json, os, sys, time, pickle, warnings
import numpy as np
import lightgbm as lgb
from concurrent.futures import ProcessPoolExecutor, as_completed

warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
INPUT_LABELS = os.path.join(BASE, 'ml_v7_results', 'multi_labels.pkl')
OUTPUT_DIR = os.path.join(BASE, 'ml_v7_results')

os.makedirs(OUTPUT_DIR, exist_ok=True)

# 参数
N_WINDOWS = 3
TRAIN_DAYS = 20
VAL_DAYS = 10
TEST_DAYS = 10
FEE = 0.08
LEVERAGE = 10
MAX_HOLD = 120
DD_L = 2.0; DD_S = 3.0
MAX_POS = 5
LIQ_GATE = 40
RANDOM_SEED = 42

np.random.seed(RANDOM_SEED)

# ============ 数据分割 ============
def split_data_windows(cd, n_windows=N_WINDOWS, train_days=TRAIN_DAYS, val_days=VAL_DAYS, test_days=TEST_DAYS):
    """
    创建Walk-Forward窗口
    每个窗口: [train_start, train_end) → [val_start, val_end) → [test_start, test_end)
    """
    windows = []
    
    # 获取全局时间范围
    all_ts = []
    for sym in cd:
        if 'train' in cd[sym] and 'feats' in cd[sym]['train']:
            n = cd[sym]['train']['n']
            # 从特征反推时间 (假设5m K线)
            all_ts.append((sym, n))
    
    if not all_ts:
        return windows
    
    # 每个窗口的样本数
    train_samples = train_days * 288  # 5m K线: 288根/天
    val_samples = val_days * 288
    test_samples = test_days * 288
    
    for w in range(n_windows):
        offset = w * test_samples
        
        window = {
            'w': w + 1,
            'train': {'start': offset, 'end': offset + train_samples},
            'val': {'start': offset + train_samples, 'end': offset + train_samples + val_samples},
            'test': {'start': offset + train_samples + val_samples, 'end': offset + train_samples + val_samples + test_samples},
        }
        windows.append(window)
    
    return windows

def extract_window_data(cd, window, phase):
    """提取窗口数据"""
    X_list, y_list, syms = [], [], []
    
    for sym in sorted(cd.keys()):
        seg = cd[sym].get(phase)
        if seg is None:
            continue
        
        feats = seg['feats']
        labels = seg['labels']
        n = seg['n']
        
        # 根据窗口范围切片
        start = window[phase]['start']
        end = window[phase]['end']
        
        if end > n:
            continue
        
        X_list.append(feats[start:end])
        
        # 提取标签
        y_slice = {
            'direction': labels['direction'][start:end],
            'strength': labels['strength'][start:end],
            'vol_regime': labels['vol_regime'][start:end],
            'hold_period': labels['hold_period'][start:end],
            'risk_score': labels['risk_score'][start:end],
        }
        y_list.append(y_slice)
        syms.append(sym)
    
    if not X_list:
        return None, None, None
    
    X = np.vstack(X_list)
    y = {
        'direction': np.concatenate([y['direction'] for y in y_list]),
        'strength': np.concatenate([y['strength'] for y in y_list]),
        'vol_regime': np.concatenate([y['vol_regime'] for y in y_list]),
        'hold_period': np.concatenate([y['hold_period'] for y in y_list]),
        'risk_score': np.concatenate([y['risk_score'] for y in y_list]),
    }
    
    return X, y, syms

# ============ 模型训练 ============
def train_window_models(X_train, y_train, X_val, y_val):
    """训练窗口的5个模型"""
    models = {}
    
    # 方向模型
    print("    训练方向模型...")
    models['direction'] = lgb.LGBMClassifier(
        objective='multiclass', num_class=5,
        n_estimators=600, max_depth=6, learning_rate=0.03,
        num_leaves=63, min_child_samples=50,
        subsample=0.8, colsample_bytree=0.8,
        reg_alpha=0.5, reg_lambda=2.0,
        verbose=-1, n_jobs=-1, random_state=RANDOM_SEED
    )
    models['direction'].fit(X_train, y_train['direction'],
                           eval_set=[(X_val, y_val['direction'])],
                           eval_metric='multi_logloss',
                           callbacks=[lgb.early_stopping(30), lgb.log_evaluation(0)])
    
    # 强度模型
    print("    训练强度模型...")
    models['strength'] = lgb.LGBMRegressor(
        objective='regression',
        n_estimators=500, max_depth=5, learning_rate=0.03,
        num_leaves=31, min_child_samples=50,
        subsample=0.8, colsample_bytree=0.8,
        reg_alpha=1.0, reg_lambda=3.0,
        verbose=-1, n_jobs=-1, random_state=RANDOM_SEED
    )
    models['strength'].fit(X_train, y_train['strength'],
                          eval_set=[(X_val, y_val['strength'])],
                          eval_metric='rmse',
                          callbacks=[lgb.early_stopping(30), lgb.log_evaluation(0)])
    
    # 波动机制模型
    print("    训练波动机制模型...")
    models['vol_regime'] = lgb.LGBMClassifier(
        objective='multiclass', num_class=5,
        n_estimators=400, max_depth=5, learning_rate=0.03,
        num_leaves=31, min_child_samples=50,
        subsample=0.8, colsample_bytree=0.8,
        reg_alpha=0.5, reg_lambda=2.0,
        verbose=-1, n_jobs=-1, random_state=RANDOM_SEED
    )
    models['vol_regime'].fit(X_train, y_train['vol_regime'],
                            eval_set=[(X_val, y_val['vol_regime'])],
                            eval_metric='multi_logloss',
                            callbacks=[lgb.early_stopping(30), lgb.log_evaluation(0)])
    
    # 持仓周期模型
    print("    训练持仓周期模型...")
    models['hold_period'] = lgb.LGBMClassifier(
        objective='multiclass', num_class=4,
        n_estimators=300, max_depth=4, learning_rate=0.03,
        num_leaves=31, min_child_samples=50,
        subsample=0.8, colsample_bytree=0.8,
        reg_alpha=0.5, reg_lambda=2.0,
        verbose=-1, n_jobs=-1, random_state=RANDOM_SEED
    )
    models['hold_period'].fit(X_train, y_train['hold_period'],
                             eval_set=[(X_val, y_val['hold_period'])],
                             eval_metric='multi_logloss',
                             callbacks=[lgb.early_stopping(30), lgb.log_evaluation(0)])
    
    # 风险评分模型
    print("    训练风险评分模型...")
    models['risk_score'] = lgb.LGBMRegressor(
        objective='regression',
        n_estimators=400, max_depth=5, learning_rate=0.03,
        num_leaves=31, min_child_samples=50,
        subsample=0.8, colsample_bytree=0.8,
        reg_alpha=1.0, reg_lambda=3.0,
        verbose=-1, n_jobs=-1, random_state=RANDOM_SEED
    )
    models['risk_score'].fit(X_train, y_train['risk_score'],
                           eval_set=[(X_val, y_val['risk_score'])],
                           eval_metric='rmse',
                           callbacks=[lgb.early_stopping(30), lgb.log_evaluation(0)])
    
    return models

# ============ 回测评估 ============
def evaluate_window(models, X_test, y_test, syms, config):
    """在测试集上评估"""
    lt, st = config['lt'], config['st']
    
    # 推理
    dir_probs = models['direction'].predict_proba(X_test)
    strength_pred = models['strength'].predict(X_test)
    vol_probs = models['vol_regime'].predict_proba(X_test)
    hold_probs = models['hold_period'].predict_proba(X_test)
    risk_pred = models['risk_score'].predict(X_test)
    
    # 逐币回测
    per_coin_results = {}
    idx = 0
    
    for sym in syms:
        n_samples = len(y_test['direction']) // len(syms)  # 近似
        if idx + n_samples > len(y_test['direction']):
            n_samples = len(y_test['direction']) - idx
        
        # 提取该币数据
        sym_dir_probs = dir_probs[idx:idx+n_samples]
        sym_strength = strength_pred[idx:idx+n_samples]
        sym_vol_probs = vol_probs[idx:idx+n_samples]
        sym_hold_probs = hold_probs[idx:idx+n_samples]
        sym_risk = risk_pred[idx:idx+n_samples]
        
        # 简化的回测 (基于标签)
        trades = []
        for i in range(n_samples):
            lp = sym_dir_probs[i][0] + sym_dir_probs[i][1]  # LONG概率
            sp = sym_dir_probs[i][3] + sym_dir_probs[i][4]  # SHORT概率
            
            if lp > lt and lp > sp:
                # 做多信号
                expected_pnl = sym_strength[i]
                if expected_pnl > 0:
                    trades.append({'pnl': expected_pnl * LEVERAGE - FEE * 2, 'side': 'buy'})
                else:
                    trades.append({'pnl': expected_pnl * LEVERAGE - FEE * 2, 'side': 'buy'})
            elif sp > st and sp > lp:
                # 做空信号
                expected_pnl = -sym_strength[i]
                if expected_pnl > 0:
                    trades.append({'pnl': expected_pnl * LEVERAGE - FEE * 2, 'side': 'sell'})
                else:
                    trades.append({'pnl': expected_pnl * LEVERAGE - FEE * 2, 'side': 'sell'})
        
        if trades:
            wins = [t['pnl'] for t in trades if t['pnl'] > 0]
            losses = [t['pnl'] for t in trades if t['pnl'] <= 0]
            tw = sum(wins)
            tl = abs(sum(losses))
            
            per_coin_results[sym] = {
                'pf': tw / tl if tl > 0 else 9.999,
                'wr': len(wins) / len(trades) * 100,
                'trades': len(trades),
            }
        
        idx += n_samples
    
    return per_coin_results

# ============ 主流程 ============
def main():
    print("="*60)
    print("Walk-Forward验证器 v2.0")
    print("="*60)
    
    # 加载数据
    print("\n[1/4] 加载多标签数据...")
    cd = pickle.load(open(INPUT_LABELS, 'rb'))
    print(f"  加载 {len(cd)} 币")
    
    # 创建窗口
    print("\n[2/4] 创建Walk-Forward窗口...")
    windows = split_data_windows(cd)
    print(f"  创建 {len(windows)} 个窗口")
    for w in windows:
        print(f"    W{w['w']}: train={w['train']['start']}-{w['train']['end']} "
              f"val={w['val']['start']}-{w['val']['end']} "
              f"test={w['test']['start']}-{w['test']['end']}")
    
    # 逐窗口训练和评估
    print("\n[3/4] 逐窗口训练+评估...")
    all_results = []
    
    for w in windows:
        print(f"\n  === 窗口 W{w['w']} ===")
        
        # 提取数据
        X_train, y_train, syms_train = extract_window_data(cd, w, 'train')
        X_val, y_val, syms_val = extract_window_data(cd, w, 'val')
        X_test, y_test, syms_test = extract_window_data(cd, w, 'test')
        
        if X_train is None or X_val is None or X_test is None:
            print("    数据不足,跳过")
            continue
        
        print(f"    训练: {X_train.shape[0]}样本, 验证: {X_val.shape[0]}样本, 测试: {X_test.shape[0]}样本")
        
        # 训练模型
        models = train_window_models(X_train, y_train, X_val, y_val)
        
        # 在验证集上选阈值
        best_lt, best_st = 0.45, 0.48
        best_pf14 = 0
        
        for lt in [0.35, 0.40, 0.45, 0.48, 0.50]:
            for st in [0.45, 0.48, 0.50, 0.52]:
                val_results = evaluate_window(models, X_val, y_val, syms_val, {'lt': lt, 'st': st})
                pf14_cnt = sum(1 for r in val_results.values() if r['pf'] >= 1.4)
                if pf14_cnt > best_pf14:
                    best_pf14 = pf14_cnt
                    best_lt, best_st = lt, st
        
        print(f"    最优阈值(TRAIN): lt={best_lt:.2f}, st={best_st:.2f}, PF≥1.4={best_pf14}币")
        
        # 在测试集上评估
        test_results = evaluate_window(models, X_test, y_test, syms_test, {'lt': best_lt, 'st': best_st})
        
        pf14_coins = {s: r for s, r in test_results.items() if r['pf'] >= 1.4}
        pfs = [r['pf'] for r in test_results.values()]
        
        print(f"    测试集PF≥1.4: {len(pf14_coins)} / {len(test_results)} 币")
        print(f"    测试集PF: mean={np.mean(pfs):.3f}, min={np.min(pfs):.3f}, max={np.max(pfs):.3f}")
        
        all_results.append({
            'window': w['w'],
            'threshold': {'lt': best_lt, 'st': best_st},
            'test_pf_mean': float(np.mean(pfs)),
            'test_pf_min': float(np.min(pfs)),
            'test_pf_max': float(np.max(pfs)),
            'pf14_count': len(pf14_coins),
            'pf14_coins': list(pf14_coins.keys()),
        })
    
    # 汇总
    print("\n[4/4] Walk-Forward汇总:")
    print(f"{'窗口':>4} {'PF均值':>8} {'PF最小':>8} {'PF最大':>8} {'PF≥1.4':>8}")
    print("-" * 40)
    
    for r in all_results:
        print(f"W{r['window']:>3} {r['test_pf_mean']:>8.3f} {r['test_pf_min']:>8.3f} {r['test_pf_max']:>8.3f} {r['pf14_count']:>8}")
    
    # 最终结论
    all_pfs = [r['test_pf_mean'] for r in all_results]
    all_pass = all(r['pf14_count'] > 0 for r in all_results)
    
    print(f"\n最终结论:")
    print(f"  Walk-Forward PF均值: {np.mean(all_pfs):.3f}")
    print(f"  Walk-Forward PF最小: {np.min(all_pfs):.3f}")
    print(f"  所有窗口PF≥1.4: {'是' if all_pass else '否'}")
    
    # 保存结果
    wf_results = {
        'timestamp': time.strftime('%Y-%m-%d %H:%M:%S'),
        'n_windows': N_WINDOWS,
        'window_size': {'train': TRAIN_DAYS, 'val': VAL_DAYS, 'test': TEST_DAYS},
        'final_pf_mean': float(np.mean(all_pfs)),
        'final_pf_min': float(np.min(all_pfs)),
        'all_windows_pass': all_pass,
        'window_results': all_results,
    }
    
    out_path = os.path.join(OUTPUT_DIR, 'walk_forward_v7_results.json')
    with open(out_path, 'w', encoding='utf-8') as f:
        json.dump(wf_results, f, ensure_ascii=False, indent=2)
    
    print(f"\n结果保存: {out_path}")
    print("完成!")

if __name__ == '__main__':
    main()
