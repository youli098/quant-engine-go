# -*- coding: utf-8 -*-
"""对齐重跑: ①ATR=引擎同款(全历史Wilder lfilter) ②入场门槛三态对决
   T0 回测口径: thr=0.30平推
   T1 实盘口径: 急跌(池24h<-1%)放宽0.35 / 其余0.30
   T2 全放宽0.35 (对照)
   全部带 6h>20%追涨拦截 + chase + ATR_MIN; SL=min(8ATR,8%) TP=12ATR HOLD=72"""
import os, sys, time
import numpy as np
from scipy.signal import lfilter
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
ENDC = int(np.datetime64('2026-10-05T00:00').astype('datetime64[ms]').astype(np.int64))
i0 = int(np.searchsorted(TL, CUT)); i_end = int(np.searchsorted(TL, ENDC))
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
AT = np.full((seg_rows, Ng), np.nan, dtype=np.float32)   # ★对齐: 全历史Wilder
MOM6 = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
Hseg = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
Lseg = np.full((seg_rows, Ng), np.nan, dtype=np.float32)

t0 = time.time()
for j, sym in enumerate(SYMS):
    key = sym if sym.endswith('-USDT-SWAP') else sym + '-USDT-SWAP'
    m = models.get(key)
    # 全列算(对齐引擎: ATR记忆=全历史)
    cF = np.asarray(CLm[:, j], dtype=np.float64)
    hF = np.asarray(Hm[:, j], dtype=np.float64)
    lF = np.asarray(Lm[:, j], dtype=np.float64)
    if not np.isfinite(cF).any():
        continue
    # 全历史 Wilder ATR (scipy lfilter IIR, 与引擎 atrPriceAt 同式)
    trF = np.full(Tg, np.nan)
    trF[0] = hF[0] - lF[0] if np.isfinite(hF[0]) else np.nan
    trF[1:] = np.maximum(hF[1:]-lF[1:], np.maximum(np.abs(hF[1:]-cF[:-1]), np.abs(lF[1:]-cF[:-1])))
    trv = np.nan_to_num(trF, nan=0.0)
    seed = np.nanmean(trF[:14]) if np.isfinite(trF[:14]).any() else 0.0
    zi = seed * 13 / 14  # lfilter 初值使递推从 mean(tr[:14]) 出发
    aF = lfilter([1.0/14.0], [1.0, -13.0/14.0], trv, zi=[zi])
    aF = np.asarray(aF[0] if isinstance(aF, tuple) else aF, dtype=np.float64)
    # 评分(段内)
    cs = cF[s0:i_end]; hs = hF[s0:i_end]; ls = lF[s0:i_end]
    mseg = m is not None and np.isfinite(cs).any()
    if mseg:
        f = mtf_feat.features_col(cF[s0:i_end], hF[s0:i_end], lF[s0:i_end], j).astype(np.float64)
        w = np.array(m['w'], dtype=np.float64); b = float(m['b'])
        P[:, j] = (1.0/(1.0+np.exp(-(f[WARM:] @ w + b)))).astype(np.float32)
    C[:, j] = cs[WARM:]; Hseg[:, j] = hs[WARM:]; Lseg[:, j] = ls[WARM:]
    AT[:, j] = aF[s0:i_end][WARM:]
    mm6 = np.full(len(cs), np.nan)
    if len(cs) > 72:
        with np.errstate(divide='ignore', invalid='ignore'):
            mm6[72:] = (cs[72:]/cs[:-72] - 1.0) * 100
    MOM6[:, j] = mm6[WARM:]
print(f'对齐特征/ATR 完成 {time.time()-t0:.0f}s')

# 池24h中位收益(逐bar) = U2急跌判定
ret288 = np.full((seg_rows, Ng), np.nan)
cs_all = C
for lag in (288,):
    if seg_rows > lag:
        with np.errstate(divide='ignore', invalid='ignore'):
            ret288[lag:] = (cs_all[lag:] / cs_all[:-lag] - 1.0) * 100
pool24 = np.nanmedian(ret288, axis=1)
print('池24h< -1%的bar数(急跌段):', int((pool24 < -1.0).sum()), '/', seg_rows)

tl_seg = TL[i0:i_end]
COST, LEV, STAKE = 0.2132, 10, 0.1
HOLD, MAXPOS = 72, 5

def sim(mode, lo=0, hi=None):
    hi = seg_rows if hi is None else hi
    equity = 1.0
    open_pos = []; held = np.zeros(Ng, bool)
    n = w = 0; win_sum = loss_sum = 0.0
    for ti in range(lo, hi):
        still = []
        for p in open_pos:
            j = p['j']; cl = C[ti, j]
            if not np.isfinite(cl) or ti <= p['ti']:
                still.append(p); continue
            p['bars'] += 1
            hit_sl = np.isfinite(Hseg[ti, j]) and Hseg[ti, j] >= p['sl']
            hit_tp = np.isfinite(Lseg[ti, j]) and Lseg[ti, j] <= p['tp']
            if hit_sl or hit_tp or p['bars'] >= HOLD:
                px = p['sl'] if hit_sl else (p['tp'] if hit_tp else cl)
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
        if mode == 'T0':
            thr = 0.30
        elif mode == 'T2':
            thr = 0.35
        else:  # T1 实盘U2语义
            thr = 0.35 if pool24[ti] < -1.0 else 0.30
        row = P[ti]
        for j in np.where(np.isfinite(row) & (row <= thr) & ~held)[0]:
            if len(open_pos) >= MAXPOS:
                break
            px = C[ti, j]; atr = AT[ti, j]
            if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0 or atr/px*100 < 0.05:
                continue
            mom6 = MOM6[ti, j]
            if np.isfinite(mom6) and mom6 > 20:
                continue
            sl_d = min(8.0*atr, px*0.08)
            open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-12.0*atr, ti=ti, bars=0))
            held[j] = True
    return equity, n, w/max(n,1), win_sum/max(w,1), loss_sum/max(n-w,1)

print(f'\n{"臂":26s} {"连乘":>8s} {"笔数":>5s} {"胜率":>5s} {"均赢":>7s} {"均亏":>7s}')
for mode, label in (('T0','T0'),('T1','T1'),('T2','T2')):
    e5, n5, w5, _, _ = sim(mode, 0, 2400)
    eO, nO, wO, _, _ = sim(mode, 2400, seg_rows)
    print(f'{label}: 五段 {e5:.2f}x/{n5}笔  OOS段 {eO:.2f}x/{nO}笔')
