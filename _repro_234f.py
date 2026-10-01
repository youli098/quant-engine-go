# -*- coding: utf-8 -*-
"""复现 234x — 同源数据, 无仓位限制 vs 同币去重"""
import numpy as np, os
os.environ['OPENBLAS_NUM_THREADS'] = '1'
os.environ['OMP_NUM_THREADS'] = '1'

NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lgbrel12_full.npz'
z = np.load(NPZ, allow_pickle=True)
T, C = z['PV'].shape
print(f'T={T} C={C}')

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

def run(dedup=False):
    rets = []
    last_ts = {}
    for c0 in range(0, C, 25):
        c1 = min(C, c0+25)
        p = np.asarray(z['PV'][:, c0:c1], dtype=np.float32)
        ok = np.asarray(z['OK'][:, c0:c1])
        cl = np.asarray(z['CL'][:, c0:c1], dtype=np.float32)
        hi = np.asarray(z['H'][:, c0:c1], dtype=np.float32)
        lo = np.asarray(z['L'][:, c0:c1], dtype=np.float32)
        at = np.asarray(z['ATR'][:, c0:c1], dtype=np.float32)
        good = ok & (cl>0) & (at>0)
        ccol = 1.0 - p
        for ci in range(c1-c0):
            g = good[:,ci] & np.isfinite(ccol[:,ci])
            ms = np.where(g & (ccol[:,ci]>=0.70))[0]
            sym_id = c0+ci
            for t in ms:
                if t<288 or t+96>=T: continue
                if dedup and sym_id in last_ts and int(t) < last_ts[sym_id]+HB:
                    continue
                out = sim_one(int(t), cl[:,ci], hi[:,ci], lo[:,ci], at[:,ci])
                if out is None: continue
                if dedup: last_ts[sym_id] = int(t)
                rets.append(out[0])
    return np.array(rets)

print('\n无仓位限制, 无去重:')
rs = run(dedup=False)
n = len(rs)
eq = float(np.exp(np.log1p(rs.clip(min=-0.99)).sum()))
print(f'  n={n}  连乘={eq:.4f}  均={rs.mean()*100:.4f}%  胜率={(rs>0).sum()/n*100:.1f}%  PF={rs[rs>0].sum()/max(1e-9,-rs[rs<0].sum()):.2f}')

print('\n同币去重(48bar内只取首个):')
rs2 = run(dedup=True)
n2 = len(rs2)
eq2 = float(np.exp(np.log1p(rs2.clip(min=-0.99)).sum()))
print(f'  n={n2}  连乘={eq2:.4f}  均={rs2.mean()*100:.4f}%  胜率={(rs2>0).sum()/n2*100:.1f}%  PF={rs2[rs2>0].sum()/max(1e-9,-rs2[rs2<0].sum()):.2f}')
