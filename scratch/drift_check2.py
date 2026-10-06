# -*- coding: utf-8 -*-
"""漂移检验(30秒版): 只算实盘交易过的币, 包打分 vs 引擎日志实盘p, 逐笔对"""
import os, sys, re, time
import numpy as np
from datetime import datetime, timezone, timedelta

os.environ.setdefault('OMP_NUM_THREADS', '1')
sys.path.insert(0, r'C:\Users\A\Desktop\text\short-opt-lab\scripts')
import mtf_feat

NPZ = 'E:/quant-cache/exp077_pool_npz/'
zmeta = np.load(NPZ + 'sig_3y_h96_1004.npz', mmap_mode='r')
TL = np.asarray(zmeta['timeline']).astype(np.int64)
SYMS = [str(s) for s in np.asarray(zmeta['syms'])]
Tg, Ng = len(TL), len(SYMS)
CUT = int(np.datetime64('2026-09-23T00:00').astype('datetime64[ms]').astype(np.int64))
i0 = int(np.searchsorted(TL, CUT))
s0 = max(0, i0 - 2000)
WARM = 2000
mtf_feat._mom = (np.load(NPZ + 'mom4_1004.npy', mmap_mode='r')[s0:, :],
                 np.load(NPZ + 'mom24_1004.npy', mmap_mode='r')[s0:, :],
                 np.load(NPZ + 'mom72_1004.npy', mmap_mode='r')[s0:, :])
CLm = np.load(NPZ + 'CL_1004.npy', mmap_mode='r')
Hm = np.load(NPZ + 'H_1004.npy', mmap_mode='r')
Lm = np.load(NPZ + 'L_1004.npy', mmap_mode='r')
import json
pack = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json', encoding='utf-8'))
models = pack['models']

# 引擎日志里的实盘信号(币+p值)
log = open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/engine.log', encoding='utf-8', errors='ignore').read()
pat = re.compile(r'2026/(09/\d\d|10/\d\d) (\d\d):(\d\d):\d\d.*?\[信号\] (\S+)-USDT-SWAP s(?:ell|hort) score=[\d.]+.*?LR p=([\d.]+)')
tz = timezone(timedelta(hours=8))
trades = []
for mm in pat.finditer(log):
    date, hh, mi, sym, p = mm.groups()
    mo, dd = date.split('/')
    t = datetime(2026, int(mo), int(dd), int(hh), int(mi), tzinfo=tz)
    trades.append((int(t.timestamp()*1000), sym, float(p)))
trades = [t for t in trades if t[0] >= CUT]
need = sorted({t[1] for t in trades})
print(f'日志实盘信号 {len(trades)} 笔, 涉及 {len(need)} 币')

sidx = {s.split('-')[0]: j for j, s in enumerate(SYMS)}
t0 = time.time()
Ps = {}
for sym in need:
    j = sidx.get(sym)
    m = models.get(sym + '-USDT-SWAP')
    if j is None or m is None:
        continue
    c = np.asarray(CLm[s0:, j], dtype=np.float64)
    h = np.asarray(Hm[s0:, j], dtype=np.float64)
    l = np.asarray(Lm[s0:, j], dtype=np.float64)
    if not np.isfinite(c).any():
        continue
    f = mtf_feat.features_col(c, h, l, j).astype(np.float64)
    w = np.array(m['w'], dtype=np.float64); b = float(m['b'])
    z = f[WARM:] @ w + b
    Ps[sym] = (TL[i0:], 1.0/(1.0+np.exp(-z)))

print(f'{"时刻(北京)":14s} {"币":9s} {"实盘p":>7s} {"包打分":>7s} {"Δ":>7s}')
agree = tot = 0
big = []
for ts, sym, p in trades:
    if sym not in Ps:
        continue
    tl, pv = Ps[sym]
    ti = int(np.searchsorted(tl, ts)) - 1
    if ti < 0:
        continue
    sp = float(pv[ti]); tot += 1
    d = sp - p
    ok = abs(d) < 0.10
    agree += ok
    tstr = datetime.fromtimestamp(ts/1000, tz).strftime('%m-%d %H:%M')
    if not ok:
        big.append((tstr, sym, p, sp, d))
print(f'-- 共{tot}笔可对 --')
for tstr, sym, p, sp, d in big[-20:]:
    print(f'{tstr:14s} {sym:9s} {p:>7.4f} {sp:>7.4f} {d:>+7.4f} ✗')
print(f'\n一致率(|Δp|<0.10): {agree}/{tot} = {agree/max(tot,1):.0%}  用时{time.time()-t0:.0f}s')
