# -*- coding: utf-8 -*-
"""recon_layers.py — 逐层对质: 信号层->闸层->槽位层->冷却->仓位, 归因2026近月利润泄漏
层定义(长侧):
  L0 raw band [0.85,0.90) 全候选(含美股/含夜间窗)
  L1 +时间窗(~blk_all)
  L2 +禁美股多
  L3 +组合槽位(4槽共享, 多<=2, 空不限)  = 生产现状
  L3b 槽位变体: 空<=2 (给多留2床)        = 10-07提案maxShortPos
  L3c 多独享槽(空单不占)
  L4 +连亏冷却(2连亏->288bar/币)
  L5 +风险仓位(每笔12%风险@SL) 对比 均匀仓位
空侧: S0=过闸候选(现役闸栈) S3=+槽位 S5=+风险仓位
"""
import os, time, re, heapq
import numpy as np
from scipy.signal import lfilter
from scipy.ndimage import maximum_filter1d
from datetime import datetime, timezone, timedelta

os.environ['OMP_NUM_THREADS'] = '1'
os.environ['OPENBLAS_NUM_THREADS'] = '1'
np.seterr(all='ignore')
WORK = 'D:/quant-cache/daily3y_tmp/'
NPZ = 'E:/quant-cache/exp077_pool_npz/'
CST = timezone(timedelta(hours=8))
T0 = time.time()
def log(*a): print(f"[{time.time()-T0:6.1f}s]", *a, flush=True)

tl = np.asarray(np.load(NPZ + 'sig_lrshort_full.npz', mmap_mode='r')['timeline']).astype(np.int64)
syms = [str(s) for s in np.asarray(np.load(NPZ + 'sig_lrshort_full.npz', mmap_mode='r')['syms'])]
N = len(tl); Ng = len(syms)
src_go = open(r'C:\Users\A\Desktop\text\quant-engine-go-v2-refactor\internal\risk\gate_basic.go', encoding='utf-8').read()
m = re.search(r'var stockTokenSet = map\[string\]bool\{(.*?)\n\}', src_go, re.S)
STOCK = set(re.findall(r'"([A-Z0-9]+)"', m.group(1)))
is_stock = np.array([s.split('-')[0] in STOCK for s in syms])
btc_i = syms.index('BTC-USDT-SWAP')

def hof(ts): return datetime.fromtimestamp(ts / 1000, CST)
MINOD = np.empty(N, np.int16); DOW = np.empty(N, np.int8); DAYKEY = []
for i in range(N):
    dt = hof(int(tl[i]))
    MINOD[i] = dt.hour * 60 + dt.minute
    DOW[i] = (dt - timedelta(hours=6)).weekday()
    DAYKEY.append(dt.strftime('%Y-%m-%d'))
DAYKEY = np.array(DAYKEY)
def us_dst_flag(d):
    y = d.year
    mar = datetime(y, 3, 1).date(); start = mar + timedelta(days=(6 - mar.weekday()) % 7 + 7)
    nov = datetime(y, 11, 1).date(); end = nov + timedelta(days=(6 - nov.weekday()) % 7)
    return start <= d < end
dayflag = {}
dcur = hof(int(tl[0])).date(); dN = hof(int(tl[-1])).date()
while dcur <= dN:
    dayflag[dcur.strftime('%Y-%m-%d')] = us_dst_flag(dcur)
    dcur += timedelta(days=1)
DST = np.array([dayflag[d] for d in DAYKEY])
def in_range(minod, s, e):
    return (minod >= s) & (minod < e) if s <= e else ((minod >= s) | (minod < e))
blk_all = np.zeros(N, bool)
for dst in (0, 1):
    sel = DST == dst
    s_all, e_all = (21 * 60 + 20, 6 * 60) if dst else (22 * 60 + 20, 6 * 60)
    blk_all |= sel & in_range(MINOD, s_all, e_all)
wknd = DOW >= 5
blk_all[wknd] = in_range(MINOD[wknd], 23 * 60, 6 * 60)
night = in_range(MINOD, 23 * 60, 6 * 60)
log('time grids')

CLm = np.load(WORK + 'CL.npy', mmap_mode='r')
pool24 = np.full(N, np.nan)
for a in range(288, N, 20000):
    b = min(a + 20000, N)
    with np.errstate(all='ignore'):
        r = np.asarray(CLm[a:b], np.float64) / np.asarray(CLm[a - 288:b - 288], np.float64) - 1.0
    r[~np.isfinite(r)] = np.nan
    pool24[a:b] = np.nanmean(r, axis=1)
B = np.asarray(np.load(WORK + f'CL_{btc_i}.npy', mmap_mode='r'), np.float64)
btc30 = np.full(N, np.nan); btc30[8640:] = B[8640:] / B[:-8640] - 1.0
btc24 = np.full(N, np.nan); btc24[288:] = B[288:] / B[:-288] - 1.0
del B
log('pool/btc')

SL_ATR, SL_CAP, TP_ATR, SL_FLOOR, TP_FLOOR = 12.0, 0.08, 36.0, 0.02, 0.04
FEE = 0.001
def wilder_atr(cl, h, l):
    tr = np.maximum(h[1:] - l[1:], np.maximum(np.abs(h[1:] - cl[:-1]), np.abs(l[1:] - cl[:-1])))
    trv = np.nan_to_num(np.concatenate([[h[0] - l[0] if np.isfinite(h[0]) else 0.0], tr]), nan=0.0)
    seed = float(np.nanmean(trv[:14])) if np.isfinite(trv[:14]).any() else 0.0
    a = lfilter([1 / 14.0], [1.0, -13.0 / 14.0], trv, zi=[seed * 13 / 14])
    return np.asarray(a[0] if isinstance(a, tuple) else a, dtype=np.float64)

LONGS = []   # (t, j, sp, epx, tp, win, nstock)
SHORTS = []  # (t, j, sp, epx, tp)  已过闸
raw_short = 0
for j in range(Ng):
    cl = np.load(WORK + f'CL_{j}.npy', mmap_mode='r')
    h = np.load(WORK + f'H_{j}.npy', mmap_mode='r')
    l = np.load(WORK + f'L_{j}.npy', mmap_mode='r')
    if not np.isfinite(cl).any():
        continue
    clF = np.asarray(cl, np.float64); hF = np.asarray(h, np.float64); lF = np.asarray(l, np.float64)
    atr = wilder_atr(clF, hF, lF)
    with np.errstate(all='ignore'):
        atrp = atr / clF
        sp_arr = np.clip(SL_ATR * atrp, SL_FLOOR, SL_CAP)
        tp_arr = np.maximum(TP_ATR * atrp, TP_FLOOR)
        c30 = np.full(N, np.nan); c30[8640:] = clF[8640:] / clF[:-8640] - 1.0
        c24 = np.full(N, np.nan); c24[288:] = clF[288:] / clF[:-288] - 1.0
        c6 = np.full(N, np.nan); c6[72:] = clF[72:] / clF[:-72] - 1.0
        hi24 = maximum_filter1d(np.nan_to_num(hF, nan=-1e18), size=288)
        thr = np.where((btc30 > 0) & (c30 > 0), 0.30, np.where(pool24 < -0.01, 0.35, 0.30))
        pv_s = np.asarray(np.load(WORK + f'PV_s_{j}.npy', mmap_mode='r'))
        sig_s = pv_s <= thr
        gate_s = (~blk_all) & (~night | ~(c24 > 0.03)) & ~(btc24 >= 0.02) & ~(c6 > 0.20) & ~(clF >= 0.99 * hi24)
        if is_stock[j]:
            gate_s &= ~((DST == 1) & in_range(MINOD, 21 * 60 + 20, 7 * 60))
            gate_s &= ~((DST == 0) & in_range(MINOD, 22 * 60 + 20, 7 * 60))
            gate_s[wknd] = False
        ok_px = np.isfinite(clF) & (clF > 0) & np.isfinite(atr) & (atr > 0)
        pv_l = np.asarray(np.load(WORK + f'PV_l_{j}.npy', mmap_mode='r'))
        band_l = (pv_l >= 0.85) & (pv_l < 0.90) & ok_px & np.isfinite(pv_l)
    raw_short += int((sig_s & ok_px).sum())
    ts_ = np.flatnonzero(sig_s & gate_s & ok_px)
    for t in ts_[ts_ < N - 2]:
        SHORTS.append((int(t), j, float(sp_arr[t]), float(clF[t]), float(tp_arr[t])))
    tl_ = np.flatnonzero(band_l)
    for t in tl_[tl_ < N - 2]:
        LONGS.append((int(t), j, float(sp_arr[t]), float(clF[t]), float(tp_arr[t]),
                      bool(~blk_all[t]), bool(not is_stock[j]), float(pv_l[t])))
    if j % 100 == 0:
        log(' coin', j, 'L', len(LONGS), 'S', len(SHORTS))
log('candidates: longs', len(LONGS), 'shorts(gated)', len(SHORTS), 'raw short sig', raw_short)

Hm_ = [np.load(WORK + f'H_{j}.npy', mmap_mode='r') for j in range(Ng)]
Lm_ = [np.load(WORK + f'L_{j}.npy', mmap_mode='r') for j in range(Ng)]
CLm_ = [np.load(WORK + f'CL_{j}.npy', mmap_mode='r') for j in range(Ng)]
def walk(j, t, is_short, sp, epx, tp, hold):
    te = min(t + hold, N - 1)
    hh = np.asarray(Hm_[j][t + 1:te + 1], np.float64)
    ll = np.asarray(Lm_[j][t + 1:te + 1], np.float64)
    if is_short:
        hit_sl = hh >= epx * (1 + sp); hit_tp = ll <= epx * (1 - tp)
    else:
        hit_sl = ll <= epx * (1 - sp); hit_tp = hh >= epx * (1 + tp)
    si = np.flatnonzero(hit_sl); ti = np.flatnonzero(hit_tp)
    if len(si) and si[0] <= (ti[0] if len(ti) else 1 << 30):
        return t + 1 + int(si[0]), -1.5 * sp
    if len(ti):
        return t + 1 + int(ti[0]), tp
    with np.errstate(all='ignore'):
        r = float(CLm_[j][te]) / epx - 1.0
    if not np.isfinite(r):
        return None
    return te, (-r if is_short else r)

def settle(cands, is_short, hold):
    out = []
    for c in cands:
        t, j, sp, epx, tp = c[:5]
        w = walk(j, t, is_short, sp, epx, tp, hold)
        if w is None:
            continue
        out.append((t, w[0], j, sp, epx, w[1]))
    return out

log('settle longs...')
LS = settle([(c[0], c[1], c[2], c[3], c[4]) for c in LONGS], False, 48)
LWIN = [s for s, c in zip(LS, [c for c in LONGS if walk is not None][:0])] if False else None
# map flags onto settled longs (settle preserves order except drops)
li = 0; LS_flagged = []
for c in LONGS:
    if li < len(LS) and LS[li][0] == c[0] and LS[li][2] == c[1]:
        LS_flagged.append(LS[li] + (c[5], c[6], c[7])); li += 1
LS = LS_flagged
log('longs settled', len(LS))
log('settle shorts...')
SS = settle(SHORTS, True, 72)
log('shorts settled', len(SS))

def mon_stats(rows, ret_idx=5, filt=None):
    mon = {}
    for r in rows:
        if filt is not None and not filt(r):
            continue
        m = DAYKEY[r[1]][:7] if False else datetime.fromtimestamp(int(tl[r[1]]) / 1000, CST).strftime('%Y-%m')
        mon.setdefault(m, []).append(r[ret_idx] + FEE)
    return mon

def show(tag, mon, months):
    vals = []
    for m in months:
        v = mon.get(m, [])
        if v:
            vals.append(f'{m[2:]}:{np.mean(v)*100:+.2f}%({len(v)})')
    print(f'{tag:<26} ' + '  '.join(vals))

months = ['2025-10','2025-11','2025-12','2026-01','2026-02','2026-03','2026-04','2026-05','2026-06','2026-07','2026-08','2026-09']
print(NL := chr(10) + '===== LONG layers: per-笔 uniform (n) =====')
show('L0 raw band', mon_stats(LS), months)
show('L1 +时间窗', mon_stats(LS, filt=lambda r: r[6]), months)
show('L2 +禁美股', mon_stats(LS, filt=lambda r: r[6] and r[7]), months)

# portfolio sims
SKIP = {}
def portfolio(trades_L, trades_S, maxlong, cap_short, use_cool=True, use_risk=True, slots=4, longs_first=False, by_score=False):
    # rows: (t_in, t_out, j, sp, epx, ret, is_short, p)
    side_rows = [(t[0], t[1], t[2], t[3], t[4], t[5], True, 0.0) for t in trades_S] + \
           [(t[0], t[1], t[2], t[3], t[4], t[5], False, t[8]) for t in trades_L]
    if longs_first:
        side_rows = [(t[0], t[1], t[2], t[3], t[4], t[5], False, t[8]) for t in trades_L] + \
           [(t[0], t[1], t[2], t[3], t[4], t[5], True, 0.0) for t in trades_S]
    allc = side_rows
    if by_score:
        # 引擎语义: strategy字典序(funding<lgb_long<lr_short) -> 长组内异常度降序 -> LR组币序
        allc.sort(key=lambda x: (x[0], 1 if x[6] else 0, -x[7] if not x[6] else x[2]))
    else:
        allc.sort(key=lambda x: x[0])
    open_h = []; open_syms = set(); cool = {}; streak = {}
    long_n = 0; short_n = 0
    TR = []
    for c in allc:
        t_in, t_out, j, sp, epx, ret, is_short = c[:7]
        while open_h and open_h[0][0] <= t_in:
            te, k = heapq.heappop(open_h)
            rec = TR[k]
            open_syms.discard(rec[2])
            if rec[6]:
                short_n -= 1
            else:
                long_n -= 1
            if use_cool:
                if rec[5] > 0:
                    streak[rec[2]] = 0
                else:
                    s2 = streak.get(rec[2], 0) + 1
                    streak[rec[2]] = s2
                    if s2 >= 2:
                        cool[rec[2]] = rec[1] + 288
        mk_ = datetime.fromtimestamp(int(tl[t_in]) / 1000, CST).strftime('%Y-%m')
        if j in open_syms:
            SKIP[(mk_, is_short, 'same-coin')] = SKIP.get((mk_, is_short, 'same-coin'), 0) + 1
            continue
        if use_cool and cool.get(j, -1) > t_in:
            SKIP[(mk_, is_short, 'cooldown')] = SKIP.get((mk_, is_short, 'cooldown'), 0) + 1
            continue
        if len(open_h) >= slots:
            SKIP[(mk_, is_short, 'slots')] = SKIP.get((mk_, is_short, 'slots'), 0) + 1
            continue
        if is_short and short_n >= cap_short:
            SKIP[(mk_, is_short, 'capS')] = SKIP.get((mk_, is_short, 'capS'), 0) + 1
            continue
        if (not is_short) and long_n >= maxlong:
            SKIP[(mk_, is_short, 'maxlong')] = SKIP.get((mk_, is_short, 'maxlong'), 0) + 1
            continue
        notional = min(0.12 / (1.5 * sp), 2.0) if use_risk else 1.0
        f = (ret + FEE) * notional
        TR.append([t_in, t_out, j, sp, ret, f, is_short])
        heapq.heappush(open_h, (t_out, len(TR) - 1))
        open_syms.add(j)
        if is_short:
            short_n += 1
        else:
            long_n += 1
    return TR

def port_stats(tag, TR, months):
    lm = {}; sm = {}
    for r in TR:
        m = datetime.fromtimestamp(int(tl[r[1]]) / 1000, CST).strftime('%Y-%m')
        (sm if r[6] else lm).setdefault(m, []).append(r[5])
    show(tag + ' 多', lm, months)
    show(tag + ' 空', sm, months)

print(NL + '===== PORTFOLIO layers (risk-sizing f) =====')
A = portfolio(LS, SS, 2, 99)
port_stats('L3 生产现状', A, months)
B = portfolio(LS, SS, 2, 2)
port_stats('L3b 空<=2留2床', B, months)
C = portfolio(LS, SS, 4, 0)
port_stats('L3c 多独享', C, months)
D = portfolio(LS, SS, 2, 99, use_cool=False)
port_stats('L4- 无冷却', D, months)
A_uni = portfolio(LS, SS, 2, 99, use_risk=False)
port_stats('L5- 均匀仓位', A_uni, months)
np.savez(WORK + 'LS_SS.npz',
         L=np.array([(r[0], r[1], r[2], r[3], r[4], r[5], r[6], r[7], r[8]) for r in LS], dtype=object), allow_pickle=True)
import pickle
pickle.dump((LS, SS), open(WORK + 'LS_SS.pkl', 'wb'))
A0 = portfolio(LS, SS, 2, 99)
print(chr(10) + 'skip reasons (prod variant A):')
for k in sorted(SKIP, key=lambda k: (k[0], k[1], k[2])):
    if k[0] >= '2026-05' and k[0] <= '2026-07':
        print(' ', k, SKIP[k])
P2 = portfolio(LS, SS, 2, 99, by_score=True)
port_stats('P2 强信号先开', P2, months)
P2u = portfolio(LS, SS, 2, 99, by_score=True, use_risk=False)
port_stats('P2u 强信号先开匀仓', P2u, months)
T1 = portfolio(LS, SS, 999, 999, use_cool=False, use_risk=False, slots=999)
port_stats('T1 无限槽(应=池)', T1, months)
T2 = portfolio(LS, SS, 2, 99, longs_first=True)
port_stats('T2 同bar多先占', T2, months)
print('done')
