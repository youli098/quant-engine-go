# -*- coding: utf-8 -*-
"""复现 WorkBuddy 234x — 向量化版 (numpy 批量, 不逐 bar 循环)"""
import numpy as np
import os
os.environ['OPENBLAS_NUM_THREADS'] = '1'
os.environ['OMP_NUM_THREADS'] = '1'
from datetime import datetime

NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lgbrel12_full.npz'

print('加载 npz...')
z = np.load(NPZ, allow_pickle=True)
syms = list(z['syms'])
tl = np.asarray(z['timeline'])
T, C = len(tl), len(syms)
print(f'  {T} bars x {C} syms')

# 只跑最近 1 年
cutoff = tl[-1] - 365*24*3600*1000
mask = tl >= cutoff
i0 = int(np.argmax(mask))
print(f'  回测: {datetime.fromtimestamp(tl[i0]/1000)} ~ {datetime.fromtimestamp(tl[-1]/1000)}  ({T-i0} bars)')

# 加载需要的数组 (mmap 转 ndarray 只取切片)
PV = np.asarray(z['PV'][i0:], dtype=np.float32)
CL = np.asarray(z['CL'][i0:], dtype=np.float32)
ATR = np.asarray(z['ATR'][i0:], dtype=np.float32)
OK = np.asarray(z['OK'][i0:])
nb = PV.shape[0]
print(f'  内存: PV={PV.nbytes/1e6:.0f}MB CL={CL.nbytes/1e6:.0f}MB ATR={ATR.nbytes/1e6:.0f}MB')

THR, SL_ATR, TP_ATR, SL_CAP, HOLD, FEE = 0.30, 8.0, 12.0, 0.08, 48, 0.0010664  # 21.32bp*2/2 但费率是往返所以用21.32bp

# 生成信号掩码
sig = (PV < THR) & OK & (ATR/CL*100 >= 0.3) & ~np.isnan(PV) & ~np.isnan(CL) & (CL > 0) & ~np.isnan(ATR) & (ATR > 0)

# 逐币向量化回测
all_pnls = []
n_trades = 0

for ci in range(C):
    s = sig[:, ci]
    cl = CL[:, ci].astype(np.float64)
    atr = ATR[:, ci].astype(np.float64)

    in_pos = False
    ep = sl = tp = 0.0
    eb = 0

    for i in range(nb):
        if in_pos:
            px = cl[i]
            if px > 0:
                if px >= sl or px <= tp or (i - eb) >= HOLD:
                    pnl = (1 - px/ep) - 0.002132  # 21.32bp * 2 (往返)
                    all_pnls.append(pnl)
                    in_pos = False
                    n_trades += 1
        if not in_pos and s[i]:
            px = cl[i]
            a = atr[i]
            if px > 0 and a > 0:
                ap = a/px*100
                slp = min(SL_ATR*ap, SL_CAP*100)
                tpp = TP_ATR*ap
                in_pos = True
                ep, eb = px, i
                sl = px*(1+slp/100)
                tp = px*(1-tpp/100)

    if in_pos and cl[-1] > 0:
        pnl = (1 - cl[-1]/ep) - 0.002132
        all_pnls.append(pnl)
        n_trades += 1

    if ci % 100 == 0:
        print(f'  {ci}/{C} trades={n_trades}')

arr = np.array(all_pnls)
n = len(arr)
eq = np.prod(1+arr)
pf = arr[arr>0].sum()/abs(arr[arr<0].sum()) if (arr<0).any() else float('inf')
print(f'\n=== 复现结果 ===')
print(f'  笔数={n}  胜率={np.mean(arr>0)*100:.1f}%  PF={pf:.2f}  连乘={eq:.4f}  合计={arr.sum()*100:.1f}%  均每笔={arr.mean()*100:.4f}%')
