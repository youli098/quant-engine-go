# -*- coding: utf-8 -*-
"""凌晨/美东时段闸回测 (对齐口径: Wilder ATR + SL地板2%/TP地板4% + 穿仓1.5x + 费21.32bp)
   臂: 无闸 / 禁02-03 / 禁01-04(美东下午) / 禁21:20-04:00(全美盘) / 现役闸21:20-23:00
   两时代: 近段(09-23→10-05) + 12窗(2026-02-01→09-23), 各自输出+逐小时PnL
"""
import os, sys, time
import numpy as np
from scipy.signal import lfilter
from datetime import datetime, timezone, timedelta

os.environ.setdefault('OMP_NUM_THREADS', '1')
NPZ = 'E:/quant-cache/exp077_pool_npz/'
zmeta = np.load(NPZ + 'sig_3y_h96_1004.npz', mmap_mode='r')
TL = np.asarray(zmeta['timeline']).astype(np.int64)
SYMS = [str(s) for s in np.asarray(zmeta['syms'])]
Tg, Ng = len(TL), len(SYMS)
CLm = np.load(NPZ + 'CL_1004.npy', mmap_mode='r')
Hm = np.load(NPZ + 'H_1004.npy', mmap_mode='r')
Lm = np.load(NPZ + 'L_1004.npy', mmap_mode='r')
sys.path.insert(0, r'C:\Users\A\Desktop\text\short-opt-lab\scripts')
import mtf_feat, json
pack = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json', encoding='utf-8'))
models = pack['models']

tz = timezone(timedelta(hours=8))
HOUR = np.array([datetime.fromtimestamp(int(t)/1000, tz).hour for t in TL], dtype=np.int8)

def run_period(cut_s, end_s, label):
    i0 = int(np.searchsorted(TL, int(np.datetime64(cut_s).astype('datetime64[ms]').astype(np.int64))))
    i_end = int(np.searchsorted(TL, int(np.datetime64(end_s).astype('datetime64[ms]').astype(np.int64))))
    s0 = max(0, i0 - 2000); WARM = 2000
    seg_rows = i_end - i0
    mtf_feat._mom = (np.load(NPZ + 'mom4_1004.npy', mmap_mode='r')[s0:i_end, :],
                     np.load(NPZ + 'mom24_1004.npy', mmap_mode='r')[s0:i_end, :],
                     np.load(NPZ + 'mom72_1004.npy', mmap_mode='r')[s0:i_end, :])
    P = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
    C = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
    AT = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
    Hs = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
    Ls = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
    MOM6 = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
    for j, sym in enumerate(SYMS):
        key = sym if sym.endswith('-USDT-SWAP') else sym + '-USDT-SWAP'
        m = models.get(key)
        cF = np.asarray(CLm[:, j], dtype=np.float64); hF = np.asarray(Hm[:, j], dtype=np.float64); lF = np.asarray(Lm[:, j], dtype=np.float64)
        if not np.isfinite(cF).any():
            continue
        trF = np.full(Tg, np.nan)
        trF[0] = hF[0]-lF[0] if np.isfinite(hF[0]) else 0.0
        trF[1:] = np.maximum(hF[1:]-lF[1:], np.maximum(np.abs(hF[1:]-cF[:-1]), np.abs(lF[1:]-cF[:-1])))
        trv = np.nan_to_num(trF, nan=0.0)
        seed = float(np.nanmean(trF[:14])) if np.isfinite(trF[:14]).any() else 0.0
        a = lfilter([1/14.0], [1.0, -13.0/14.0], trv, zi=[seed*13/14])
        aF = np.asarray(a[0] if isinstance(a, tuple) else a, dtype=np.float64)
        cs = cF[s0:i_end]; hs = hF[s0:i_end]; ls = lF[s0:i_end]
        if m is not None and np.isfinite(cs).any():
            f = mtf_feat.features_col(cs, hs, ls, j).astype(np.float64)
            w = np.array(m['w'], dtype=np.float64); b = float(m['b'])
            P[:, j] = (1.0/(1.0+np.exp(-(f[WARM:] @ w + b)))).astype(np.float32)
        C[:, j] = cs[WARM:]; Hs[:, j] = hs[WARM:]; Ls[:, j] = ls[WARM:]
        AT[:, j] = aF[s0:i_end][WARM:]
        mm6 = np.full(len(cs), np.nan)
        if len(cs) > 72:
            with np.errstate(divide='ignore', invalid='ignore'):
                mm6[72:] = (cs[72:]/cs[:-72] - 1.0) * 100
        MOM6[:, j] = mm6[WARM:]
    hour_seg = HOUR[i0:i_end]
    COST, LEV, STAKE = 0.2132, 10, 0.1
    HOLD, MAXPOS = 72, 5

    def sim(block=None):
        equity = 1.0
        open_pos = []; held = np.zeros(Ng, bool)
        n = 0; hpnl = np.zeros(24)
        for ti in range(seg_rows):
            still = []
            for p in open_pos:
                j = p['j']; cl = C[ti, j]
                if not np.isfinite(cl) or ti <= p['ti']:
                    still.append(p); continue
                p['bars'] += 1
                hit_sl = np.isfinite(Hs[ti, j]) and Hs[ti, j] >= p['sl']
                hit_tp = np.isfinite(Ls[ti, j]) and Ls[ti, j] <= p['tp']
                if hit_sl or hit_tp or p['bars'] >= HOLD:
                    px = p['sl'] + (p['sl']-p['epx'])*0.5 if hit_sl else (p['tp'] if hit_tp else cl)
                    ret = (px/p['epx'] - 1.0)*-100.0
                    pnl = (ret - COST)/100.0*LEV*STAKE
                    equity *= (1+pnl); n += 1
                    hpnl[int(hour_seg[ti])] += pnl
                    held[j] = False
                    continue
                still.append(p)
            open_pos = still
            if len(open_pos) >= MAXPOS:
                continue
            if block:
                a0, a1 = block
                h = int(hour_seg[ti])
                inblk = (a0 <= h < a1) if a0 < a1 else (h >= a0 or h < a1)
                if inblk:
                    continue
            row = P[ti]
            for j in np.where(np.isfinite(row) & (row <= 0.30) & ~held)[0]:
                if len(open_pos) >= MAXPOS: break
                px = C[ti, j]; atr = AT[ti, j]
                if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0 or atr/px*100 < 0.05: continue
                mom6 = MOM6[ti, j]
                if np.isfinite(mom6) and mom6 > 20: continue
                sl_d = max(min(8.0*atr, px*0.08), px*0.02)
                tp_d = max(12.0*atr, px*0.04)
                open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-tp_d, ti=ti, bars=0))
                held[j] = True
        return equity, n, hpnl

    print(f'\n===== {label} ({seg_rows} bar) =====')
    arms = [('无闸(基线)', None), ('禁02-03', (2, 3)), ('禁01-04 美东下午', (1, 4)), ('禁23-04 全夜盘', (23, 4)), ('禁21-04 全美盘', (21, 4))]
    for tag, blk in arms:
        eq, n, hp = sim(blk)
        if blk is None:
            top = sorted(range(24), key=lambda h: hp[h])
            print(f'  {tag:16s} {eq:>9.2f}x {n:>5}笔   逐小时PnL最差: ' + ' '.join(f'{h}时{hp[h]:+.2f}' for h in top[:4]) + ' | 最好: ' + ' '.join(f'{h}时{hp[h]:+.2f}' for h in top[-3:][::-1]))
        else:
            print(f'  {tag:16s} {eq:>9.2f}x {n:>5}笔')

run_period('2026-09-23T00:00', '2026-10-05T00:00', '近段')
run_period('2026-02-01T00:00', '2026-09-23T00:00', '12窗时代')
