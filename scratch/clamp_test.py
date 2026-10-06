# -*- coding: utf-8 -*-
"""分歧源#2测试: 实盘SL强平收窄链搬进回测
   链: ①lev自适应 levMax=100/(2.353+300mmr) ②sl=min(8ATR,8%,0.8×liqDist, 0.85×(liqDist-buffer))
       ③liqDist=(1/lev-mmr)×100 buffer=max(2mmr,15%liqDist) ④sl<2%→拒单
   与基线(固定SL=min(8ATR,8%))对比 = 强平收窄吃掉多少"""
import os, sys, json, time
import numpy as np
import urllib.request
from datetime import datetime, timezone, timedelta

os.environ.setdefault('OMP_NUM_THREADS', '1')
sys.path.insert(0, r'C:\Users\A\Desktop\text\short-opt-lab\scripts')
import mtf_feat

# 1) 全币 MMR (公共接口, 无需签名)
def fetch_mmr():
    req = urllib.request.Request('https://www.okx.com/api/v5/public/instruments?instType=SWAP',
                                 headers={'User-Agent': 'Mozilla/5.0'})
    d = json.loads(urllib.request.urlopen(req, timeout=30).read())
    out = {}
    for inst in d.get('data', []):
        try:
            out[inst['instId'].replace('-USDT-SWAP', '')] = float(inst['mmr'])
        except Exception:
            pass
    return out

# 优先用批量拉好的逐币MMR(实盘真源position-tiers), 兜底=fetch_mmr()
import os.path
MMR = {}
if os.path.exists('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/mmr_tiers.json'):
    MMR = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/mmr_tiers.json'))
    print(f'MMR 来源: scratch/mmr_tiers.json ({len(MMR)}币)')
if not MMR:
    MMR = fetch_mmr()
print(f'MMR 币数: {len(MMR)}  样例: ON={MMR.get("ON")} BTC={MMR.get("BTC")} CASHCAT={MMR.get("CASHCAT")}')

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

COST, STAKE = 0.2132, 0.1
HOLD, MAXPOS = 72, 5
tl_seg = TL[i0:i_end]
SL_FLOOR = 2.0

def live_sl(j, px, atr, lev):
    """实盘SL收窄链 → (sl_pct, lev_final, rejected)"""
    bare = SYMS[j].split('-')[0]
    mmr = MMR.get(bare, 0.005)
    levMax = int(100.0 / (SL_FLOOR/0.85 + 300.0*mmr))
    if levMax >= 1 and lev > levMax:
        lev = levMax
    liqDist = (1.0/lev - mmr) * 100.0
    buffer = max(2.0*mmr*100.0, 0.15*liqDist)
    consDist = liqDist - buffer
    slCap = 0.85 * consDist
    slPct = min(8.0*atr/px*100.0, 8.0, 0.8*liqDist, slCap)
    if slPct < SL_FLOOR:
        return 0.0, lev, True
    return slPct, lev, False

def sim(clamp):
    equity = 1.0
    open_pos = []; held = np.zeros(Ng, bool)
    n = w = 0; win_sum = loss_sum = 0.0
    rejected = 0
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
                px = p['sl'] if hit_sl else (p['tp'] if hit_tp else cl)
                ret = (px/p['epx'] - 1.0)*-100.0
                lev = p['lev']
                pnl = (ret - COST)/100.0*lev*STAKE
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
            lev = 10
            if clamp:
                slPct, lev, rej = live_sl(int(j), px, atr, lev)
                if rej:
                    rejected += 1
                    continue
                sl_d = px * slPct / 100.0
            else:
                sl_d = min(8.0*atr, px*0.08)
            open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-12.0*atr, ti=ti, bars=0, lev=lev))
            held[j] = True
    return equity, n, w/max(n,1), win_sum/max(w,1), loss_sum/max(n-w,1), rejected

print(f'\n{"臂":30s} {"连乘":>8s} {"笔数":>5s} {"胜率":>5s} {"均赢":>7s} {"均亏":>7s} {"拒单":>5s}')
eq, n, wr, aw, al, rj = sim(False)
print(f'{"基线(回测口径 SL=min(8ATR,8%))":30s} {eq:>8.2f} {n:>5} {wr:.0%} {aw*100:>+6.2f}% {al*100:>+6.2f}% {rj:>5}')
eq, n, wr, aw, al, rj = sim(True)
print(f'{"实盘收窄链(clamp+地板拒单+降杠杆)":30s} {eq:>8.2f} {n:>5} {wr:.0%} {aw*100:>+6.2f}% {al*100:>+6.2f}% {rj:>5}')
