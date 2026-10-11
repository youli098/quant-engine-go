# -*- coding: utf-8 -*-
"""做多终审: 3年密集流 sig_lgbrel12up_dense_1004 (LGBM h12, 全网格)
   对齐口径(Wilder ATR+双地板+穿仓1.5x) + 同币6h冷却 + 组合臂 + 逐年/两半判卷
"""
import os, sys, time
import numpy as np
from scipy.signal import lfilter

os.environ.setdefault('OMP_NUM_THREADS', '1')
NPZ = 'E:/quant-cache/exp077_pool_npz/'
zmeta = np.load(NPZ + 'sig_3y_h96_1004.npz', mmap_mode='r')
TL = np.asarray(zmeta['timeline']).astype(np.int64)
SYMS = [str(s) for s in np.asarray(zmeta['syms'])]
Tg, Ng = len(TL), len(SYMS)
z = np.load(NPZ + 'sig_lgbrel12up_full.npz', mmap_mode='r')
PV = z['PV']
N = min(len(PV), Tg)
print(f'3y密集流: {N} bar x {Ng} 币', flush=True)
CLm = np.load(NPZ + 'CL_1004.npy', mmap_mode='r')
Hm = np.load(NPZ + 'H_1004.npy', mmap_mode='r')
Lm = np.load(NPZ + 'L_1004.npy', mmap_mode='r')
btc_i = SYMS.index('BTC-USDT-SWAP')
BTCc = np.asarray(CLm[:N, btc_i]).astype(np.float64)

AT = np.full((N, Ng), np.nan, dtype=np.float32)
t0 = time.time()
for j in range(Ng):
    c = np.asarray(CLm[:N, j], dtype=np.float64)
    h = np.asarray(Hm[:N, j], dtype=np.float64)
    l = np.asarray(Lm[:N, j], dtype=np.float64)
    if not np.isfinite(c).any():
        continue
    tr = np.full(N, np.nan)
    tr[0] = h[0] - l[0] if np.isfinite(h[0]) else 0.0
    tr[1:] = np.maximum(h[1:]-l[1:], np.maximum(np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])))
    trv = np.nan_to_num(tr, nan=0.0)
    seed = float(np.nanmean(tr[:14])) if np.isfinite(tr[:14]).any() else 0.0
    a = lfilter([1/14.0], [1.0, -13.0/14.0], trv, zi=[seed*13/14])
    a = np.asarray(a[0] if isinstance(a, tuple) else a, dtype=np.float64)
    AT[:, j] = a.astype(np.float32)
print(f'ATR {time.time()-t0:.0f}s', flush=True)

COST, LEV, STAKE = 0.2132, 10, 0.1
MAXPOS, MAXLONG = 5, 2

def sim(lo, hi, sl_mult, tp_mult, hold_bars, btc_gate, cool=288, seg=(0, N)):
    a, b = seg
    equity = 1.0
    open_pos = []
    held = np.zeros(Ng, bool)
    cd = np.zeros(Ng, np.int64)
    n = 0
    for ti in range(a, b):
        still = []
        for p in open_pos:
            j = p['j']; cl = float(CLm[ti, j])
            if not np.isfinite(cl) or ti <= p['ti']:
                still.append(p); continue
            p['bars'] += 1
            hit_sl = np.isfinite(Hm[ti, j]) and Hm[ti, j] >= p['sl']
            hit_tp = np.isfinite(Lm[ti, j]) and Lm[ti, j] <= p['tp']
            if hit_sl or hit_tp or p['bars'] >= hold_bars:
                if hit_sl:
                    px = p['sl'] + (p['sl']-p['epx'])*0.5
                elif hit_tp:
                    px = p['tp']
                else:
                    px = cl
                ret = (px/p['epx'] - 1.0)*100.0
                equity *= (1 + (ret - COST)/100.0*LEV*STAKE)
                n += 1
                held[j] = False
                cd[j] = ti + cool
                continue
            still.append(p)
        open_pos = still
        long_n = len(open_pos)
        if long_n >= MAXPOS:
            continue
        if btc_gate and not (np.isfinite(BTCc[ti]) and np.isfinite(BTCc[ti-288]) and BTCc[ti] >= BTCc[ti-288]):
            continue
        row = np.asarray(PV[ti])
        ids = np.where(np.isfinite(row) & (row >= lo) & (row < hi) & ~held & (cd <= ti))[0]
        ids = ids[np.argsort(-row[ids])]
        for j in ids:
            if long_n >= MAXLONG or len(open_pos) >= MAXPOS:
                break
            px = float(CLm[ti, j]); atr = float(AT[ti, j])
            if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0 or atr/px*100 < 0.05:
                continue
            sl_d = max(min(sl_mult*atr, px*0.08), px*0.02)
            tp_d = max(tp_mult*atr, px*0.04)
            open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-tp_d, ti=ti, bars=0))
            held[j] = True
            long_n += 1
    return equity, n

if __name__ == '__main__':
    half = N // 2
    print(f'{"臂":34s} {"全史":>10s} {"前半":>10s} {"后半":>10s} {"笔":>6s}')
    arms = [
        ('基准 band.85-.90+BTC门', 0.85, 0.90, 8, 24, 48, True),
        ('无BTC门', 0.85, 0.90, 8, 24, 48, False),
        ('无BTC门+band.80', 0.80, 0.90, 8, 24, 48, False),
        ('无BTC门+SL6', 0.85, 0.90, 6, 24, 48, False),
        ('无BTC门+SL6+band.80', 0.80, 0.90, 6, 24, 48, False),
        ('无BTC门+无冷却', 0.85, 0.90, 8, 24, 48, False),
    ]
    for tag, lo, hi, sl, tp, hb, gate in arms:
        cool = 0 if '无冷却' in tag else 288
        eq, n = sim(lo, hi, sl, tp, hb, gate, cool=cool)
        e1, _ = sim(lo, hi, sl, tp, hb, gate, cool=cool, seg=(0, half))
        e2, _ = sim(lo, hi, sl, tp, hb, gate, cool=cool, seg=(half, N))
        print(f'{tag:34s} {eq:>10.2f} {e1:>10.2f} {e2:>10.2f} {n:>6}', flush=True)
