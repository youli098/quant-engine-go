# -*- coding: utf-8 -*-
"""全链对齐模拟器 v2 — 复刻实盘 lr_short 决策链, 与真实台账配对验证
   决策链(与 engine 一致):
   1. p <= thr: thr=pickThr(双涨→thr_up 0.30; 否则 急跌(池24h<-1%)→0.35 / 其余 0.30)
   2. 门: btc_up_pause(BTC当日≥+2%禁空) / loss_cooldown(2连亏→288bar/币) /
           us_open_block(21:20-23:00) / chase_short(6h>20%) / vol_gate(k=0 关) / held
   3. 仓位: MAXPOS=5
   出场: SL=min(8ATR,8%)floor2% / TP=24ATR floor4% / 72bar超时, SL穿仓1.5x, 费21.32bp
   验证: 与 OKX positions-history 台账配对(±30min 同币同向)
"""
import os, sys, time, json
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
import mtf_feat
pack = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json', encoding='utf-8'))
models = pack['models']
try:
    _bak = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json.bak_20261002', encoding='utf-8'))
    for _k, _v in _bak['models'].items():
        if _k not in models:
            models[_k] = _v
except Exception as _e:
    print('bak merge skip', _e)
tz = timezone(timedelta(hours=8))
HOUR = np.array([datetime.fromtimestamp(int(t)/1000, tz).hour for t in TL], dtype=np.int8)
MIN = np.array([(int(t) // 60000) % (24 * 60) for t in TL], dtype=np.int32)

CUT = sys.argv[1] if len(sys.argv) > 1 else '2026-09-23T00:00'
END = sys.argv[2] if len(sys.argv) > 2 else '2026-10-07T14:00'
i0 = int(np.searchsorted(TL, int(np.datetime64(CUT).astype('datetime64[ms]').astype(np.int64))))
i_end = int(np.searchsorted(TL, int(np.datetime64(END).astype('datetime64[ms]').astype(np.int64))))
s0 = max(0, i0 - 2000); WARM = 2000
seg_rows = i_end - i0
mtf_feat._mom = (np.load(NPZ + 'mom4_1004.npy', mmap_mode='r')[s0:i_end, :],
                 np.load(NPZ + 'mom24_1004.npy', mmap_mode='r')[s0:i_end, :],
                 np.load(NPZ + 'mom72_1004.npy', mmap_mode='r')[s0:i_end, :])
tl_seg = TL[i0:i_end]
hour_seg = HOUR[i0:i_end]
min_seg = MIN[i0:i_end]

P = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
C = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
AT = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
Hs = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
Ls = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
MOM6 = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
R30 = np.full((seg_rows, Ng), np.nan, dtype=np.float32)  # 本币30d收益(双涨判定)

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
    for lag, out in ((72, MOM6), (8640, R30)):
        arr = np.full(len(cs), np.nan)
        if len(cs) > lag:
            with np.errstate(divide='ignore', invalid='ignore'):
                arr[lag:] = (cs[lag:]/cs[:-lag] - 1.0) * 100
        out[:, j] = arr[WARM:]
_US_ON = int(np.datetime64('2026-10-06T19:07').astype('datetime64[ms]').astype(np.int64))
_TP24_ON = int(np.datetime64('2026-10-06T22:23').astype('datetime64[ms]').astype(np.int64))
_CHASE_ON = int(np.datetime64('2026-10-04T00:00').astype('datetime64[ms]').astype(np.int64))
print(f'特征完成 {seg_rows}bar', flush=True)

# BTC 状态序列
btc_i = SYMS.index('BTC-USDT-SWAP')
BTCc = C[:, btc_i].astype(np.float64)
BTCr30 = R30[:, btc_i].astype(np.float64)
# BTC 当日开盘 = 北京 0 点后的第一根 bar 收盘近似
btc_day_open = np.full(seg_rows, np.nan)
day_id = MIN // 1440  # 不对, 用小时更稳: 每天起点
cur_open = np.nan
prev_day = -1
for ti in range(seg_rows):
    d = int(tl_seg[ti] // 86400000)  # UTC日
    if d != prev_day:
        prev_day = d
        cur_open = BTCc[ti] if np.isfinite(BTCc[ti]) else np.nan
    btc_day_open[ti] = cur_open
BTCchg = (BTCc / btc_day_open - 1) * 100
# BtcVolRatio ≈ BTC 1h 振幅(12根高-低)/价 / ATR%
BTCat = AT[:, btc_i].astype(np.float64)
btc_vol_ratio = np.full(seg_rows, np.nan)
for ti in range(seg_rows):
    lo = max(0, ti-12)
    hmax = np.nanmax(Hs[lo:ti+1, btc_i]); lmin = np.nanmin(Ls[lo:ti+1, btc_i])
    if np.isfinite(hmax) and np.isfinite(BTCc[ti]) and BTCc[ti] > 0 and np.isfinite(BTCat[ti]) and BTCat[ti] > 0:
        btc_vol_ratio[ti] = (hmax-lmin)/BTCc[ti]*100 / (BTCat[ti]/BTCc[ti]*100)

print('BTC状态完成', flush=True)

COST, LEV, STAKE = 0.2132, 10, 0.1
HOLD, MAXPOS = 72, 5
LOSS_N, LOSS_BARS = 2, 288
trades = []
blk = dict(us=0, btcday=0, vol=0, cand=0, sig=0, thr=0, chase=0, cd=0, slots=0)

def simulate():
    equity = 1.0
    open_pos = []
    held = np.zeros(Ng, bool)
    cd_until = np.zeros(Ng, np.int64)   # bar index
    loss_streak = np.zeros(Ng, np.int32)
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
                px = (p['sl'] + (p['sl']-p['epx'])*0.5) if hit_sl else (p['tp'] if hit_tp else cl)
                ret = (px/p['epx'] - 1.0)*-100.0
                pnl = (ret - COST)
                trades.append(dict(sym=SYMS[p['j']].split('-')[0], ts=int(tl_seg[p['ti']]), ets=int(tl_seg[ti]),
                                   epx=p['epx'], xpx=px, ret=pnl, why='SL' if hit_sl else ('TP' if hit_tp else 'TO')))
                if pnl < 0:
                    loss_streak[p['j']] += 1
                    if loss_streak[p['j']] >= LOSS_N:
                        cd_until[p['j']] = ti + LOSS_BARS
                else:
                    loss_streak[p['j']] = 0
                held[p['j']] = False
                continue
            still.append(p)
        open_pos = still
        if len(open_pos) >= MAXPOS:
            continue
        # ===== 实盘门链 (GATE_* 环境变量=0 关闭该门, 用于消融) =====
        import os as _os
        _ts = tl_seg[ti]
        if _ts >= _US_ON and _os.environ.get('GATE_US', '1') == '1' and min_seg[ti] >= 21*60+20 and min_seg[ti] < 23*60:
            blk['us'] += 1; continue  # us_open_block
        if _os.environ.get('GATE_BTCDAY', '1') == '1' and np.isfinite(BTCchg[ti]) and BTCchg[ti] >= 2.0:
            blk['btcday'] += 1; continue  # btc_up_pause_short
        if _os.environ.get('GATE_VOL', '0') == '1' and np.isfinite(btc_vol_ratio[ti]) and btc_vol_ratio[ti] > 2.5:
            blk['vol'] += 1; continue
        row = P[ti]
        pool24 = np.nanmedian((C[ti] / C[max(0, ti-288)] - 1) * 100) if ti >= 288 else 0.0
        cand = np.where(np.isfinite(row) & ~held)[0]
        if len(cand):
            _rot = ti % max(len(cand), 1)  # 转盘起点(引擎 cursor 轮转语义)
            cand = np.roll(cand, -_rot)
        if len(cand):
            thr_base = 0.35 if pool24 < -1.0 else 0.30
            n_sig = int((row[cand] < thr_base).sum())
            blk['cand'] += len(cand); blk['sig'] += n_sig
        for j in cand:
            if len(open_pos) >= MAXPOS:
                break
            if cd_until[j] > ti:
                blk['cd'] += 1; continue  # loss_cooldown
            p = float(row[j])
            # pickThr: 双涨(BTC30d>0 且 本币30d>0) → thr_up=0.30; 否则 effThr
            up_both = (np.isfinite(BTCr30[ti]) and BTCr30[ti] > 0 and np.isfinite(R30[ti, j]) and R30[ti, j] > 0)
            if up_both:
                thr = 0.30
            else:
                thr = 0.35 if pool24 < -1.0 else 0.30
            if not (p <= thr):
                blk['thr'] += 1; continue
            mom6 = MOM6[ti, j]
            if _ts >= _CHASE_ON and np.isfinite(mom6) and mom6 > 20:
                blk['chase'] += 1; continue  # chase_short(10-04后6h>20%)
            px = C[ti, j]; atr = AT[ti, j]
            if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0 or atr/px*100 < 0.05:
                continue
            if len(open_pos) >= MAXPOS:
                blk['slots'] += 1; break
            sl_d = max(min(8.0*atr, px*0.08), px*0.02)
            _tp_mult = 24.0 if _ts >= _TP24_ON else 12.0
            tp_d = max(_tp_mult*atr, px*0.04)
            open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-tp_d, ti=ti, bars=0))
            held[j] = True

simulate()
print(f'模拟单 {len(trades)} 笔')
print('漏斗: 候选%d 信号%d | 拦截: thr=%d chase=%d cd=%d us=%d btcday=%d vol=%d slots=%d' % (blk['cand'], blk['sig'], blk['thr'], blk['chase'], blk['cd'], blk['us'], blk['btcday'], blk['vol'], blk['slots']), flush=True)
json.dump(trades, open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/sim_trades.json', 'w'), default=float)
# 配对验证
real = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/real_trades.json'))
def pair(sim_t, real_t, tol=30*60000):
    used = set(); pairs = 0
    for s in sim_t:
        best = None
        for i, r in enumerate(real_t):
            if i in used or r['sym'] != s['sym']:
                continue
            if abs(r['ts'] - s['ts']) <= tol:
                d = abs(r['ts'] - s['ts'])
                if best is None or d < best[0]:
                    best = (d, i)
        if best:
            used.add(best[1]); pairs += 1
    return pairs, len(used)
pairs, nused = pair(trades, real)
print(f'配对: {pairs} / 模拟{len(trades)} / 实盘{len(real)} = 重合率 {pairs/max(len(trades),1)*100:.0f}% (模拟侧) {pairs/max(len(real),1)*100:.0f}% (实盘侧)')
if real:
    rsum = sum(r['ret'] for r in real)
    ssum = sum(t['ret'] for t in trades)
    print(f'PnL%合计: 模拟 {ssum:+.1f}% 实盘 {rsum:+.1f}%')
