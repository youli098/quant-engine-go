# -*- coding: utf-8 -*-
"""做多对齐口径模拟器+参数重扫 (对齐=做空同款: Wilder ATR全历史 + SL地板2% + TP地板4% + 穿仓1.5x)
   信号流 sig_lgbrel12up_full (实验室模型真实分数, 至09-23)
   出场: SL=sl_mult*ATR(地板2%/cap8%) / TP=tp_mult*ATR(地板4%) / hold分钟
   入场: band [lo,hi) + BTC日涨门 + 多单床位2 + 5总仓 + ATR_MIN
   判卷: f/g段(前2400bar) vs s段(后) 两半 + 12窗逐窗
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
PV = z['PV']            # (T, N) 多头分数
TLUP = np.asarray(z['timeline']).astype(np.int64)
assert len(TLUP) == len(PV), (len(TLUP), len(PV))
CLm = np.load(NPZ + 'CL_1004.npy', mmap_mode='r')
Hm = np.load(NPZ + 'H_1004.npy', mmap_mode='r')
Lm = np.load(NPZ + 'L_1004.npy', mmap_mode='r')
# 对齐 PV 与网格 timeline (同起点检查)
assert TLUP[0] == TL[0] and abs(TLUP[-1] - TL[len(TLUP)-1]) < 1
N = len(PV)
CLs = np.asarray(CLm[:N]).astype(np.float32)
Hs = np.asarray(Hm[:N]).astype(np.float32)
Ls = np.asarray(Lm[:N]).astype(np.float32)
btc_i = SYMS.index('BTC-USDT-SWAP')
BTCc = CLs[:, btc_i].astype(np.float64)

# 全历史 Wilder ATR per coin (lfilter, 引擎同式) — 只算到 N 行
AT = np.full((N, Ng), np.nan, dtype=np.float32)
t0 = time.time()
for j in range(Ng):
    c = CLs[:, j].astype(np.float64); h = Hs[:, j].astype(np.float64); l = Ls[:, j].astype(np.float64)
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
print(f'ATR对齐完成 {time.time()-t0:.0f}s')

COST, LEV, STAKE = 0.2132, 10, 0.1
MAXPOS, MAXLONG = 5, 2

def sim(lo, hi, sl_mult, tp_mult, hold_bars, btc_gate, floor_on=True, slip_on=True, seg=(0, N)):
    a, b = seg
    equity = 1.0
    open_pos = []
    held = np.zeros(Ng, bool)
    n = w = 0; ws = ls_ = 0.0
    for ti in range(a, b):
        still = []
        for p in open_pos:
            j = p['j']; cl = CLs[ti, j]
            if not np.isfinite(cl) or ti <= p['ti']:
                still.append(p); continue
            p['bars'] += 1
            hit_sl = np.isfinite(Hs[ti, j]) and Hs[ti, j] >= p['sl']
            hit_tp = np.isfinite(Ls[ti, j]) and Ls[ti, j] <= p['tp']
            if hit_sl or hit_tp or p['bars'] >= hold_bars:
                if hit_sl:
                    px = p['sl'] + (p['sl']-p['epx'])*0.5 if slip_on else p['sl']  # 穿仓1.5x
                elif hit_tp:
                    px = p['tp']
                else:
                    px = cl
                ret = (px/p['epx'] - 1.0)*100.0
                pnl = (ret - COST)/100.0*LEV*STAKE
                equity *= (1+pnl)
                n += 1
                if pnl > 0: w += 1; ws += pnl
                else: ls_ += pnl
                held[j] = False
                continue
            still.append(p)
        open_pos = still
        long_n = len(open_pos)
        if long_n >= MAXPOS:
            continue
        if btc_gate and not (np.isfinite(BTCc[ti]) and np.isfinite(BTCc[ti-288]) and BTCc[ti] >= BTCc[ti-288]):
            continue
        row = PV[ti]
        ids = np.where(np.isfinite(row) & (row >= lo) & (row < hi) & ~held)[0]
        ids = ids[np.argsort(-row[ids])]
        for j in ids:
            if long_n >= MAXLONG or len(open_pos) >= MAXPOS:
                break
            px = CLs[ti, j]; atr = AT[ti, j]
            if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0 or atr/px*100 < 0.05:
                continue
            sl_d = sl_mult*atr
            tp_d = tp_mult*atr
            if floor_on:
                sl_d = max(min(sl_d, px*0.08), px*0.02)
                tp_d = max(tp_d, px*0.04)
            else:
                sl_d = min(sl_d, px*0.08)
            open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-tp_d, ti=ti, bars=0))
            held[j] = True
            long_n += 1
    return equity, n, w/max(n,1), ws/max(w,1), ls_/max(n-w,1)

if __name__ == '__main__':
    print(f'{"臂":30s} {"全史":>9s} {"前半(f/g)":>9s} {"后半(s)":>9s} {"笔":>5s} {"胜率":>5s}')
    arms = [
        ('基准 band.85-.90 SL8/TP24 h48', 0.85, 0.90, 8, 24, 48),
        ('band宽 .85-1.0', 0.85, 1.0, 8, 24, 48),
        ('band低 .80-.90', 0.80, 0.90, 8, 24, 48),
        ('SL6/TP24', 0.85, 0.90, 6, 24, 48),
        ('SL10/TP24', 0.85, 0.90, 10, 24, 48),
        ('TP12', 0.85, 0.90, 8, 12, 48),
        ('TP36', 0.85, 0.90, 8, 36, 48),
        ('hold 72(6h)', 0.85, 0.90, 8, 24, 72),
        ('hold 24(2h)', 0.85, 0.90, 8, 24, 24),
        ('无BTC门', 0.85, 0.90, 8, 24, 48),
    ]
    half = int(N*0.62)  # f/g段 vs s段近似(f1-f4b≈10窗在前)
    for tag, lo, hi, sl, tp, hb in arms:
        gate = tag != '无BTC门'
        eq, n, wr, aw, al = sim(lo, hi, sl, tp, hb, gate)
        e1, n1, *_ = sim(lo, hi, sl, tp, hb, gate, seg=(0, half))
        e2, n2, *_ = sim(lo, hi, sl, tp, hb, gate, seg=(half, N))
        print(f'{tag:30s} {eq:>9.2f} {e1:>9.2f} {e2:>9.2f} {n:>5} {wr:.0%}')
