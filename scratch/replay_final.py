# -*- coding: utf-8 -*-
"""终审重放: mtf7b包(实盘同款) 09-23→10-04 全419币打分 + 机器模拟(现役参数)
   输出: 逐日P&L + 夜盘21-23vs白天分账 → 与真账对账"""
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
_tz = timezone(timedelta(hours=8))
print('重放段:', datetime.fromtimestamp(int(TL[i0])/1000, _tz), '→', datetime.fromtimestamp(int(TL[i_end-1])/1000, _tz), f'({seg_rows}行)')
t0 = time.time()
P = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
C = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
AT = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
MOM6 = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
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
    C[:, j] = cs
    # ATR14(近似同引擎口径)
    tr = np.maximum(hs[1:]-ls[1:], np.maximum(np.abs(hs[1:]-cs[:-1]), np.abs(ls[1:]-cs[:-1])))
    atr = np.full(len(cs), np.nan)
    if len(tr) >= 14:
        k = np.ones(14)/14.0
        atr[14:] = np.convolve(tr, k, mode='valid')
    AT[:, j] = atr
    # pre6h动量(72根)
    mm6 = np.full(len(cs), np.nan)
    if len(cs) > 72:
        with np.errstate(divide='ignore', invalid='ignore'):
            mm6[72:] = (cs[72:]/cs[:-72] - 1.0) * 100
    MOM6[:, j] = mm6
print(f'打分完成 {time.time()-t0:.0f}s')

# 机器模拟: p<=0.30 空, SL=min(8*ATR,8%), TP=12*ATR, HOLD=72根, 5床, 追涨>20%禁, COST=21.32bp, LEV=10, STAKE=0.1
COST, LEV, STAKE = 0.2132, 10, 0.1
MAXPOS, HOLD = 5, 72
tl_seg = TL[i0:i_end]
tz = timezone(timedelta(hours=8))
tz0 = tz
equity = 1.0
NTRADES = [0]; NW = [0]
open_pos = []; held = np.zeros(Ng, bool)
cd = np.zeros(Ng, np.int64)
day_pnl = {}
seg_pnl = {'us': 0.0, 'd': 0.0, 'e': 0.0, 'n': 0.0}
day_cnt = {}
for ti in range(seg_rows):
    still = []
    for p in open_pos:
        j = p['j']; cl = C[ti, j]
        if not np.isfinite(cl) or ti <= p['ti']:
            still.append(p); continue
        p['bars'] += 1
        epx, sl_px, tp_px = p['epx'], p['sl'], p['tp']
        hit_sl = np.isfinite(Hm[i0+ti, j]) and Hm[i0+ti, j] >= sl_px
        hit_tp = np.isfinite(Lm[i0+ti, j]) and Lm[i0+ti, j] <= tp_px
        if hit_sl or hit_tp or p['bars'] >= HOLD:
            px = sl_px if hit_sl else (tp_px if hit_tp else cl)
            ret = (px/epx - 1.0)*-100.0
            pnl = (ret - COST)/100.0*LEV*STAKE
            equity *= (1+pnl)
            NTRADES[0] += 1
            NW[0] += (1 if pnl > 0 else 0)
            dkey = datetime.fromtimestamp(p['ts']/1000, tz).strftime('%m-%d')
            day_pnl[dkey] = day_pnl.get(dkey, 0) + pnl
            bj = (p['ts']//1000 + 8*3600) % 86400 // 3600
            seg = 'us' if 21 <= bj < 23 else ('d' if 6 <= bj < 17 else ('e' if 17 <= bj < 21 else 'n'))
            seg_pnl[seg] += pnl
            held[j] = False
            continue
        still.append(p)
    open_pos = still
    if len(open_pos) >= MAXPOS:
        continue
    row = P[ti]
    for j in np.where(np.isfinite(row) & (row <= 0.30) & ~held & (cd <= ti))[0]:
        if len(open_pos) >= MAXPOS:
            break
        px = C[ti, j]; atr = AT[ti, j]
        if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0:
            continue
        if atr/px*100 < 0.05:
            continue
        mom6 = MOM6[ti, j]
        if np.isfinite(mom6) and mom6 > 20:
            continue
        sl_d = min(8.0*atr, px*0.08)
        open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-12.0*atr, ti=ti, bars=0, ts=int(tl_seg[ti])))
        held[j] = True

print(f'\n=== 机器重放 09-23→10-04 (现役参数, 空单) ===')
print(f'期末权益乘数: {equity:.4f} (即 {"+" if equity>1 else ""}{(equity-1)*100:.2f}%)')
print(f'机器总笔数: {NTRADES[0]} (日均 {NTRADES[0]/12:.1f})  胜率 {NW[0]}/{NTRADES[0]}')
print('\n日期    机器P&L(×权益)')
for d in sorted(day_pnl):
    print(f'{d}  {day_pnl[d]*100:>+7.2f}%')
print(f'\n分段: 美盘21-23 {seg_pnl["us"]*100:+.2f}%  白天{seg_pnl["d"]*100:+.2f}%  17-21 {seg_pnl["e"]*100:+.2f}%  凌晨{seg_pnl["n"]*100:+.2f}%')
