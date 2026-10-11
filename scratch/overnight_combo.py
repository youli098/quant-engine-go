# -*- coding: utf-8 -*-
"""凌晨(23-03)单解剖: 赢家vs输家差在哪 — 校准口径(Wilder ATR+双地板+穿仓1.5x+21.32bp)
   每笔记录: 币类(美股代币?) / mom6% / 分数p / ATR% / 出场方式 / pnl%
   两时代切片, 找两时代都成立的判别式 → 凌晨盈利配方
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
STOCKS = set("""AAOI AAPL ADBE AEHR ALAB AMAT AMD AMZN APLD APP ASML ASTS AVGO AXTI BILL BMNR
BX CGNX CIEN COHR COIN COST CRCL CRDO CRM CRWD CSCO CVX DELL DKNG F FLNC GEV GLW GME GOOGL
HIMS HPE HYUNDAI IBM INTC IREN ISRG JNJ KIOXIA KLAC LLY LRCX LUNR MEGA META MRVL MSFT MSTR MU
NBIS NFLX NOK NOW NVDA ON ORCL OSCR PLTR POET QCOM RDDT RDW RE RIVN RKLB ROK SAMSUNG SHLD SIMO
SKHY SKHYNIX SMCI SNDK SNOW SOFTBANK SONY TSEM TSLA TSM TTMI TTWO TWLO UB UNH USAR VRT WDC WEN
ZM ANTHROPIC OPENAI MINIMAX ZHIPU KR200 EWJ EWT EWY EWZ IWM QQQ SPY XBI XLE SMH SLX TMF TQQQ
SOXL SOXS SQQQ UVXY USO URNM XAU XAG XPT XPD XCU BSB FWDI""".split())
is_stock = np.array([s.split('-')[0] in STOCKS for s in SYMS])
tz = timezone(timedelta(hours=8))
HOUR = np.array([datetime.fromtimestamp(int(t)/1000, tz).hour for t in TL], dtype=np.int8)

trades_all = []

def run_period(cut_s, end_s, era):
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
    equity = 1.0
    open_pos = []; held = np.zeros(Ng, bool)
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
                trades_all.append(dict(era=era, hour=int(p['hour']), stock=bool(p['stock']),
                                       mom6=p['mom6'], score=p['score'], atrpct=p['atrpct'],
                                       why='SL' if hit_sl else ('TP' if hit_tp else 'TO'), ret=ret - COST))
                held[j] = False
                continue
            still.append(p)
        open_pos = still
        if len(open_pos) >= MAXPOS:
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
            open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-tp_d, ti=ti, bars=0,
                                 hour=int(hour_seg[ti]), stock=bool(is_stock[j]),
                                 mom6=float(mom6) if np.isfinite(mom6) else 0.0,
                                 score=float(row[j]), atrpct=float(atr/px*100)))
            held[j] = True

run_period('2026-09-23T00:00', '2026-10-05T00:00', '近段')
run_period('2026-02-01T00:00', '2026-09-23T00:00', '长')

night = [t for t in trades_all if t['hour'] >= 23 or t['hour'] < 3]
print(f'凌晨23-03单: 近段 {sum(1 for t in night if t["era"]=="近段")} 笔, 长 {sum(1 for t in night if t["era"]=="长")} 笔')

def profile(sub, tag):
    if not sub:
        print(f'{tag}: 0笔'); return
    w = [t for t in sub if t['ret'] > 0]; l = [t for t in sub if t['ret'] <= 0]
    np_ = np.array([t['ret'] for t in sub])
    print(f'{tag}: {len(sub)}笔 均{np_.mean():+.2f}% 胜率{(np_>0).mean():.0%} 总{np_.sum():+.1f}%')
    for key, desc in (('stock', '美股代币'), ('why', '出场')):
        for val in sorted(set(str(t[key]) for t in sub)):
            g = [t for t in sub if str(t[key]) == val]
            gg = np.array([t['ret'] for t in g])
            print(f'    {desc}={val}: {len(g)}笔 均{gg.mean():+.2f}% 胜率{(gg>0).mean():.0%} 总{gg.sum():+.1f}%')

for era in ('近段', '长'):
    sub = [t for t in trades_all if t['era'] == era]
    print(f'
== {era} 全天规则组合 ==')
    for cond, tag in (
        (lambda t: True, '全放行(基线)'),
        (lambda t: t['mom6'] <= 0, '只动量<=0'),
        (lambda t: (not t['stock']) and t['mom6'] <= 0, '加密+动量<=0'),
        (lambda t: (not t['stock']), '只加密'),
        (lambda t: t['mom6'] <= 0 and not (t['hour'] >= 21 and t['hour'] < 23), '动量<=0(全日)'),
    ):
        g = [t for t in sub if cond(t)]
        if g:
            gg = np.array([t['ret'] for t in g])
            print(f'  [{tag}]: {len(g)}笔 均{gg.mean():+.2f}% 胜率{(gg>0).mean():.0%} 总{gg.sum():+.1f}%')
    # 分时段看 加密+动量<=0 在哪个时段最赚
    print(f'  -- 加密+动量<=0 分小时 --')
    for h0, h1, tag in ((6, 12, '06-12'), (12, 18, '12-18'), (18, 23, '18-23'), (23, 3, '23-03'), (3, 6, '03-06')):
        g = [t for t in sub if (not t['stock']) and t['mom6'] <= 0 and (h0 <= t['hour'] < h1 if h0 < h1 else (t['hour'] >= h0 or t['hour'] < h1))]
        if g:
            gg = np.array([t['ret'] for t in g])
            print(f'    [{tag}]: {len(g)}笔 均{gg.mean():+.2f}% 胜率{(gg>0).mean():.0%} 总{gg.sum():+.1f}%')
    sub = [t for t in night if t['era'] == era]
    profile(sub, f'\n== {era} 凌晨单全貌 ==')
    # 判别式切片
    for cond, tag in (
        (lambda t: t['stock'] and t['mom6'] <= 0, '美股代币&动量<=0'),
        (lambda t: t['stock'] and t['mom6'] > 0, '美股代币&动量>0'),
        (lambda t: (not t['stock']) and t['mom6'] <= 0, '加密&动量<=0'),
        (lambda t: (not t['stock']) and t['mom6'] > 0, '加密&动量>0'),
        (lambda t: t['score'] <= 0.20, '强分p<=0.20'),
        (lambda t: t['score'] > 0.20, '弱分0.20-0.30'),
        (lambda t: t['atrpct'] < 0.30, '低波动ATR<0.30%'),
        (lambda t: t['atrpct'] >= 0.30, '高波动ATR>=0.30%'),
        (lambda t: t['hour'] in (23, 0), '23-01点'),
        (lambda t: t['hour'] in (1, 2), '01-03点'),
    ):
        g = [t for t in sub if cond(t)]
        if g:
            gg = np.array([t['ret'] for t in g])
            print(f'  [{tag}]: {len(g)}笔 均{gg.mean():+.2f}% 胜率{(gg>0).mean():.0%} 总{gg.sum():+.1f}%')
