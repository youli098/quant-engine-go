# -*- coding: utf-8 -*-
"""复现 WorkBuddy 234x: sig_lgbrel12_full.npz + thr=0.30/SL8/TP12/240min
流式低内存: 逐币处理 PV 列, 峰值 <500MB
"""
import numpy as np
import os, gc
os.environ['OPENBLAS_NUM_THREADS'] = '1'
os.environ['OMP_NUM_THREADS'] = '1'
from datetime import datetime

NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lgbrel12_full.npz'

print('加载 npz 元数据...')
z = np.load(NPZ, allow_pickle=True)
syms = list(z['syms'])
tl = np.asarray(z['timeline'])
T = len(tl)
C = len(syms)
print(f'  {T} bars, {C} syms')
print(f'  时间: {datetime.fromtimestamp(tl[0]/1000)} ~ {datetime.fromtimestamp(tl[-1]/1000)}')

# 只跑最近 1 年
cutoff = tl[-1] - 365*24*3600*1000
mask = tl >= cutoff
i0 = int(np.argmax(mask))
i1 = T
print(f'  回测区间: {datetime.fromtimestamp(tl[i0]/1000)} ~ {datetime.fromtimestamp(tl[i1-1]/1000)}  ({i1-i0} bars)')

# 出场参数 (对齐 WorkBuddy 口径: thr=0.30 SL8/TP12/240min)
THR = 0.30
SL_ATR = 8.0
TP_ATR = 12.0
SL_CAP = 8.0
HOLD_BARS = 48  # 240min / 5min
FEE = 21.32 / 10000  # 21.32bp

# 逐币流式处理
all_pnls = []
n_trades = 0

for ci in range(C):
    # 只读这一币的列 (mmap)
    pv_col = np.asarray(z['PV'][i0:i1, ci], dtype=np.float64)
    cl_col = np.asarray(z['CL'][i0:i1, ci], dtype=np.float64)
    atr_col = np.asarray(z['ATR'][i0:i1, ci], dtype=np.float64)
    ok_col = np.asarray(z['OK'][i0:i1, ci])

    nb = len(pv_col)
    in_pos = False
    entry_px = 0.0
    entry_sl = 0.0
    entry_tp = 0.0
    entry_bar = 0

    for i in range(nb):
        # 平仓检查
        if in_pos:
            px = cl_col[i]
            if not np.isnan(px) and px > 0:
                if px >= entry_sl:
                    pnl = (1 - px/entry_px) - FEE*2
                    all_pnls.append(pnl)
                    in_pos = False
                    n_trades += 1
                elif px <= entry_tp:
                    pnl = (1 - px/entry_px) - FEE*2
                    all_pnls.append(pnl)
                    in_pos = False
                    n_trades += 1
                elif (i - entry_bar) >= HOLD_BARS:
                    pnl = (1 - px/entry_px) - FEE*2
                    all_pnls.append(pnl)
                    in_pos = False
                    n_trades += 1

        # 开仓
        if not in_pos:
            pv = pv_col[i]
            px = cl_col[i]
            atr = atr_col[i]
            ok = ok_col[i]
            if ok and not np.isnan(pv) and pv < THR and not np.isnan(px) and px > 0 and not np.isnan(atr) and atr > 0:
                atr_pct = atr / px * 100
                if atr_pct >= 0.3:
                    sl_pct = min(SL_ATR * atr_pct, SL_CAP)
                    tp_pct = TP_ATR * atr_pct
                    in_pos = True
                    entry_px = px
                    entry_bar = i
                    entry_sl = px * (1 + sl_pct/100)
                    entry_tp = px * (1 - tp_pct/100)

    # 收尾
    if in_pos:
        px = cl_col[-1]
        if not np.isnan(px) and px > 0:
            pnl = (1 - px/entry_px) - FEE*2
            all_pnls.append(pnl)
            n_trades += 1

    if ci % 50 == 0:
        print(f'  币 {ci}/{C} 累计 {n_trades} 笔')

# 统计
arr = np.array(all_pnls)
n = len(arr)
wins = (arr > 0).sum()
total = arr.sum()
eq = np.prod(1 + arr)
pf = arr[arr>0].sum() / abs(arr[arr<0].sum()) if (arr<0).any() else float('inf')
win_rate = wins/n*100 if n else 0

print(f'\n=== 复现结果 (rel12流, thr=0.30, SL8/TP12/240min, fee=21.32bp) ===')
print(f'  笔数: {n}')
print(f'  胜率: {win_rate:.1f}%')
print(f'  PF: {pf:.2f}')
print(f'  连乘: {eq:.4f}')
print(f'  合计: {total*100:.1f}%')
print(f'  均每笔: {arr.mean()*100:.4f}%')
