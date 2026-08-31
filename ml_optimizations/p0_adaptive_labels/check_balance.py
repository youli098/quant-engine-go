# -*- coding: utf-8 -*-
"""
P0 类别平衡检查 — 防止做多空严重不平衡
"""
import json, sys

# 检查1: 训练集类别分布
results = json.load(open('results_p0.json'))
dist = results['class_distribution']
total = sum(dist.values())
print("训练集类别分布:")
for cls, cnt in dist.items():
    pct = cnt/total*100
    print(f"  {cls}: {cnt} ({pct:.1f}%)")
    if pct < 15 or pct > 70:
        print(f"ERROR: {cls}占比{pct:.1f}%超出15-70%范围")
        sys.exit(1)

# 检查2: OOS回测做多做空平衡
full = json.load(open('symbols_p0_full.json'))
buy_cnt = sell_cnt = 0
for sym, info in full['pf14'].items():
    if info['wr'] >= 50:
        buy_cnt += 1
    else:
        sell_cnt += 1

total_coins = buy_cnt + sell_cnt
if total_coins == 0:
    print("ERROR: 无入选币")
    sys.exit(1)

ratio = buy_cnt / total_coins * 100
print(f"\nOOS做多做空平衡:")
print(f"  做多倾向(WR≥50%): {buy_cnt}币 ({ratio:.1f}%)")
print(f"  做空倾向(WR<50%): {sell_cnt}币 ({100-ratio:.1f}%)")

if ratio < 35 or ratio > 65:
    print(f"ERROR: 做多做空严重不平衡 buy倾向={ratio:.1f}% vs sell倾向={100-ratio:.1f}%")
    sys.exit(1)

print("\nOK: 类别分布和做多做空平衡检查通过")
