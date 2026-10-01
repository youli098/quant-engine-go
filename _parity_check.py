# -*- coding: utf-8 -*-
"""Parity 校验: 实盘 p 值 vs sig_lgbrel12_full.npz vs sig_lrshort_full.npz
从引擎日志提取 (symbol, timestamp, p_long) 三元组, 查两个 npz 的 PV 值比对。
内存优化: 只加载 timeline+syms 全量, PV 用 mmap 按行读。
"""
import numpy as np
import os
os.environ['OPENBLAS_NUM_THREADS'] = '1'
os.environ['OMP_NUM_THREADS'] = '1'
import re
from datetime import datetime

LOG = r'C:\Users\A\Desktop\text\quant-engine-go-v2-refactor\engine.log'
NPZ1 = r'E:\quant-cache\exp077_pool_npz\sig_lgbrel12_full.npz'
NPZ2 = r'E:\quant-cache\exp077_pool_npz\sig_lrshort_full.npz'

# 1. 从日志提取实盘 p 值
print('=== 提取实盘 p 值 ===')
pat = re.compile(
    r'(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}).*?\[信号\]\s+(\S+)\s+sell.*?p=([\d.]+)'
)
samples = []
with open(LOG, 'r', encoding='utf-8', errors='replace') as f:
    for line in f:
        m = pat.search(line)
        if m:
            ts_str, sym, p_str = m.group(1), m.group(2), m.group(3)
            dt = datetime.strptime(ts_str, '%Y/%m/%d %H:%M:%S')
            ts_ms = int(dt.timestamp() * 1000)
            samples.append((sym, ts_ms, float(p_str)))

print(f'  提取到 {len(samples)} 个实盘 p 值样本')
for s in samples[:10]:
    print(f'    {s[0]} @{datetime.fromtimestamp(s[1]/1000).strftime("%m-%d %H:%M")} p={s[2]}')

# 2. 加载两个 npz (只加载 timeline+syms, PV 用 mmap)
print('\n=== 加载 npz ===')
d1 = np.load(NPZ1, allow_pickle=True, mmap_mode='r')
d2 = np.load(NPZ2, allow_pickle=True, mmap_mode='r')
tl1 = np.array(d1['timeline'])
syms1 = list(d1['syms'])
tl2 = np.array(d2['timeline'])
syms2 = list(d2['syms'])
# PV 只在查值时按行读, 不全量加载
print(f'  lgbrel12: {tl1.shape[0]} bars, {len(syms1)} syms')
print(f'  lrshort:  {tl2.shape[0]} bars, {len(syms2)} syms')

# 3. 对比
print('\n=== Parity 对比 ===')
print(f'{"币":<22} {"时刻":<12} {"实盘p":>8} {"lgbrel12":>10} {"lrshort":>10} {"|Δ|lgb":>8} {"|Δ|lr":>8} {"判定":<10}')
print('-' * 90)

sym_idx1 = {s: i for i, s in enumerate(syms1)}
sym_idx2 = {s: i for i, s in enumerate(syms2)}

match1 = 0
match2 = 0
total = 0

for sym, ts_ms, p_live in samples:
    # npz 用 5m bar, 取最近的 bar
    idx1 = int(np.searchsorted(tl1, ts_ms))
    idx2 = int(np.searchsorted(tl2, ts_ms))
    # 往前找最近的
    if idx1 > 0 and (idx1 >= len(tl1) or abs(tl1[idx1] - ts_ms) > abs(tl1[idx1-1] - ts_ms)):
        idx1 -= 1
    if idx2 > 0 and (idx2 >= len(tl2) or abs(tl2[idx2] - ts_ms) > abs(tl2[idx2-1] - ts_ms)):
        idx2 -= 1

    pv1_val = np.nan
    pv2_val = np.nan
    if sym in sym_idx1 and idx1 < len(tl1):
        pv1_val = float(d1['PV'][idx1, sym_idx1[sym]])
    if sym in sym_idx2 and idx2 < len(tl2):
        pv2_val = float(d2['PV'][idx2, sym_idx2[sym]])

    d1_val = abs(pv1_val - p_live) if not np.isnan(pv1_val) else float('inf')
    d2_val = abs(pv2_val - p_live) if not np.isnan(pv2_val) else float('inf')

    verdict = ''
    if d1_val < 0.01:
        verdict = 'lgbrel12✓'
        match1 += 1
    elif d2_val < 0.01:
        verdict = 'lrshort✓'
        match2 += 1
    elif d1_val < d2_val:
        verdict = 'lgb更近'
    else:
        verdict = 'lr更近'

    total += 1
    t_str = datetime.fromtimestamp(ts_ms/1000).strftime('%m-%d %H:%M')
    p1_str = f'{pv1_val:.4f}' if not np.isnan(pv1_val) else 'NaN'
    p2_str = f'{pv2_val:.4f}' if not np.isnan(pv2_val) else 'NaN'
    print(f'{sym:<22} {t_str:<12} {p_live:>8.4f} {p1_str:>10} {p2_str:>10} {d1_val:>8.4f} {d2_val:>8.4f} {verdict:<10}')

print(f'\n=== 裁决 ===')
print(f'  总样本: {total}')
print(f'  lgbrel12 匹配(|Δ|<0.01): {match1} ({match1/total*100:.0f}%)')
print(f'  lrshort 匹配(|Δ|<0.01):  {match2} ({match2/total*100:.0f}%)')
if match1 > match2:
    print(f'  >>> 裁决: sig_lgbrel12_full.npz 与实盘一致 <<<')
elif match2 > match1:
    print(f'  >>> 裁决: sig_lrshort_full.npz 与实盘一致 <<<')
else:
    print(f'  >>> 无法裁决, 需要更多样本 <<<')
