# -*- coding: utf-8 -*-
"""带摩擦SL/TP重扫: 同批信号(09-23→10-04包打分), 变形出场:
   ①止损成交=触发价×穿仓系数(1.0/1.5/2.5) ②超时=bar收盘市价(与实盘同)
   网格: SL{6,8,10} × TP{6,8,12,16} → 找实盘世界的最优"""
import os, sys, time
import numpy as np
from datetime import datetime, timezone, timedelta

os.environ.setdefault('OMP_NUM_THREADS', '1')
sys.path.insert(0, r'C:\Users\A\Desktop\text\short-opt-lab\scripts')
import mtf_feat
import json

NPZ = 'E:/quant-cache/exp077_pool_npz/'
zmeta = np.load(NPZ + 'sig_3y_h96_1004.npz', mmap_mode='r')
TL = np.asarray(zmeta['timeline']).astype(np.int64)
SYMS = [str(s) for s in np.asarray(zmeta['syms'])]
Tg, Ng = len(TL), len(SYMS)
CUT = int(np.datetime64('2026-09-23T00:00').astype('datetime64[ms]').astype(np.int64))
i0 = int(np.searchsorted(TL, CUT))
i_end = int(np.searchsorted(TL, int(np.datetime64('2026-10-05T00:00').astype('datetime64[ms]').astype(np.int64))))
s0 = max(0, i0 - 2000); WARM = 2000
CLm = np.load(NPZ + 'CL_1004.npy', mmap_mode='r')
Hm = np.load(NPZ + 'H_1004.npy', mmap_mode='r')
Lm = np.load(NPZ + 'L_1004.npy', mmap_mode='r')
mtf_feat._mom = (np.load(NPZ + 'mom4_1004.npy', mmap_mode='r')[s0:i_end, :],
                 np.load(NPZ + 'mom24_1004.npy', mmap_mode='r')[s0:i_end, :],
                 np.load(NPZ + 'mom72_1004.npy', mmap_mode='r')[s0:i_end, :])
pack = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json', encoding='utf-8'))
models = pack['models']

seg_rows = i_end - i0
P = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
C = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
AT = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
MOM6 = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
Hseg = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
Lseg = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
for j, sym in enumerate(SYMS):
    key = sym if sym.endswith('-USDT-SWAP') else sym + '-USDT-SWAP'
    m = models.get(key)
    c = np.asarray(CLm[s0:i_end, j], dtype=np.float64)
    h = np.asarray(Hm[s0:i_end, j], dtype=np.float64)
    l = np.asarray(Lm[s0:i_end, j], dtype=np.float64)
    if m is not None and np.isfinite(c).any():
        f = mtf_feat.features_col(c, h, l, j).astype(np.float64)
        w = np.array(m['w'], dtype=np.float64); b = float(m['b'])
        P[:, j] = (1.0/(1.0+np.exp(-(f[WARM:] @ w + b)))).astype(np.float32)
    cs = c[WARM:]; hs = h[WARM:]; ls = l[WARM:]
    C[:, j] = cs; Hseg[:, j] = hs; Lseg[:, j] = ls
    tr = np.maximum(hs[1:]-ls[1:], np.maximum(np.abs(hs[1:]-cs[:-1]), np.abs(ls[1:]-cs[:-1])))
    atr = np.full(len(cs), np.nan)
    if len(tr) >= 14:
        atr[14:] = np.convolve(tr, np.ones(14)/14.0, mode='valid')
    AT[:, j] = atr
    mm6 = np.full(len(cs), np.nan)
    if len(cs) > 72:
        with np.errstate(divide='ignore', invalid='ignore'):
            mm6[72:] = (cs[72:]/cs[:-72] - 1.0) * 100
    MOM6[:, j] = mm6

COST, LEV, STAKE = 0.2132, 10, 0.1
MAXPOS, HOLD = 5, 72

def sim(sl_mult, tp_mult, slip):
    """slip: 止损穿仓系数(成交=触发价移动slip倍的额外距离)"""
    equity = 1.0
    open_pos = []; held = np.zeros(Ng, bool)
    n = w = 0; win_sum = loss_sum = 0.0
    for ti in range(seg_rows):
        still = []
        for p in open_pos:
            j = p['j']; cl = C[ti, j]
            if not np.isfinite(cl) or ti <= p['ti']:
                still.append(p); continue
            p['bars'] += 1
            hit_sl = np.isfinite(Hseg[ti, j]) and Hseg[ti, j] >= p['sl']
            hit_tp = np.isfinite(Lseg[ti, j]) and Lseg[ti, j] <= p['tp']
            if hit_sl or hit_tp or p['bars'] >= HOLD:
                if hit_sl:
                    # 穿仓: 实际成交比触发价再差 slip 倍的止损距离
                    px = p['sl'] + (p['sl'] - p['epx']) * (slip - 1.0)
                elif hit_tp:
                    px = p['tp']
                else:
                    px = cl
                ret = (px/p['epx'] - 1.0)*-100.0
                pnl = (ret - COST)/100.0*LEV*STAKE
                equity *= (1+pnl)
                n += 1
                if pnl > 0: w += 1; win_sum += pnl
                else: loss_sum += pnl
                held[j] = False
                continue
            still.append(p)
        open_pos = still
        if len(open_pos) >= MAXPOS:
            continue
        row = P[ti]
        for j in np.where(np.isfinite(row) & (row <= 0.30) & ~held)[0]:
            if len(open_pos) >= MAXPOS:
                break
            px = C[ti, j]; atr = AT[ti, j]
            if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0 or atr/px*100 < 0.05:
                continue
            mom6 = MOM6[ti, j]
            if np.isfinite(mom6) and mom6 > 20:
                continue
            sl_d = min(sl_mult*atr, px*0.08)
            open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-tp_mult*atr, ti=ti, bars=0))
            held[j] = True
    avg_w = win_sum/max(w,1); avg_l = loss_sum/max(n-w,1)
    return equity, n, w/max(n,1), avg_w, avg_l

print('=== 无摩擦(slip=1.0, 与昨晚扫描同口径) ===')
print(f'{"SL/TP":10s} {"连乘":>8s} {"笔数":>5s} {"胜率":>5s} {"均赢":>7s} {"均亏":>7s}')
for sl in (6, 8, 10):
    for tp in (6, 8, 12, 16):
        eq, n, wr, aw, al = sim(sl, tp, 1.0)
        print(f'{sl}×/{tp}×ATR   {eq:>8.2f} {n:>5} {wr:.0%} {aw*100:>+6.2f}% {al*100:>+6.2f}%')
print('\n=== 带摩擦(slip=2.0 止损穿仓2倍, 实盘口径) ===')
print(f'{"SL/TP":10s} {"连乘":>8s} {"笔数":>5s} {"胜率":>5s} {"均赢":>7s} {"均亏":>7s}')
for sl in (6, 8, 10):
    for tp in (6, 8, 12, 16):
        eq, n, wr, aw, al = sim(sl, tp, 2.0)
        star = '★' if eq == max(sim(s2, t2, 2.0)[0] for s2 in (6,8,10) for t2 in (6,8,12,16)) else ''
        print(f'{sl}×/{tp}×ATR   {eq:>8.2f} {n:>5} {wr:.0%} {aw*100:>+6.2f}% {al*100:>+6.2f}%')
