# -*- coding: utf-8 -*-
"""Build .npy mmap cache for backtest from exp077_pool_npz (one-time).

数据源:
  - sig_mtf7b.npz      : 仅提供价格/ATR/OK 底座 (H/L/CL/ATR/OK/timeline/syms)。
                         其 PV 是旧信号流, 禁止用作验证口径 (只作对照)。
  - sig_lrshort_full.npz: 实盘口径信号流, PV_lrshort 由它对齐而来, 是被验证对象。

路径 (可用环境变量覆盖, 默认在 repo 内自洽):
  EXP077_NPZ_DIR  npz 目录, 默认 E:/quant-cache/exp077_pool_npz
  BT_CACHE        输出 mmap 缓存目录, 默认 <本脚本目录>/btcache

用法: python scripts/backtest/bt_build_cache.py
"""
import numpy as np, os, time

_HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.environ.get('BT_CACHE', os.path.join(_HERE, 'btcache'))
NPZ_DIR = os.environ.get('EXP077_NPZ_DIR', r'E:\quant-cache\exp077_pool_npz')
os.makedirs(OUT, exist_ok=True)

t0 = time.time()
k = np.load(os.path.join(NPZ_DIR, 'sig_mtf7b.npz'))
tl = k['timeline']
syms = k['syms']
np.save(os.path.join(OUT, 'timeline.npy'), tl)
np.save(os.path.join(OUT, 'syms.npy'), syms)
for name in ['H', 'L', 'CL', 'ATR', 'PV', 'OK']:
    arr = k[name]
    np.save(os.path.join(OUT, name + '.npy'), arr)
    print(name, arr.shape, arr.dtype, 'saved')

# align lrshort PV onto mtf7b timeline
p = np.load(os.path.join(NPZ_DIR, 'sig_lrshort_full.npz'))
tla, pva = p['timeline'], p['PV']
idx = np.searchsorted(tla, tl)
idxc = np.clip(idx, 0, len(tla) - 1)
exact = (tla[idxc] == tl)
print('lrshort->mtf7b timeline exact match: %.4f' % exact.mean())
PV_lr = np.where(exact[:, None], pva[idxc, :], np.nan).astype(np.float32)
np.save(os.path.join(OUT, 'PV_lrshort.npy'), PV_lr)
print('PV_lrshort aligned', PV_lr.shape, 'nanfrac=%.3f' % np.isnan(PV_lr).mean())

# sanity on ATR units
CLm = k['CL']
r = np.nanmedian(k['ATR'] / CLm)
print('median ATR/CL =', r, '=> ATR units:', 'price' if r < 0.05 else 'percent')
print('done %.1fs' % (time.time() - t0))
