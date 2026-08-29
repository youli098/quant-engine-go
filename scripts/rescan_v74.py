#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
决定性阈值重扫 v7.4
诊断结论驱动:
  1) lp/sp 分布 p50~0.23-0.26, max~0.55 -> 阈值必须在 0.26-0.40, 不是 0.40+
  2) 做多扣费后 -0.005% (无edge), 做空 +0.086% WR58.2% (有edge) -> 做空为主
  3) 同时按 >=3笔 和 >=10笔 两种口径统计, 与v6(151币/中位1.46)公平对比
做空-only 通过 lt=9.9 实现(lp永远打不到), 无需改回测代码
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

    print("[2/3] 扫描 (正确阈值区间 + 做空为主)")
    hdr = f"{'侧':>6} {'lt':>5} {'st':>5} {'SL%':>5} {'TPx':>4} {'hold':>5} | {'PF14@3':>7} {'中位PF@3':>9} {'币@3':>5} | {'PF14@10':>8} {'中位PF@10':>10} {'日均':>5}"
    print(hdr)
    print("-" * len(hdr))

    rows = []
    sides = [('short', 9.9), ('both', None)]
    for sname, lt_fix in sides:
        for st in [0.26, 0.30, 0.34, 0.38]:
            lts = [lt_fix] if lt_fix else [0.30, 0.34, 0.38]
            for lt in lts:
                for sl in [0.8, 1.2, 1.8]:
                    for tpr in [0.8, 1.2, 1.8]:
                        for hold in [60, 120]:
                            cfg = {'lt': lt, 'st': st, 'min_dev': 0.0, 'mode': 'agg',
                                   'min_strength': 0.0, 'min_risk': 0.0,
                                   'sl_fixed': sl, 'tp_ratio': tpr, 'hold_fixed': hold}
                            r3 = evalcfg(pc, syms, cfg, 3)
                            if not r3 or r3['trades'] < 200:
                                continue
                            r10 = evalcfg(pc, syms, cfg, 10)
                            row = {'side': sname, 'lt': lt, 'st': st, 'sl': sl,
                                   'tp_ratio': tpr, 'hold': hold,
                                   'pf14_3': r3['pf14'], 'med_pf_3': r3['med_pf'],
                                   'coins_3': r3['evaluated'], 'med_wr_3': r3['med_wr'],
                                   'pf14_10': r10['pf14'] if r10 else 0,
                                   'med_pf_10': r10['med_pf'] if r10 else 0,
                                   'daily': r3['daily']}
                            rows.append(row)
                            if r3['med_pf'] >= 1.30 or r3['pf14'] >= 151:
                                print(f"{sname:>6} {lt:>5.2f} {st:>5.2f} {sl:>5.2f} {tpr:>4.1f} {hold:>5} | "
                                      f"{r3['pf14']:>7} {r3['med_pf']:>9.3f} {r3['evaluated']:>5} | "
                                      f"{row['pf14_10']:>8} {row['med_pf_10']:>10.3f} {r3['daily']:>5.0f}")

    json.dump(sorted(rows, key=lambda r: -r['pf14_3']),
              open(os.path.join(OUT, 'rescan_v74.json'), 'w'), indent=1)

    print(f"\n[3/3] 决策 (v6基线: 151币 / 中位PF 1.46)")
    if not rows:
        print("  无有效配置")
        return

    # 打印Top20 (按PF14), 不看是否达标
    print("\n  === Top20 按PF14@3 ===")
    for r in sorted(rows, key=lambda x: -x['pf14_3'])[:20]:
        print(f"    {r['side']:>6} lt={r['lt']:.2f} st={r['st']:.2f} SL={r['sl']:.2f} "
              f"TPx={r['tp_ratio']:.1f} hold={r['hold']} -> "
              f"PF14@3={r['pf14_3']} 中位PF@3={r['med_pf_3']:.3f} 币@3={r['coins_3']} "
              f"WR@3={r['med_wr_3']:.1f}% 日均={r['daily']:.0f} | "
              f"PF14@10={r['pf14_10']} 中位PF@10={r['med_pf_10']:.3f}")

    print("\n  === Top20 按中位PF@3 ===")
    for r in sorted(rows, key=lambda x: -x['med_pf_3'])[:20]:
        print(f"    {r['side']:>6} lt={r['lt']:.2f} st={r['st']:.2f} SL={r['sl']:.2f} "
              f"TPx={r['tp_ratio']:.1f} hold={r['hold']} -> "
              f"PF14@3={r['pf14_3']} 中位PF@3={r['med_pf_3']:.3f} 币@3={r['coins_3']} "
              f"WR@3={r['med_wr_3']:.1f}% 日均={r['daily']:.0f}")

    beat = [r for r in rows if r['pf14_3'] >= 151 and r['med_pf_3'] >= 1.46]
    print(f"\n  同时超越v6两项: {len(beat)}")
    if beat:
        beat.sort(key=lambda r: (-r['pf14_3'], -r['med_pf_3']))
        b = beat[0]
    else:
        # 退而求其次: 做空子集内找最优
        short_rows = [r for r in rows if r['side'] == 'short']
        if short_rows:
            short_rows.sort(key=lambda r: (-r['pf14_3'], -r['med_pf_3']))
            b = short_rows[0]
            print(f"  → 做空最优: PF14={b['pf14_3']} 中位PF={b['med_pf_3']:.3f}")
        else:
            b = sorted(rows, key=lambda x: -x['med_pf_3'])[0]

    best = {'lt': b['lt'], 'st': b['st'], 'min_dev': 0.0, 'mode': 'agg',
            'min_strength': 0.0, 'min_risk': 0.0,
            'sl_fixed': b['sl'], 'tp_ratio': b['tp_ratio'], 'hold_fixed': b['hold'],
            'side_mode': b['side']}
    json.dump(best, open(os.path.join(OUT, 'best_cfg_v74.json'), 'w'), indent=1)
    print(f"\n  选定: {best}")


if __name__ == '__main__':
    main()
