# -*- coding: utf-8 -*-
"""最后尝试: sig_lrshort_full.npz + thr=0.30/SL8/TP12/240min + 同币去重"""
import numpy as np, os
os.environ['OPENBLAS_NUM_THREADS'] = '1'
os.environ['OMP_NUM_THREADS'] = '1'

NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lrshort_full.npz'
print('加载 sig_lrshort_full.npz...')
z = np.load(NPZ, allow_pickle=True)
print(f'keys: {list(z.keys())}')
T = len(z['timeline'])
C = len(z['syms'])
print(f'T={T} C={C}')

# lrshort 的 PV 是做空概率(不是涨概率), 直接用 PV >= thr
PV = z['PV']

# 价格数据从 lgbrel12up_npy (backtest_lib.py 同源)
NPY = r'E:\quant-cache\lgbrel12up_npy'
CL = np.load(NPY + '/CL.npy', mmap_mode='r')
H = np.load(NPY + '/H.npy', mmap_mode='r')
L = np.load(NPY + '/L.npy', mmap_mode='r')
ATR = np.load(NPY + '/ATR.npy', mmap_mode='r')
OK = np.load(NPY + '/OK.npy', mmap_mode='r')

THR = 0.30; SL_CAP = 0.08; SL_ATR, TP_ATR, HB = 8.0, 12.0, 48
FEE = 0.002132

def sim_one(t, c, h, l, a):
    sl = min(SL_ATR * a[t] / 100.0, SL_CAP)
    tp = TP_ATR * a[t] / 100.0
    if not (np.isfinite(c[t:t+HB+1]).all() and np.isfinite(h[t+1:t+HB+1]).all() and np.isfinite(l[t+1:t+HB+1]).all()):
        return None
    e = c[t]
    for k in range(1, HB+1):
        if h[t+k] >= e*(1+sl): return -sl-FEE, k
        if l[t+k] <= e*(1-tp): return tp-FEE, k
    return (c[t+HB]/e-1.0)-FEE, HB

# lrshort: PV 是做空概率, thr=0.30 意味着 PV >= 0.30 开空
# 但 backtest_lib 说: conf = 1-p, 做空分 conf >= 0.70 即 p <= 0.30
# 所以 lrshort 的 PV 是"涨概率", 做空条件 PV <= 0.30 (conf >= 0.70)
# 和 rel12 一样的语义!

print('\n同币去重, PV<=0.30 (conf>=0.70):')
rets = []
last_ts = {}
for c0 in range(0, C, 25):
    c1 = min(C, c0+25)
    p = np.asarray(PV[:, c0:c1], dtype=np.float32)
    ok = np.asarray(OK[:, c0:c1])
    cl = np.asarray(CL[:, c0:c1], dtype=np.float32)
    hi = np.asarray(H[:, c0:c1], dtype=np.float32)
    lo = np.asarray(L[:, c0:c1], dtype=np.float32)
    at = np.asarray(ATR[:, c0:c1], dtype=np.float32)
    good = ok & (cl>0) & (at>0)
    ccol = 1.0 - p
    for ci in range(c1-c0):
        g = good[:,ci] & np.isfinite(ccol[:,ci])
        ms = np.where(g & (ccol[:,ci]>=0.70))[0]
        sym_id = c0+ci
        for t in ms:
            if t<288 or t+96>=T: continue
            if sym_id in last_ts and int(t) < last_ts[sym_id]+HB:
                continue
            out = sim_one(int(t), cl[:,ci], hi[:,ci], lo[:,ci], at[:,ci])
            if out is None: continue
            last_ts[sym_id] = int(t)
            rets.append(out[0])

rs = np.array(rets)
n = len(rs)
eq = float(np.exp(np.log1p(rs.clip(min=-0.99)).sum()))
print(f'  n={n}  连乘={eq:.4f}  均={rs.mean()*100:.4f}%  胜率={(rs>0).sum()/n*100:.1f}%  PF={rs[rs>0].sum()/max(1e-9,-rs[rs<0].sum()):.2f}')
