#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
做空-only 诊断 (lt=9.9 永远不做多)
目的: 确认做空子集是否能独立超越 v6 基线(151币/中位PF 1.46)
对齐 v6 口径: >=3笔 和 >=10笔 双口径公平对比
"""
import json, os, pickle, time, gc
import numpy as np
import importlib.util

BASE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(BASE, 'ml_v7_results')

spec = importlib.util.spec_from_file_location('bt', os.path.join(BASE, 'backtest_aligned_v2.py'))
BT = importlib.util.module_from_spec(spec)
spec.loader.exec_module(BT)


def build():
    print("[1/3] 加载 + 预计算推理...")
    cd = pickle.load(open(os.path.join(OUT, 'multi_labels.pkl'), 'rb'))
    models = pickle.load(open(os.path.join(OUT, 'models_v7.pkl'), 'rb'))
    syms = sorted(cd.keys())
    pc = BT.precompute_coin_data(cd, syms, models)
    del cd, models
    gc.collect()
    return pc, sorted(pc.keys())


def evalcfg(pc, syms, cfg, min_tr):
    pf14 = 0; tot = 0; pfs = []; wrs = []
    for s in syms:
        r = BT.backtest_single_coin(pc[s], cfg)
        if r and r['trades'] >= min_tr:
            tot += r['trades']
            pfs.append(min(r['pf'], 9.9))
            wrs.append(r['wr'])
            if r['pf'] >= 1.4:
                pf14 += 1
    if not pfs:
        return None
    return {'pf14': pf14, 'evaluated': len(pfs), 'trades': tot,
            'med_pf': round(float(np.median(pfs)), 3),
            'med_wr': round(float(np.median(wrs)), 1),
            'daily': round(tot / 20, 1)}


def main():
    pc, syms = build()
    print(f"  {len(syms)} 币\n")

    print("[2/3] 做空-only 扫描 (lt=9.9)")
    hdr = f"{'st':>5} {'SL%':>5} {'TPx':>4} {'hold':>5} | {'PF14@3':>7} {'中位PF@3':>9} {'币@3':>5} {'WR@3':>6} | {'PF14@10':>8} {'中位PF@10':>10} {'日均':>5}"
    print(hdr)
    print("-" * len(hdr))

    rows = []
    for st in [0.26, 0.30, 0.34, 0.38]:
        for sl in [0.8, 1.2, 1.8]:
            for tpr in [0.8, 1.2, 1.8]:
                for hold in [60, 120]:
                    cfg = {'lt': 9.9, 'st': st, 'min_dev': 0.0, 'mode': 'agg',
                           'min_strength': 0.0, 'min_risk': 0.0,
                           'sl_fixed': sl, 'tp_ratio': tpr, 'hold_fixed': hold}
                    r3 = evalcfg(pc, syms, cfg, 3)
                    if not r3 or r3['trades'] < 100:
                        continue
                    r10 = evalcfg(pc, syms, cfg, 10)
                    row = {'st': st, 'sl': sl, 'tp_ratio': tpr, 'hold': hold,
                           'pf14_3': r3['pf14'], 'med_pf_3': r3['med_pf'],
                           'coins_3': r3['evaluated'], 'med_wr_3': r3['med_wr'],
                           'pf14_10': r10['pf14'] if r10 else 0,
                           'med_pf_10': r10['med_pf'] if r10 else 0,
                           'daily': r3['daily']}
                    rows.append(row)
                    if r3['med_pf'] >= 1.30 or r3['pf14'] >= 151:
                        print(f"{st:>5.2f} {sl:>5.2f} {tpr:>4.1f} {hold:>5} | "
                              f"{r3['pf14']:>7} {r3['med_pf']:>9.3f} {r3['evaluated']:>5} {r3['med_wr']:>6.1f} | "
                              f"{row['pf14_10']:>8} {row['med_pf_10']:>10.3f} {r3['daily']:>5.0f}")

    json.dump(sorted(rows, key=lambda r: -r['pf14_3']),
              open(os.path.join(OUT, 'short_only_v7.json'), 'w'), indent=1)

    print(f"\n[3/3] 决策 (v6基线: 151币 / 中位PF 1.46)")
    if not rows:
        print("  无有效配置")
        return

    print("\n  === Top15 按PF14@3 ===")
    for r in sorted(rows, key=lambda x: -x['pf14_3'])[:15]:
        print(f"    st={r['st']:.2f} SL={r['sl']:.2f} TPx={r['tp_ratio']:.1f} hold={r['hold']} -> "
              f"PF14@3={r['pf14_3']} 中位PF@3={r['med_pf_3']:.3f} 币@3={r['coins_3']} "
              f"WR@3={r['med_wr_3']:.1f}% 日均={r['daily']:.0f} | "
              f"PF14@10={r['pf14_10']} 中位PF@10={r['med_pf_10']:.3f}")

    print("\n  === Top15 按中位PF@3 ===")
    for r in sorted(rows, key=lambda x: -x['med_pf_3'])[:15]:
        print(f"    st={r['st']:.2f} SL={r['sl']:.2f} TPx={r['tp_ratio']:.1f} hold={r['hold']} -> "
              f"PF14@3={r['pf14_3']} 中位PF@3={r['med_pf_3']:.3f} 币@3={r['coins_3']} "
              f"WR@3={r['med_wr_3']:.1f}% 日均={r['daily']:.0f}")

    beat = [r for r in rows if r['pf14_3'] >= 151 and r['med_pf_3'] >= 1.46]
    print(f"\n  同时超越v6两项: {len(beat)}")
    if beat:
        beat.sort(key=lambda r: (-r['pf14_3'], -r['med_pf_3']))
        b = beat[0]
        print(f"  ★ 做空-only 可超越v6: st={b['st']:.2f} SL={b['sl']:.2f} TPx={b['tp_ratio']:.1f} hold={b['hold']}")
        print(f"    PF14={b['pf14_3']} 中位PF={b['med_pf_3']:.3f} WR={b['med_wr_3']:.1f}% 日均={b['daily']:.0f}")
    else:
        best_pf = sorted(rows, key=lambda x: -x['med_pf_3'])[0]
        print(f"  → 未超越v6。做空最优: st={best_pf['st']:.2f} SL={best_pf['sl']:.2f} "
              f"PF14={best_pf['pf14_3']} 中位PF={best_pf['med_pf_3']:.3f}")

    print("\n完成!")


if __name__ == '__main__':
    main()
