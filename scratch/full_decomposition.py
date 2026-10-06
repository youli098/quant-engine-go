# -*- coding: utf-8 -*-
"""全面根因解剖(一次跑完): 12个变体臂 + 漏开138赢单归因 + 出场变形量化
   基线=机器重放(09-23→10-04, mtf7b包, 现役参数) = +217%/223笔
   逐个加实盘现实因子, 看每个吃掉多少 → 根因排名"""
import os, sys, time, json
import numpy as np
from datetime import datetime, timezone, timedelta
from collections import Counter

os.environ.setdefault('OMP_NUM_THREADS', '1')
sys.path.insert(0, r'C:\Users\A\Desktop\text\short-opt-lab\scripts')
import mtf_feat

NPZ = 'E:/quant-cache/exp077_pool_npz/'
zmeta = np.load(NPZ + 'sig_3y_h96_1004.npz', mmap_mode='r')
TL = np.asarray(zmeta['timeline']).astype(np.int64)
SYMS = [str(s) for s in np.asarray(zmeta['syms'])]
Tg, Ng = len(TL), len(SYMS)
CUT = int(np.datetime64('2026-09-23T00:00').astype('datetime64[ms]').astype(np.int64))
ENDC = int(np.datetime64('2026-10-05T00:00').astype('datetime64[ms]').astype(np.int64))
i0 = int(np.searchsorted(TL, CUT))
i_end = int(np.searchsorted(TL, ENDC))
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
BSEG = np.full((seg_rows, Ng), np.nan, dtype=np.float32)  # 用于timeout出场价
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

tl_seg = TL[i0:i_end]
tz8 = timezone(timedelta(hours=8))
COST, LEV, STAKE = 0.2132, 10, 0.1

# BTC日涨跌(供btc_up_pause臂)
btc_j = next((j for j, s in enumerate(SYMS) if s.split('-')[0] == 'BTC'), None)
btc_day = {}
if btc_j is not None:
    for ti in range(seg_rows):
        d = datetime.fromtimestamp(int(tl_seg[ti])/1000, tz8).strftime('%m-%d')
        px = C[ti, btc_j]
        if np.isfinite(px):
            btc_day.setdefault(d, [px, px])
            btc_day[d][1] = px

GLOBAL_STREAK = [0]
def sim(arms):
    """arms: dict of switches"""
    GLOBAL_STREAK[0] = 0
    equity = 1.0
    open_pos = []; held = np.zeros(Ng, bool)
    loss_streak = np.zeros(Ng, np.int64)
    cool_until = np.zeros(Ng, np.int64)
    n = w = 0; win_sum = loss_sum = 0.0
    last_loss_ti = -10**9
    trades = []
    for ti in range(seg_rows):
        # 连亏冷却(全池连亏2笔→288bar)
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
                    px = p['sl']
                    if arms.get('slip'):
                        px = p['sl'] + (p['sl'] - p['epx']) * (arms['slip'] - 1.0)
                elif hit_tp:
                    px = p['tp']
                else:
                    px = cl
                    if arms.get('tmo_slip'):
                        px = cl + (cl - p['epx']) * arms['tmo_slip']
                ret = (px/p['epx'] - 1.0)*-100.0
                pnl = (ret - COST)/100.0*LEV*STAKE
                equity *= (1+pnl)
                n += 1
                if pnl > 0: w += 1; win_sum += pnl
                else:
                    loss_sum += pnl
                    loss_streak[j] += 1
                    if arms.get('loss_cd') == 'coin' and pnl < -0.001 and loss_streak[j] >= 2:
                        cool_until[j] = ti + 288
                        loss_streak[j] = 0
                    if arms.get('loss_cd') == 'global' and pnl < -0.001:
                        GLOBAL_STREAK[0] += 1
                        if GLOBAL_STREAK[0] >= 2:
                            cool_until[j] = ti + 288
                            GLOBAL_STREAK[0] = 0
                    if arms.get('loss_cd') == 'pool' and pnl < -0.001:
                        GLOBAL_STREAK[0] += 1
                        if GLOBAL_STREAK[0] >= 2:
                            cool_until[:] = np.maximum(cool_until, ti + 288)
                            GLOBAL_STREAK[0] = 0
                if pnl > 0 and arms.get('loss_cd') == 'global':
                    GLOBAL_STREAK[0] = 0
                if pnl > 0:
                    loss_streak[j] = 0
                reason = 'SL' if hit_sl else ('TP' if hit_tp else 'TIMEOUT')
                trades.append(dict(sym=SYMS[p['j']].split('-')[0], ets=int(p['ts']), xts=int(tl_seg[ti]),
                                   ret=ret, pnl=pnl, reason=reason))
                held[j] = False
                continue
            still.append(p)
        open_pos = still
        maxpos = arms.get('maxpos', 5)
        per_round = arms.get('per_round', 99)
        if len(open_pos) >= maxpos:
            continue
        # BTC当日涨>2%禁空
        btc_block = False
        if arms.get('btc_pause'):
            d = datetime.fromtimestamp(int(tl_seg[ti])/1000, tz8).strftime('%m-%d')
            if d in btc_day:
                op, cur = btc_day[d]
                if op > 0 and (cur/op - 1) * 100 >= 2.0:
                    btc_block = True
        row = P[ti]
        added = 0
        for j in np.where(np.isfinite(row) & (row <= 0.30) & ~held & (cool_until <= ti))[0]:
            if len(open_pos) >= maxpos or added >= per_round:
                break
            if btc_block:
                break
            px = C[ti, j]; atr = AT[ti, j]
            if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0 or atr/px*100 < 0.05:
                continue
            mom6 = MOM6[ti, j]
            if np.isfinite(mom6) and mom6 > 20:
                continue
            if arms.get('no_2123'):
                dt = datetime.fromtimestamp(int(tl_seg[ti])/1000, tz8)
                mm = dt.hour*60 + dt.minute
                if 21*60+20 <= mm < 23*60:
                    continue
            sl_d = min(8.0*atr, px*0.08)
            open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-12.0*atr, ti=ti, bars=0, ts=int(tl_seg[ti])))
            held[j] = True
            added += 1
    return equity, n, w/max(n,1), win_sum/max(w,1), loss_sum/max(n-w,1), trades

HOLD = 72
print(f'{"臂":34s} {"连乘":>8s} {"笔数":>5s} {"胜率":>5s} {"均赢":>7s} {"均亏":>7s}')
ARMS = [
    ('A0 基线(理想机器)', {}),
    ('A1a 连亏冷却·单币(实盘款)', {'loss_cd': 'coin'}),
    ('A1b 连亏冷却·全局连亏冷本币', {'loss_cd': 'global'}),
    ('A1c 连亏冷却·全池停(上界)', {'loss_cd': 'pool'}),
    ('A2 +BTC涨2%禁空', {'btc_pause': True}),
    ('A3 +止损穿仓1.5x', {'slip': 1.5}),
    ('A4 +止损穿仓2.0x', {'slip': 2.0}),
    ('A5 +超时出场滑点0.3x', {'tmo_slip': 0.3}),
    ('A6 +每轮限3仓', {'per_round': 3}),
    ('A7 +21:20-23:00禁开', {'no_2123': True}),
    ('A8 +仓位上限3', {'maxpos': 3}),
    ('B1 实盘全真(单币冷+BTC禁+穿1.5)', {'loss_cd': 'coin', 'btc_pause': True, 'slip': 1.5}),
    ('B2 实盘全真+穿2.0', {'loss_cd': 'coin', 'btc_pause': True, 'slip': 2.0}),
]
allm = {}
for name, arms in ARMS:
    eq, n, wr, aw, al, tr = sim(arms)
    allm[name] = (tr, eq)
    print(f'{name:34s} {eq:>8.2f} {n:>5} {wr:.0%} {aw*100:>+6.2f}% {al*100:>+6.2f}%')

# A0的赢单里被B1挡掉的归因
tr0 = allm['A0 基线(理想机器)'][0]
trB = {id(t): t for t in allm['B1 实盘全真(冷却+BTC禁+穿1.5+轮3)'][0]}
a0_win_syms = [(t['sym'], t['ets'], t['pnl']) for t in tr0 if t['pnl'] > 0]
print(f'\nA0赢单 {len(a0_win_syms)}笔 Σ{sum(x[2] for x in a0_win_syms)*100:.1f}%')
# B1还在的赢单
b1_keys = {(t['sym'], t['ets']) for t in allm['B1 实盘全真(冷却+BTC禁+穿1.5+轮3)'][0] if t['pnl'] > 0}
missed = [x for x in a0_win_syms if (x[0], x[1]) not in b1_keys]
print(f'B1下消失/变亏的赢单: {len(missed)}笔 Σ{sum(x[2] for x in missed)*100:.1f}%')
