# -*- coding: utf-8 -*-
"""daily3y.py v2 — 当前生产系统 3 年逐日回测 (LR空 mtf7b + rel12up做多1012, 现役闸栈)
口径(与引擎源码逐行核实):
  空: p<=pickThr(upBoth= BTC30d>0且本币30d>0 -> 0.30 / 非双涨: 池24h<-1%->0.35 else 0.30)
  多: 0.85<=p<0.90 (band模式 p99门跳过, p>=0.90狂热尾巴拒), 多单禁美股
  出场: SL dist=max(min(12*ATR,8%),2%) TP dist=max(36*ATR,4%); 空72bar/多48bar超时; SL成交x1.5穿仓
  闸: btc_up_pause(BTC24h>=+2%禁空) chase(6h>+20%禁空) top_prox(距24h高<1%禁空)
      night_mom24(23:00-06:00 mom24>3%禁空) us窗口(夏21:20-06:00/冬22:20-06:00/周末23:00-06:00)
      美股币额外(夏21:20-07:00/冬22:20-07:00/周末全禁) loss_cooldown(2连亏->288bar/币)
  仓位: 4槽共享(多<=2) 单币1仓 风险预算12%权益@SL 名义cap 2.0x 复利
  费: 主口径返佣+10bp往返; 敏感性=21.32bp成本(汇总行)
  禁: OK掩码(全宇宙) funding_short(数据仅6.5月不计)
  惰性出场: 候选只存入场参数, 成交(槽/冷却通过)才走72bar出场walk
"""
import os, sys, time, json, zipfile, shutil, re, heapq
import numpy as np
from scipy.signal import lfilter
from scipy.ndimage import maximum_filter1d
from datetime import datetime, timezone, timedelta

os.environ['OMP_NUM_THREADS'] = '1'
os.environ['OPENBLAS_NUM_THREADS'] = '1'
os.environ['MKL_NUM_THREADS'] = '1'
np.seterr(all='ignore')

NPZ = 'E:/quant-cache/exp077_pool_npz/'
WORK = 'D:/quant-cache/daily3y_tmp/'
os.makedirs(WORK, exist_ok=True)
CST = timezone(timedelta(hours=8))
T0 = time.time()

def log(*a):
    print(f"[{time.time()-T0:6.1f}s]", *a, flush=True)

def extract(npz_file, member, out):
    if os.path.exists(out) and os.path.getsize(out) > 1000:
        return out
    with zipfile.ZipFile(NPZ + npz_file) as z, z.open(member + '.npy') as src, open(out, 'wb') as dst:
        shutil.copyfileobj(src, dst, length=1 << 22)
    return out

# ---------- 0. meta ----------
z_lr = np.load(NPZ + 'sig_lrshort_full.npz', mmap_mode='r')
tl_s = np.asarray(z_lr['timeline']).astype(np.int64)
syms = [str(s) for s in np.asarray(z_lr['syms'])]
N = len(tl_s)
del z_lr
z_lg = np.load(NPZ + 'sig_lgbrel12up_retrain_1012_h12.npz', mmap_mode='r')
tl_b = np.asarray(z_lg['timeline']).astype(np.int64)
assert np.array_equal(tl_b[:N], tl_s), 'timeline mismatch'
assert [str(s) for s in np.asarray(z_lg['syms'])] == syms, 'syms mismatch'
del z_lg
Ng = len(syms)
log(f'meta: N={N} x {Ng}, span', datetime.fromtimestamp(tl_s[0] / 1000, CST).strftime('%Y-%m-%d'),
    '->', datetime.fromtimestamp(tl_s[-1] / 1000, CST).strftime('%Y-%m-%d'))

src_go = open(r'C:\Users\A\Desktop\text\quant-engine-go-v2-refactor\internal\risk\gate_basic.go', encoding='utf-8').read()
m = re.search(r'var stockTokenSet = map\[string\]bool\{(.*?)\n\}', src_go, re.S)
STOCK = set(re.findall(r'"([A-Z0-9]+)"', m.group(1)))
is_stock = np.array([s.split('-')[0] in STOCK for s in syms])
btc_i = syms.index('BTC-USDT-SWAP')
log('stock tokens:', len(STOCK))

# ---------- 1. 解流 + 切列 ----------
for f, mem, tag in (('sig_lrshort_full.npz', 'PV', 'PV_s'), ('sig_lgbrel12up_dense_1012_h12.npz', 'PV', 'PV_l'),
                    ('sig_lgbrel12up_retrain_1012_h12.npz', 'CL', 'CL'), ('sig_lgbrel12up_retrain_1012_h12.npz', 'H', 'H'),
                    ('sig_lgbrel12up_retrain_1012_h12.npz', 'L', 'L')):
    extract(f, mem, WORK + f'{tag}.npy')
for name in ('PV_s', 'PV_l', 'CL', 'H', 'L'):
    flag = WORK + f'.{name}.done'
    if os.path.exists(flag):
        log(name, 'split ok (cached)')
        continue
    A = np.load(WORK + name + '.npy')
    rows = min(len(A), N)
    for j in range(Ng):
        np.save(WORK + f'{name}_{j}.npy', np.ascontiguousarray(A[:rows, j]))
    open(flag, 'w').close()
    del A
    log(name, 'split to per-coin')

# ---------- 2. 时间栅格 + 全局闸 ----------
def hour_of(ts): return datetime.fromtimestamp(ts / 1000, CST)
HOUR = np.empty(N, np.int8); MINOD = np.empty(N, np.int16); DOW = np.empty(N, np.int8)
for i in range(N):
    dt = hour_of(int(tl_s[i]))
    HOUR[i] = dt.hour; MINOD[i] = dt.hour * 60 + dt.minute
    DOW[i] = (dt - timedelta(hours=6)).weekday()
def us_dst_flag(d):
    y = d.year
    mar = datetime(y, 3, 1).date(); start = mar + timedelta(days=(6 - mar.weekday()) % 7 + 7)
    nov = datetime(y, 11, 1).date(); end = nov + timedelta(days=(6 - nov.weekday()) % 7)
    return start <= d < end
DST = np.empty(N, bool)
dcur = hour_of(int(tl_s[0])).date(); dN = hour_of(int(tl_s[-1])).date()
day_flag = {}
while dcur <= dN:
    day_flag[dcur.strftime('%Y-%m-%d')] = us_dst_flag(dcur)
    dcur += timedelta(days=1)
for i in range(N):
    DST[i] = day_flag[hour_of(int(tl_s[i])).strftime('%Y-%m-%d')]

def in_range(minod, s, e):
    return (minod >= s) & (minod < e) if s <= e else ((minod >= s) | (minod < e))

blk_all = np.zeros(N, bool); blk_stk = np.zeros(N, bool)
for dst in (0, 1):
    sel = DST == dst
    s_all, e_all = (21 * 60 + 20, 6 * 60) if dst else (22 * 60 + 20, 6 * 60)
    s_stk, e_stk = (21 * 60 + 20, 7 * 60) if dst else (22 * 60 + 20, 7 * 60)
    blk_all |= sel & in_range(MINOD, s_all, e_all)
    blk_stk |= sel & in_range(MINOD, s_stk, e_stk)
wknd = DOW >= 5
blk_all[wknd] = in_range(MINOD[wknd], 23 * 60, 6 * 60)
blk_stk[wknd] = True
night = in_range(MINOD, 23 * 60, 6 * 60)
log('time gates done')

# ---------- 3. 全局序列 (池24h / BTC) ----------
CLm = np.load(WORK + 'CL.npy', mmap_mode='r')
pool24 = np.full(N, np.nan)
for a in range(288, N, 20000):
    b = min(a + 20000, N)
    with np.errstate(all='ignore'):
        r = np.asarray(CLm[a:b], np.float64) / np.asarray(CLm[a - 288:b - 288], np.float64) - 1.0
    r[~np.isfinite(r)] = np.nan
    pool24[a:b] = np.nanmean(r, axis=1)
del CLm
B = np.asarray(np.load(WORK + f'CL_{btc_i}.npy', mmap_mode='r'), np.float64)
btc30 = np.full(N, np.nan); btc30[8640:] = B[8640:] / B[:-8640] - 1.0
btc24 = np.full(N, np.nan); btc24[288:] = B[288:] / B[:-288] - 1.0
del B
log('pool/btc done')

# ---------- 4. per-coin: ATR对拍 + 候选 ----------
RISK, NOTIONAL_CAP, SLOTS, MAXLONG = 0.12, 2.0, 4, 2
SL_ATR, SL_CAP, TP_ATR, SL_FLOOR, TP_FLOOR = 12.0, 0.08, 36.0, 0.02, 0.04
HOLD_S, HOLD_L = 72, 48
FEE_REBATE, FEE_COST = 0.001, -0.002132

zatr_chk = np.load(NPZ + 'sig_lgbrel12up_retrain_1012_h12.npz', mmap_mode='r')['ATR']

def wilder_atr(cl, h, l):
    tr = np.maximum(h[1:] - l[1:], np.maximum(np.abs(h[1:] - cl[:-1]), np.abs(l[1:] - cl[:-1])))
    trv = np.nan_to_num(np.concatenate([[h[0] - l[0] if np.isfinite(h[0]) else 0.0], tr]), nan=0.0)
    seed = float(np.nanmean(trv[:14])) if np.isfinite(trv[:14]).any() else 0.0
    a = lfilter([1 / 14.0], [1.0, -13.0 / 14.0], trv, zi=[seed * 13 / 14])
    return np.asarray(a[0] if isinstance(a, tuple) else a, dtype=np.float64)

cand_blocks = []
atr_ratio = []
log('per-coin candidates...')
for j in range(Ng):
    cl = np.load(WORK + f'CL_{j}.npy', mmap_mode='r')
    h = np.load(WORK + f'H_{j}.npy', mmap_mode='r')
    l = np.load(WORK + f'L_{j}.npy', mmap_mode='r')
    if not np.isfinite(cl).any():
        continue
    clF = np.asarray(cl, np.float64); hF = np.asarray(h, np.float64); lF = np.asarray(l, np.float64)
    atr = wilder_atr(clF, hF, lF)
    if j in (0, 200, 400):
        zz = np.asarray(zatr_chk[:N, j], np.float64)
        msk = np.isfinite(zz) & (zz > 0) & np.isfinite(atr) & (atr > 0)
        if msk.sum() > 1000:
            atr_ratio.append((syms[j].split('-')[0], round(float(np.median(atr[msk] / zz[msk])), 4)))
    with np.errstate(all='ignore'):
        atrp = atr / clF
        sp_arr = np.clip(SL_ATR * atrp, SL_FLOOR, SL_CAP)
        tp_arr = np.maximum(TP_ATR * atrp, TP_FLOOR)
        c30 = np.full(N, np.nan); c30[8640:] = clF[8640:] / clF[:-8640] - 1.0
        c24 = np.full(N, np.nan); c24[288:] = clF[288:] / clF[:-288] - 1.0
        c6 = np.full(N, np.nan); c6[72:] = clF[72:] / clF[:-72] - 1.0
        hi24 = maximum_filter1d(np.nan_to_num(hF, nan=-1e18), size=288)
        upBoth = (btc30 > 0) & (c30 > 0)
        thr = np.where(upBoth, 0.30, np.where(pool24 < -0.01, 0.35, 0.30))
        sig_s = np.asarray(np.load(WORK + f'PV_s_{j}.npy', mmap_mode='r')) <= thr
        pv_l = np.asarray(np.load(WORK + f'PV_l_{j}.npy', mmap_mode='r'))
        sig_l = (pv_l >= 0.85) & (pv_l < 0.90)
        gate_s = (~blk_all) & (~night | ~(c24 > 0.03)) & ~(btc24 >= 0.02) & ~(c6 > 0.20) & ~(clF >= 0.99 * hi24)
        if is_stock[j]:
            gate_s &= ~blk_stk
            sig_l = np.zeros(N, bool)
        else:
            sig_l &= ~blk_all
        ok_px = np.isfinite(clF) & (clF > 0) & np.isfinite(atr) & (atr > 0)
    ts_ = np.flatnonzero(sig_s & gate_s & ok_px)
    tl_ = np.flatnonzero(sig_l & ok_px)
    for arr, side in ((ts_, 'S'), (tl_, 'L')):
        if len(arr) == 0:
            continue
        arr = arr[arr < N - 2]
        cand_blocks.append((arr.astype(np.int64), np.full(len(arr), j, np.int32),
                            np.full(len(arr), side == 'S', bool),
                            sp_arr[arr].astype(np.float32), clF[arr].astype(np.float32),
                            tp_arr[arr].astype(np.float32)))
    if j % 50 == 0:
        log(' coin', j, 'cand rows', sum(len(b[0]) for b in cand_blocks))
del zatr_chk
T_all = np.concatenate([b[0] for b in cand_blocks])
J_all = np.concatenate([b[1] for b in cand_blocks])
S_all = np.concatenate([b[2] for b in cand_blocks])
SP_all = np.concatenate([b[3] for b in cand_blocks])
PX_all = np.concatenate([b[4] for b in cand_blocks])
TP_all = np.concatenate([b[5] for b in cand_blocks])
del cand_blocks
order_idx = np.argsort(T_all, kind='stable')
T_all, J_all, S_all, SP_all, PX_all, TP_all = (a[order_idx] for a in (T_all, J_all, S_all, SP_all, PX_all, TP_all))
log('candidates:', len(T_all), ' atr cross-check(median ratio):', atr_ratio)

# ---------- 5. 惰性出场的组合事件模拟 ----------
Hm_ = [np.load(WORK + f'H_{j}.npy', mmap_mode='r') for j in range(Ng)]
Lm_ = [np.load(WORK + f'L_{j}.npy', mmap_mode='r') for j in range(Ng)]
CLm_ = [np.load(WORK + f'CL_{j}.npy', mmap_mode='r') for j in range(Ng)]

def walk_exit(j, t, is_short, sp, epx, tp):
    hold = HOLD_S if is_short else HOLD_L
    te = min(t + hold, N - 1)
    hh = np.asarray(Hm_[j][t + 1:te + 1], np.float64)
    ll = np.asarray(Lm_[j][t + 1:te + 1], np.float64)
    if is_short:
        slx, tpx = epx * (1 + sp), epx * (1 - tp)
        hit_sl = hh >= slx; hit_tp = ll <= tpx
    else:
        slx, tpx = epx * (1 - sp), epx * (1 + tp)
        hit_sl = ll <= slx; hit_tp = hh >= tpx
    sl_i = np.flatnonzero(hit_sl); tp_i = np.flatnonzero(hit_tp)
    if len(sl_i) and sl_i[0] <= (tp_i[0] if len(tp_i) else 1 << 30):
        return t + 1 + int(sl_i[0]), -1.5 * sp, 'SL'
    if len(tp_i):
        return t + 1 + int(tp_i[0]), tp, 'TP'
    with np.errstate(all='ignore'):
        r = float(CLm_[j][te]) / epx - 1.0
    if not np.isfinite(r):
        return None
    return te, (-r if is_short else r), 'TO'

open_h = []
open_syms = set()
loss_streak = {}
cool_until = {}
long_n = 0
TR = []   # [t_in, t_out, j, side, f, notional, eq_entry, eq_after]
for i in range(len(T_all)):
    while open_h and open_h[0][0] <= T_all[i]:
        te, k = heapq.heappop(open_h)
        rec = TR[k]
        open_syms.discard(rec[2])
        if rec[3] == 'L':
            long_n -= 1
        if rec[4] > 0:
            loss_streak[rec[2]] = 0
        else:
            ls = loss_streak.get(rec[2], 0) + 1
            loss_streak[rec[2]] = ls
            if ls >= 2:
                cool_until[rec[2]] = rec[1] + 288
    j = int(J_all[i]); t = int(T_all[i]); is_short = bool(S_all[i])
    if j in open_syms:
        continue
    if cool_until.get(j, -1) > t:
        continue
    if len(open_h) >= SLOTS:
        continue
    if (not is_short) and long_n >= MAXLONG:
        continue
    sp = float(SP_all[i]); epx = float(PX_all[i]); tp = float(TP_all[i])
    if not (np.isfinite(sp) and sp > 0 and np.isfinite(epx) and epx > 0):
        continue
    w = walk_exit(j, t, is_short, sp, epx, tp)
    if w is None:
        continue
    t_out, ret, kind = w
    notional = min(RISK / (1.5 * sp), NOTIONAL_CAP)   # 引擎口径: 最坏亏(含穿仓1.5x)=12%权益
    f = (ret + FEE_REBATE) * notional
    TR.append([t, t_out, j, 'S' if is_short else 'L', f, notional, 0.0, 0.0, ret, sp, tp, kind])
    heapq.heappush(open_h, (t_out, len(TR) - 1))
    open_syms.add(j)
    if not is_short:
        long_n += 1
order = sorted(range(len(TR)), key=lambda k: (TR[k][1], TR[k][0]))
eq = 100.0
for k in order:
    TR[k][6] = eq
    eq = eq * (1.0 + TR[k][4])
    TR[k][7] = eq
log('accepted:', len(TR), 'final eq(100起步):', round(eq, 2))

eqc = 100.0
for k in order:
    f2 = TR[k][4] + (FEE_COST - FEE_REBATE) * TR[k][5]
    eqc *= (1.0 + f2)
log('cost-variant final eq:', round(eqc, 2))

# ---------- 6. 聚合 ----------
day_pnl, mon_pnl, year_stats = {}, {}, {}
for k in order:
    t_in, t_out, j, side, f, notional, eqe, eqa = TR[k][:8]
    d = datetime.fromtimestamp(tl_s[t_out] / 1000, CST).strftime('%Y-%m-%d')
    pnl_u = eqa - eqe
    day_pnl[d] = day_pnl.get(d, 0.0) + pnl_u
    mon_pnl[d[:7]] = mon_pnl.get(d[:7], 0.0) + pnl_u
    ys = d[:4] + ('H2' if d[5:7] >= '07' else 'H1')
    st = year_stats.setdefault(ys, [0, 0.0, 0])
    st[0] += 1; st[1] += f; st[2] += 1 if f > 0 else 0
print('\n===== 逐年/半年 | 共 %d 笔, 期末 %.1fU (100起步) | 21.32bp成本口径期末 %.1fU =====' % (len(TR), eq, eqc))
for ys in sorted(year_stats):
    n, pf, nw = year_stats[ys]
    print(f'{ys}: n={n:5d} win={nw:5d}({nw/n*100:4.1f}%) sum(f)={pf*100:+9.1f}eq%')
days = sorted(day_pnl)
vals = np.array([day_pnl[d] for d in days])
g = int((vals > 0).sum())
print(f'\n逐日: 有交易日 {len(days)}, 绿 {g} ({g/len(days)*100:.0f}%), 红 {len(days)-g}')
print(f'日均 {vals.mean():+.2f}U 中位 {np.median(vals):+.2f}U')
print('\n最差 12 天:')
for d in sorted(days, key=lambda d: day_pnl[d])[:12]:
    print(f'  {d}  {day_pnl[d]:+8.2f}U')
print('\n最好 8 天:')
for d in sorted(days, key=lambda d: -day_pnl[d])[:8]:
    print(f'  {d}  {day_pnl[d]:+8.2f}U')
print('\n===== 月度 (U, 100起步复利) =====')
for m in sorted(mon_pnl):
    print(f'{m}  {mon_pnl[m]:+9.2f}U')

i0 = int(np.searchsorted(tl_s, int(datetime(2026, 2, 1, tzinfo=CST).timestamp() * 1000)))
i1 = int(np.searchsorted(tl_s, int(datetime(2026, 9, 23, tzinfo=CST).timestamp() * 1000)))
sub = [TR[k] for k in order if TR[k][3] == 'S' and i0 <= TR[k][0] < i1]
if sub:
    print(f'\n[对账] 2026-02~09 空单: {len(sub)} 笔, 每笔均f {np.mean([r[4] for r in sub])*100:+.3f}%eq  (234x原件: 662笔/每笔+0.86%)')

byday = {}
for k in order:
    d = datetime.fromtimestamp(tl_s[TR[k][1]] / 1000, CST).strftime('%Y-%m-%d')
    byday.setdefault(d, []).append(TR[k])
np.savez(WORK + 'TR.npz', t_in=np.array([r[0] for r in TR]), t_out=np.array([r[1] for r in TR]),
         j=np.array([r[2] for r in TR]), side=np.array([r[3] for r in TR]),
         f=np.array([r[4] for r in TR]), notional=np.array([r[5] for r in TR]),
         eqe=np.array([r[6] for r in TR]), eqa=np.array([r[7] for r in TR]),
         ret=np.array([r[8] for r in TR]), sp=np.array([r[9] for r in TR]),
         tp=np.array([r[10] for r in TR]), kind=np.array([r[11] for r in TR]))
print(chr(10) + '===== worst days by equity pct | breaker20pct per era =====')
rows_pct = []
fire_by_era = {}
for d in sorted(byday):
    trs = sorted(byday[d], key=lambda r: r[1])
    eq_day = trs[0][6]
    cum = sum(r[7] - r[6] for r in trs)
    pct = cum / eq_day * 100 if eq_day > 0 else 0.0
    trig = None; c2 = 0.0
    for r in trs:
        c2 += r[7] - r[6]
        if trig is None and c2 <= -0.20 * eq_day:
            trig = r[0]
    era = d[:4] + ('H2' if d[5:7] >= '07' else 'H1')
    if trig is not None:
        fire_by_era[era] = fire_by_era.get(era, 0) + 1
    rows_pct.append((d, pct, cum, eq_day))
print('worst 12 days (pct of day-start equity):')
for d, pct, cum, eqd in sorted(rows_pct, key=lambda r: r[1])[:12]:
    print(f'  {d}  {pct:+7.1f}%  ({cum:+8.2f}U @eq{eqd:.0f})')
era_day = {}
for d, pct, cum, eqd in rows_pct:
    era = d[:4] + ('H2' if d[5:7] >= '07' else 'H1')
    a = era_day.setdefault(era, [0, 0])
    a[0] += 1
    if pct > 0:
        a[1] += 1
print(chr(10) + 'per-era: green-day ratio + breaker20 fire days')
for era in sorted(era_day):
    n, g = era_day[era]
    print(f'  {era}: traded {n:4d}  green {g:4d} ({g/n*100:4.1f}%)  breaker-fire {fire_by_era.get(era,0):3d}')
log('DONE')
