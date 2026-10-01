# -*- coding: utf-8 -*-
"""穷举复现 234x: 多变量组合扫描
变量: 信号源(npy/npz) x 出场时机(次bar/同bar) x 仓位(无限制/5仓) x 费用(0/21.32bp)
"""
import numpy as np, os
os.environ['OPENBLAS_NUM_THREADS'] = '1'
os.environ['OMP_NUM_THREADS'] = '1'

NPY = r'E:\quant-cache\lgbrel12_npy'
NPY_UP = r'E:\quant-cache\lgbrel12up_npy'
NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lgbrel12_full.npz'

print('加载数据...')
# 信号: 两个源都试
PV_npy = np.load(NPY + '/PV_lgbrel12.npy', mmap_mode='r')
z = np.load(NPZ, allow_pickle=True)
PV_npz = z['PV']

# 价格: 从 lgbrel12up_npy (E44b 同源)
CL = np.load(NPY_UP + '/CL.npy', mmap_mode='r')
H = np.load(NPY_UP + '/H.npy', mmap_mode='r')
L = np.load(NPY_UP + '/L.npy', mmap_mode='r')
ATR = np.load(NPY_UP + '/ATR.npy', mmap_mode='r')
OK = np.load(NPY_UP + '/OK.npy', mmap_mode='r')
T, C = CL.shape
print(f'T={T} C={C}')

SL_CAP = 0.08; SL_ATR, TP_ATR, HB = 8.0, 12.0, 48

def sim_one(t, c, h, l, a, incl):
    sl = min(SL_ATR * a[t] / 100.0, SL_CAP)
    tp = TP_ATR * a[t] / 100.0
    if not (np.isfinite(c[t:t+HB+1]).all() and
            np.isfinite(h[t+1:t+HB+1]).all() and
            np.isfinite(l[t+1:t+HB+1]).all()):
        return None
    e = c[t]
    for k in range(incl, HB+1):
        if h[t+k] >= e*(1+sl): return -sl, k
        if l[t+k] <= e*(1-tp): return tp, k
    return c[t+HB]/e-1.0, HB

def run(pv_arr, incl, maxpos, cost_bp):
    cost = cost_bp / 10000.0
    cands = []
    for c0 in range(0, C, 25):
        c1 = min(C, c0+25)
        p = np.asarray(pv_arr[:, c0:c1], dtype=np.float32)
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
            for t in ms:
                if t<288 or t+96>=T: continue
                out = sim_one(int(t), cl[:,ci], hi[:,ci], lo[:,ci], at[:,ci], incl)
                if out is None: continue
                r, eb = out
                cands.append((int(t), c0+ci, float(r)-cost, int(eb)))
    cands.sort()
    if maxpos > 0:
        book, done = [], []
        for ts_, ci_, rr_, eb_ in cands:
            book = [b for b in book if ts_ >= b[0]+b[1]]
            if len(book) < maxpos:
                book.append((ts_, eb_, ci_))
                done.append(rr_)
        rs = np.array(done)
    else:
        rs = np.array([c[2] for c in cands])
    if len(rs) == 0:
        return 0, 0, 0, 0
    eq = float(np.exp(np.log1p(rs.clip(min=-0.99)).sum()))
    return len(rs), eq, rs.mean()*100, (rs>0).sum()/len(rs)*100

print('\n{"="*60}')
print(f'{"信号源":<10} {"出场":<8} {"仓位":<8} {"费用":<8} {"笔数":>8} {"连乘":>10} {"均%":>8} {"胜率":>6}')
print('-'*60)

for pv_name, pv_arr in [('npy', PV_npy), ('npz', PV_npz)]:
    for incl_name, incl in [('次bar', 1), ('同bar', 0)]:
        for pos_name, maxpos in [('无限', 0), ('5仓', 5)]:
            for cost_name, cost_bp in [('0bp', 0), ('21bp', 21.32)]:
                n, eq, mean, wr = run(pv_arr, incl, maxpos, cost_bp)
                print(f'{pv_name:<10} {incl_name:<8} {pos_name:<8} {cost_name:<8} {n:>8} {eq:>10.4f} {mean:>8.3f} {wr:>5.1f}%')
