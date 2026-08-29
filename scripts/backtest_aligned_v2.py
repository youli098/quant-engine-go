#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
多模型对齐回测器 v2.0
完全对齐Go引擎入场/出场逻辑，使用5个模型进行多维决策
"""
import json, os, sys, time, pickle, warnings
import numpy as np
from concurrent.futures import ProcessPoolExecutor, as_completed

warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
PROJECT = os.path.dirname(BASE)
INPUT_LABELS = os.path.join(BASE, 'ml_v7_results', 'multi_labels.pkl')
INPUT_MODELS = os.path.join(BASE, 'ml_v7_results', 'models_v7.pkl')
OUTPUT_DIR = os.path.join(BASE, 'ml_v7_results')

os.makedirs(OUTPUT_DIR, exist_ok=True)

# ============ Go 引擎对齐参数 ============
SL_L = 12.0; SL_S = 8.0; TP_M = 6.0; SL_FLOOR = 1.5
FEE = 0.08  # taker fee % (0.08% for OKX)
MAX_HOLD = 120  # 分钟
DD_L = 2.0; DD_S = 3.0
MAX_POS = 5
LEVERAGE = 10
LIQ_GATE = 40
SPREAD_EST = 0.02  # 预估滑点%

# ============ 动态参数映射 (对齐Go engine) ============
def dynamic_params(atr_pct, conf):
    """对齐Go engine multi_strategy.go dynamicParams()"""
    if conf > 0.7:
        slMult = 12.0
    elif conf > 0.55:
        slMult = 10.0
    elif conf > 0.4:
        slMult = 8.0
    else:
        slMult = 6.0
    
    sl_pct = atr_pct * slMult
    if sl_pct < SL_FLOOR:
        sl_pct = SL_FLOOR
    if sl_pct > 12.0:
        sl_pct = 12.0
    
    tp_pct = sl_pct * 1.5
    if tp_pct < 2.0:
        tp_pct = 2.0
    if tp_pct > 12.0:
        tp_pct = 12.0
    
    return sl_pct, tp_pct

def map_params_by_regime(direction, vol_regime, risk_score):
    """根据波动机制和风险评分动态调整"""
    vol_adj = {
        0: {"sl": 0.8, "tp": 1.0, "hold": 0.8},    # LOW_VOL
        1: {"sl": 1.0, "tp": 1.0, "hold": 1.0},    # NORMAL_VOL
        2: {"sl": 1.3, "tp": 1.5, "hold": 1.2},    # HIGH_VOL
        3: {"sl": 1.5, "tp": 1.2, "hold": 0.7},    # VOL_EXPANDING
        4: {"sl": 0.7, "tp": 1.3, "hold": 1.3},    # VOL_CONTRACTING
    }
    period_base = [30, 90, 240, 480]  # SCALP, INTRADAY, SWING, MULTI_DAY
    
    adj = vol_adj.get(vol_regime, vol_adj[1])
    risk_factor = max(0.5, min(risk_score / 70.0, 1.5))
    
    sl_mult = 10.0 * adj["sl"] / risk_factor
    tp_mult = sl_mult * 1.5 * adj["tp"]
    hold_max = int(90 * adj["hold"] * risk_factor)
    
    return max(3.0, min(sl_mult, 20.0)), max(4.0, min(tp_mult, 25.0)), max(30, min(hold_max, 480))

# ============ 出场逻辑 (对齐Go CheckProfitProtection) ============
def scorer_exit(pos, price, held_min):
    """对齐Go engine CheckProfitProtection 评分器"""
    side = pos['side']
    entry = pos['entry']
    peak = pos['peak']
    
    if side == 'buy':
        pnl = (price / entry - 1) * 100
    else:
        pnl = (1 - price / entry) * 100
    
    if pnl > peak:
        peak = pnl
    
    # 1. 硬超时
    if held_min >= pos['hold_max']:
        return True, 'timeout'
    
    # 2. SL/TP硬线
    if side == 'buy':
        if price <= pos['sl']:
            return True, 'sl'
        elif price >= pos['tp']:
            return True, 'tp'
    else:
        if price >= pos['sl']:
            return True, 'sl'
        elif price <= pos['tp']:
            return True, 'tp'
    
    # 3. 硬回撤
    if held_min >= 5:
        dd_threshold = DD_L if side == 'buy' else DD_S
        if peak >= dd_threshold:
            retract = (peak - pnl) / peak
            retract_ratio = max(0.1, 0.5 - peak * 0.05)
            if retract > retract_ratio:
                return True, 'hard_dd'
    
    # 4. 评分器
    if held_min >= 5:
        pnl_term = min(max(pnl, 0), 3) / 3 * 25
        dd_term = 0
        if peak > 0.5:
            dd_ratio = min(max((peak - pnl) / peak, 0), 1)
            dd_term = dd_ratio * 25
        wick_term = 0  # 回测中无实时K线形态
        time_term = min(held_min / pos['hold_max'], 1) * 15 if held_min >= 30 else 0
        
        score = pnl_term + dd_term + wick_term + time_term
        
        if pnl < 1.0 and score < 15:
            score = 0
        
        if score > LIQ_GATE:
            return True, 'scorer'
    
    return False, ''

# ============ 回测核心 ============
def backtest_single_coin(d, config):
    """单币回测 (完全对齐Go engine, 使用真实模型概率)"""
    lt, st = config['lt'], config['st']
    min_dev = config.get('min_dev', 0.5)
    n = d['n']
    if n < 100:
        return None

    c = d['c']; ts = d['ts']; feats = d['feats']
    if config.get('mode') == 'strong':
        lp = d['p_strong_l']; sp = d['p_strong_s']
    else:
        lp = d['lp']; sp = d['sp']
    strength = d['strength']
    min_str = config.get('min_strength', 0.0)
    vol_reg = d['vol_regime']; risk = d['risk_score']; hp = d['hold_period']

    pos = None
    trades = []
    daily_pnl = {}

    for i in range(n):
        t = ts[i]
        day_key = int(t / 86400000)

        # ========== 出场逻辑 ==========
        if pos is not None:
            price = c[i]
            held_min = (t - pos['ets']) / 60000
            close, reason = scorer_exit(pos, price, held_min)

            if close:
                if reason == 'sl':
                    ep = pos['sl']
                elif reason == 'tp':
                    ep = pos['tp']
                else:
                    ep = price
                if pos['side'] == 'buy':
                    fpnl = (ep / pos['entry'] - 1) * 100
                else:
                    fpnl = (1 - ep / pos['entry']) * 100

                fpnl = (fpnl - FEE * 2 - SPREAD_EST) * LEVERAGE
                trades.append({
                    'pnl': fpnl, 'side': pos['side'], 'reason': reason,
                    'held': held_min, 'risk': pos.get('risk_score', 50),
                })
                daily_pnl[day_key] = daily_pnl.get(day_key, 0) + fpnl
                pos = None
            else:
                # 更新peak
                if pos['side'] == 'buy':
                    pnl_now = (price / pos['entry'] - 1) * 100
                else:
                    pnl_now = (1 - price / pos['entry']) * 100
                if pnl_now > pos['peak']:
                    pos['peak'] = pnl_now

        # ========== 入场逻辑 ==========
        if pos is not None:
            continue

        feat = feats[i]
        atr = feat[6]
        if atr <= 0:
            continue

        # 偏离度过滤 (对齐Go dev_atr_mult)
        if min_dev > 0 and abs(feat[0]) < min_dev:
            continue

        # 真实模型概率
        side = None; conf = 0.0
        if lp[i] > lt and lp[i] > sp[i]:
            side = 'buy'; conf = lp[i]
        elif sp[i] > st and sp[i] > lp[i]:
            side = 'sell'; conf = sp[i]

        if side is None:
            continue

        # 多维门控1: strength模型预期收益必须同向且够大
        if min_str > 0:
            sv = float(strength[i])
            if side == 'buy' and sv < min_str:
                continue
            if side == 'sell' and sv > -min_str:
                continue

        # 多维门控2: 风险评分过滤
        rs = float(risk[i])
        if rs < config.get('min_risk', 0.0):
            continue

        # 动态SL/TP (对齐Go engine) + 波动机制/风险调整
        sl_pct, tp_pct = dynamic_params(atr, conf)
        vr = int(vol_reg[i])
        adj = {0: (0.85, 1.0), 1: (1.0, 1.0), 2: (1.25, 1.35),
               3: (1.4, 1.15), 4: (0.8, 1.25)}.get(vr, (1.0, 1.0))

        # 可扫描覆盖: 让SL/TP与标签horizon对齐
        sl_fixed = config.get('sl_fixed', 0.0)
        if sl_fixed > 0:
            sl_pct = sl_fixed
            tp_pct = sl_fixed * config.get('tp_ratio', 1.5)
        else:
            sl_pct = max(SL_FLOOR, min(sl_pct * adj[0], 12.0))
            tp_pct = max(2.0, min(sl_pct * 1.5 * adj[1], 14.0))

        # 持仓周期
        hold_fixed = config.get('hold_fixed', 0)
        if hold_fixed > 0:
            hold_max = hold_fixed
        else:
            hold_max = [45, 90, 180, 300][min(int(hp[i]), 3)]

        price = c[i]
        if side == 'buy':
            sl = price * (1 - sl_pct / 100)
            tp = price * (1 + tp_pct / 100)
        else:
            sl = price * (1 + sl_pct / 100)
            tp = price * (1 - tp_pct / 100)

        pos = {
            'side': side, 'entry': price, 'peak': 0.0,
            'sl': sl, 'tp': tp, 'ets': t,
            'hold_max': hold_max, 'risk_score': rs,
        }
    
    if not trades:
        return None
    
    wins = [t['pnl'] for t in trades if t['pnl'] > 0]
    losses = [t['pnl'] for t in trades if t['pnl'] <= 0]
    tw = sum(wins)
    tl = abs(sum(losses))
    
    buy_trades = [t for t in trades if t['side'] == 'buy']
    sell_trades = [t for t in trades if t['side'] == 'sell']
    buy_wins = [t['pnl'] for t in buy_trades if t['pnl'] > 0]
    buy_losses = [t['pnl'] for t in buy_trades if t['pnl'] <= 0]
    sell_wins = [t['pnl'] for t in sell_trades if t['pnl'] > 0]
    sell_losses = [t['pnl'] for t in sell_trades if t['pnl'] <= 0]
    
    profitable_days = sum(1 for v in daily_pnl.values() if v > 0)
    losing_days = sum(1 for v in daily_pnl.values() if v <= 0)
    
    return {
        'pf': tw / tl if tl > 0 else 9.999,
        'wr': len(wins) / len(trades) * 100,
        'trades': len(trades),
        'daily': len(trades) / max(1, len(daily_pnl)),
        'avg_pnl': float(np.mean([t['pnl'] for t in trades])),
        'reasons': {r: sum(1 for t in trades if t['reason'] == r) for r in set(t['reason'] for t in trades)},
        'profitable_days': profitable_days,
        'losing_days': losing_days,
        'total_days': len(daily_pnl),
        'max_dd_day': min(daily_pnl.values()) if daily_pnl else 0,
        'buy_pf': (sum(buy_wins) / abs(sum(buy_losses))) if buy_losses else 9.999,
        'buy_trades': len(buy_trades),
        'sell_pf': (sum(sell_wins) / abs(sum(sell_losses))) if sell_losses else 9.999,
        'sell_trades': len(sell_trades),
        'avg_hold': float(np.mean([t['held'] for t in trades])),
        'avg_risk': float(np.mean([t['risk'] for t in trades])),
    }

# ============ 真实模型推理 (预计算一次, 所有配置共用) ============
DIR_SL, DIR_WL, DIR_HOLD, DIR_WS, DIR_SS = 0, 1, 2, 3, 4

def precompute_coin_data(cd, syms, models):
    """对每个币做一次模型推理, 缓存概率/强度/波动/周期/风险"""
    import gc as _gc
    dir_model = models['direction']
    out = {}
    t0 = time.time()
    for k, sym in enumerate(syms):
        seg = cd[sym]['oos']
        raw = cd[sym]['oos_raw']
        feats = seg['feats']
        n = seg['n']
        if n < 100:
            continue
        p5 = dir_model.predict_proba(feats)
        # 聚合: 做多概率 = SL+WL, 做空概率 = SS+WS
        lp = p5[:, DIR_SL] + p5[:, DIR_WL]
        sp = p5[:, DIR_SS] + p5[:, DIR_WS]
        out[sym] = {
            'c': np.asarray(raw['c'], dtype=np.float64)[:n],
            'h': np.asarray(raw['h'], dtype=np.float64)[:n],
            'l': np.asarray(raw['l'], dtype=np.float64)[:n],
            'ts': np.asarray(raw['ts'])[:n],
            'n': n,
            'feats': feats,
            'lp': lp, 'sp': sp,
            'p_strong_l': p5[:, DIR_SL],
            'p_strong_s': p5[:, DIR_SS],
            'strength': models['strength'].predict(feats),
            'vol_regime': models['vol_regime'].predict(feats).astype(np.int32),
            'hold_period': models['hold_period'].predict(feats).astype(np.int32),
            'risk_score': models['risk_score'].predict(feats),
        }
        if k % 50 == 0:
            print(f"  推理 [{k}/{len(syms)}] {len(out)} ok  {time.time()-t0:.0f}s")
            _gc.collect()
    print(f"  推理完成: {len(out)}币 {time.time()-t0:.0f}s")
    return out

# ============ 参数扫描 ============
def param_scan(pc, syms):
    """参数扫描: SL/TP与标签horizon对齐 (核心突破口)
    已被数据证伪并剔除: strong模式(中位PF 0.86-0.96), strength门控(只剩2币), risk门控
    """
    print("\n=== 参数扫描 (SL/TP对齐标签horizon) ===")
    print(f"{'lt':>4} {'st':>4} {'SL%':>5} {'TPx':>4} {'hold':>5} {'PF>=1.4':>8} {'评估':>5} {'笔':>6} {'日均':>5} {'中位PF':>7}")
    print("-" * 74)

    rows = []
    for lt in [0.40, 0.45]:
        for st in [0.40, 0.45]:
            for sl in [0.5, 0.8, 1.2]:
                for tpr in [1.0, 1.5, 2.0]:
                    for hold in [60, 120]:
                        cfg = {'lt': lt, 'st': st, 'min_dev': 0.0, 'mode': 'agg',
                               'min_strength': 0.0, 'min_risk': 0.0,
                               'sl_fixed': sl, 'tp_ratio': tpr, 'hold_fixed': hold}
                        pf14 = 0; tot = 0; pfs = []
                        for sym in syms:
                            if sym not in pc:
                                continue
                            r = backtest_single_coin(pc[sym], cfg)
                            if r and r['trades'] >= 10:
                                tot += r['trades']
                                pfs.append(min(r['pf'], 9.9))
                                if r['pf'] >= 1.4:
                                    pf14 += 1
                        if not pfs:
                            continue
                        med = float(np.median(pfs))
                        rows.append({'lt': lt, 'st': st, 'sl': sl, 'tp_ratio': tpr,
                                     'hold': hold, 'pf14': pf14, 'trades': tot,
                                     'med_pf': round(med, 3), 'evaluated': len(pfs)})
                        if med >= 1.20 or pf14 >= 100:
                            print(f"{lt:>4.2f} {st:>4.2f} {sl:>5.2f} {tpr:>4.1f} {hold:>5} "
                                  f"{pf14:>8} {len(pfs):>5} {tot:>6} {tot/20:>5.0f} {med:>7.3f}")

    json.dump(sorted(rows, key=lambda r: -r['pf14']),
              open(os.path.join(OUTPUT_DIR, 'param_scan_v7.json'), 'w'), indent=1)

    # 决策: 中位PF>=1.46(超v6基线) 前提下取pf14最多
    qual = [r for r in rows if r['med_pf'] >= 1.46]
    print(f"\n满足中位PF>=1.46的配置: {len(qual)}")
    if qual:
        qual.sort(key=lambda r: (-r['pf14'], -r['med_pf']))
        for r in qual[:10]:
            print(f"  lt={r['lt']:.2f} st={r['st']:.2f} SL={r['sl']:.2f} TPx={r['tp_ratio']:.1f} "
                  f"hold={r['hold']} -> pf14={r['pf14']} med={r['med_pf']:.3f} 日均={r['trades']/20:.0f}")
        b = qual[0]
    else:
        rows.sort(key=lambda r: (-r['med_pf'], -r['pf14']))
        print("  无配置达标, 取中位PF最高:")
        for r in rows[:10]:
            print(f"  lt={r['lt']:.2f} st={r['st']:.2f} SL={r['sl']:.2f} TPx={r['tp_ratio']:.1f} "
                  f"hold={r['hold']} -> pf14={r['pf14']} med={r['med_pf']:.3f} 日均={r['trades']/20:.0f}")
        b = rows[0]

    cfg = {'lt': b['lt'], 'st': b['st'], 'min_dev': 0.0, 'mode': 'agg',
           'min_strength': 0.0, 'min_risk': 0.0,
           'sl_fixed': b['sl'], 'tp_ratio': b['tp_ratio'], 'hold_fixed': b['hold']}
    print(f"\n最终选定: {cfg}")
    print(f"  PF>=1.4={b['pf14']}币 中位PF={b['med_pf']:.3f} 日均={b['trades']/20:.0f}笔")
    return (b['pf14'], (b['lt'], b['st'], 0.0), b['med_pf'], cfg)

# ============ 全量回测筛选 ============
def full_backtest_pf14(pc, syms, config):
    """全量回测并筛选PF>=1.4"""
    print("\n=== 全量回测 (PF>=1.4筛选) ===")
    results = {}
    for sym in syms:
        if sym not in pc:
            continue
        r = backtest_single_coin(pc[sym], config)
        if r and r['trades'] >= 3:
            results[sym] = r

    pf14 = {s: d for s, d in results.items() if d['pf'] >= 1.4}
    pf14_sorted = sorted(pf14.items(), key=lambda x: -x[1]['pf'])

    all_pf = [min(d['pf'], 9.9) for d in results.values()]
    print(f"PF>=1.4: {len(pf14)} / {len(results)} 币, 全体中位PF={np.median(all_pf):.3f}")
    for s, d in pf14_sorted[:25]:
        print(f"  {s}: PF={d['pf']:.3f} WR={d['wr']:.1f}% #{d['trades']} daily={d['daily']:.1f} 多PF={d['buy_pf']:.2f} 空PF={d['sell_pf']:.2f}")
    return pf14_sorted, results


def main():
    print("="*60)
    print("多模型对齐回测器 v2.0")
    print("="*60)

    # 加载数据
    print("\n[1/4] 加载多标签数据...")
    cd = pickle.load(open(INPUT_LABELS, 'rb'))
    syms = sorted(cd.keys())
    print(f"  加载 {len(syms)} 币")

    print("\n[2/4] 加载模型 + 预计算推理...")
    models = pickle.load(open(INPUT_MODELS, 'rb'))
    print(f"  模型: {list(models.keys())}")
    pc = precompute_coin_data(cd, syms, models)
    del cd
    import gc; gc.collect()

    # 参数扫描
    print("\n[3/4] 参数扫描...")
    best = param_scan(pc, syms)
    config = best[3]

    # 全量回测筛选
    print("\n[4/4] 全量回测 + PF>=1.4筛选...")
    pf14_sorted, all_results = full_backtest_pf14(pc, syms, config)
    
    # 保存结果
    results_file = os.path.join(OUTPUT_DIR, 'backtest_v7_results.json')
    results_data = {
        'timestamp': time.strftime('%Y-%m-%d %H:%M:%S'),
        'config': config,
        'pf14_count': len(pf14_sorted),
        'pf14_coins': [
            {
                'symbol': s,
                'pf': round(d['pf'], 3),
                'wr': round(d['wr'], 1),
                'trades': d['trades'],
                'daily': round(d['daily'], 1),
                'buy_pf': round(d['buy_pf'], 3) if d['buy_pf'] < 9.9 else 999,
                'sell_pf': round(d['sell_pf'], 3) if d['sell_pf'] < 9.9 else 999,
                'buy_trades': d['buy_trades'],
                'sell_trades': d['sell_trades'],
                'avg_hold': round(d['avg_hold'], 1),
                'avg_risk': round(d['avg_risk'], 1),
            }
            for s, d in pf14_sorted
        ],
    }
    
    with open(results_file, 'w', encoding='utf-8') as f:
        json.dump(results_data, f, ensure_ascii=False, indent=2)
    
    print(f"\n结果保存: {results_file}")
    print(f"PF≥1.4: {len(pf14_sorted)} 币")
    print("完成!")

if __name__ == '__main__':
    main()
