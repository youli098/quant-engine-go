# -*- coding: utf-8 -*-
"""对账实验v2: 网格列精确口径(与引擎特征同源, mom横截面从mtf_orth取)
   mtf7b包权重 × 网格特征 → 09-23→10-04 逐bar p值
   然后与引擎日志实盘p值对照 = 漂移检验"""
import os, sys, json, time
import numpy as np

os.environ.setdefault('OMP_NUM_THREADS', '1')
sys.path.insert(0, r'C:\Users\A\Desktop\text\short-opt-lab\scripts')
import mtf_feat

OUT = 'C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/replay_0923/'
os.makedirs(OUT, exist_ok=True)
NPZ = 'E:/quant-cache/exp077_pool_npz/'

zl = np.load(NPZ + 'sig_3y_h96_1004.npz', mmap_mode='r')
TL = np.asarray(zl['timeline']).astype(np.int64)
SYMS = [str(s) for s in np.asarray(zl['syms'])]
Tg, Ng = len(TL), len(SYMS)
# mmap加载: worker零物化(防6×508MB炸内存)
mtf_feat._mom = (np.load(NPZ + 'mom4_1004.npy', mmap_mode='r'),
                 np.load(NPZ + 'mom24_1004.npy', mmap_mode='r'),
                 np.load(NPZ + 'mom72_1004.npy', mmap_mode='r'))

pack = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json', encoding='utf-8'))
models = pack['models']

CUT = int(np.datetime64('2026-09-23T00:00').astype('datetime64[ms]').astype(np.int64))
i0 = int(np.searchsorted(TL, CUT))
print(f'网格 {Tg}行 × {Ng}币, 从第{i0}行({np.datetime64(TL[i0].astype("datetime64[ms]"))})起打分')

from multiprocessing import Pool
I0 = i0
def score_one(args):
    j, sym = args
    key = sym if sym.endswith('-USDT-SWAP') else sym + '-USDT-SWAP'
    m = models.get(key)
    if m is None:
        return j, None
    c = np.asarray(zl['CL'][:, j], dtype=np.float64)
    h = np.asarray(zl['H'][:, j], dtype=np.float64)
    l = np.asarray(zl['L'][:, j], dtype=np.float64)
    if not np.isfinite(c).any():
        return j, None
    f = mtf_feat.features_col(c, h, l, j).astype(np.float64)
    w = np.array(m['w'], dtype=np.float64)
    b = float(m['b'])
    z = f[I0:] @ w + b
    return j, (1.0 / (1.0 + np.exp(-z))).astype(np.float32)

t0 = time.time()
Pseg = np.full((Tg - i0, Ng), np.nan, dtype=np.float32)
matched = 0
with Pool(8) as pool:
    for k, (j, p) in enumerate(pool.imap_unordered(score_one, [(j, s) for j, s in enumerate(SYMS)], chunksize=2)):
        if p is not None:
            Pseg[:, j] = p
            matched += 1
        if (k + 1) % 100 == 0:
            print(f'{k+1}/{Ng} {time.time()-t0:.0f}s', flush=True)

np.save(OUT + 'pack_p_0923_end.npy', Pseg)
np.save(OUT + 'tl_0923_end.npy', TL[i0:])
np.save(OUT + 'syms.npy', np.array(SYMS))
print(f'done 命中{matched}/{Ng}币 有限点{np.isfinite(Pseg).sum()} {time.time()-t0:.0f}s')
