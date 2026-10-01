# -*- coding: utf-8 -*-
"""复现 234x — 修正版: 信号和价格全部来自 sig_lgbrel12_full.npz 内部, 5仓限制"""
import numpy as np, os
os.environ['OPENBLAS_NUM_THREADS'] = '1'
os.environ['OMP_NUM_THREADS'] = '1'

NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lgbrel12_full.npz'
print('加载 npz (信号+价格同源)...')
z = np.load(NPZ, allow_pickle=True)
syms = list(z['syms'])
tl = np.asarray(z['timeline'])
T, C = len(tl), len(syms)
print(f'  {T} bars x {C} syms')

# 全部从同一 npz 取
PV_all = z['PV']
CL_all = z['CL']
H_all = z['H']
L_all = z['L']
ATR_all = z['ATR']
OK_all = z['OK']

THR = 0.30
SL_CAP = 0.08
SL_ATR, TP_ATR, HB = 8.0, 12.0, 48
FEE = 0.002132  # 21.32bp
MAXPOS = 5
BLOCK = 25

def sim_one(ts, c, h, l, a):
    sl = min(SL_ATR * a[ts] / 100.0, SL_CAP)
    tp = TP_ATR * a[ts] / 100.0
    if not (np.isfinite(c[ts:ts + HB + 1]).all() and
            np.isfinite(h[ts + 1:ts + HB + 1]).all() and
            np.isfinite(l[ts + 1:ts + HB + 1]).all()):
        return None
    e = c[ts]
    for k in range(1, HB + 1):
        hi2, lo2 = h[ts + k], l[ts + k]
        if hi2 >= e * (1 + sl):
            return -sl - FEE, k
        if lo2 <= e * (1 - tp):
            return tp - FEE, k
    return (c[ts + HB] / e - 1.0) - FEE, HB

print('抓信号...')
cands = []
n_ext = n_base = n_win = 0
for c0 in range(0, C, BLOCK):
    c1 = min(C, c0 + BLOCK)
    p = np.asarray(PV_all[:, c0:c1], dtype=np.float32)
    ok = np.asarray(OK_all[:, c0:c1])
    cl = np.asarray(CL_all[:, c0:c1], dtype=np.float32)
    hi = np.asarray(H_all[:, c0:c1], dtype=np.float32)
    lo = np.asarray(L_all[:, c0:c1], dtype=np.float32)
    at = np.asarray(ATR_all[:, c0:c1], dtype=np.float32)
    good = ok & (cl > 0) & (at > 0)
    ccol = 1.0 - p
    for ci in range(c1 - c0):
        g = good[:, ci] & np.isfinite(ccol[:, ci])
        ms = np.where(g & (ccol[:, ci] >= 0.20))[0]
        n_ext += len(ms)
        for t in ms:
            if t < 288 or t + 96 >= T:
                continue
            conf = float(ccol[t, ci])
            if conf < 0.70:
                continue
            n_base += 1
            clc, hic, loc, atc = cl[:, ci], hi[:, ci], lo[:, ci], at[:, ci]
            out = sim_one(t, clc, hic, loc, atc)
            if out is None:
                continue
            n_win += 1
            r, eb = out
            cands.append((int(t), c0 + ci, float(r), int(eb)))
    if c0 % 50 == 0:
        print(f'  {c0}/{C} cands={len(cands)}')

print(f'漏斗: 抽取={n_ext} conf>=0.70={n_base} 窗口完整={n_win} 候选={len(cands)}')

# 5仓限制 + 按时间序分配
cands.sort()
book, done = [], []
for ts_, ci_, rr_, eb_ in cands:
    book = [b for b in book if ts_ >= b[0] + b[1]]
    if len(book) < MAXPOS:
        book.append((ts_, eb_, ci_))
        done.append((ts_, ci_, rr_))

rs = np.array([d[2] for d in done], dtype=float)
n = len(rs)
print(f'\n5仓限制后: {n} 笔')
if n > 0:
    eq = float(np.exp(np.log1p(rs.clip(min=-0.99)).sum()))
    print(f'价格连乘: {eq:.4f}')
    print(f'均每笔: {rs.mean()*100:.4f}%')
    print(f'胜率: {(rs>0).sum()/n*100:.1f}%')
    pf = rs[rs>0].sum() / max(1e-9, -rs[rs<0].sum())
    print(f'PF: {pf:.2f}')

    # 逐窗 (90天)
    ts_all = sorted(set(d[0] for d in done))
    win_mult = []
    w0, cur = ts_all[0], []
    for d_ in done:
        if d_[0] >= w0 + 12960:
            if cur:
                m = float(np.exp(np.log1p(np.array([x[2] for x in cur]).clip(min=-0.99)).sum()))
                win_mult.append((w0, m, len(cur)))
            w0, cur = d_[0], []
        cur.append(d_)
    if cur:
        m = float(np.exp(np.log1p(np.array([x[2] for x in cur]).clip(min=-0.99)).sum()))
        win_mult.append((w0, m, len(cur)))
    print(f'\n逐窗连乘 ({len(win_mult)} 窗):')
    for w, m, nn in win_mult:
        print(f'  bar={w}  连乘={m:.2f}  n={nn}')

    # 五窗 vs OOS
    if len(win_mult) >= 6:
        five = np.prod([m for _, m, _ in win_mult[:5]])
        oos = np.prod([m for _, m, _ in win_mult[5:]])
        print(f'\n五窗连乘={five:.2f}  OOS连乘={oos:.2f}  总连乘={five*oos:.2f}')
