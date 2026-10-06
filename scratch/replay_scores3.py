# -*- coding: utf-8 -*-
"""对账实验v3: 单进程无多进程坑。只算09-23起的段(带2000行预热), 每币~0.3s"""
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

CUT = int(np.datetime64('2026-09-23T00:00').astype('datetime64[ms]').astype(np.int64))
i0 = int(np.searchsorted(TL, CUT))
WARM = 2000
s0 = max(0, i0 - WARM)
seg_rows = Tg - i0
print(f'网格{Tg}行 段起点{i0} 切片{s0}: 需算{seg_rows}行/币(预热{WARM})')

# mom mmap(零物化), 只切需要的行
mtf_feat._mom = (np.load(NPZ + 'mom4_1004.npy', mmap_mode='r')[s0:, :],
                 np.load(NPZ + 'mom24_1004.npy', mmap_mode='r')[s0:, :],
                 np.load(NPZ + 'mom72_1004.npy', mmap_mode='r')[s0:, :])

pack = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json', encoding='utf-8'))
models = pack['models']

t0 = time.time()
Pseg = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
matched = 0
for j, sym in enumerate(SYMS):
    key = sym if sym.endswith('-USDT-SWAP') else sym + '-USDT-SWAP'
    m = models.get(key)
    if m is None:
        continue
    matched += 1
    c = np.asarray(zl['CL'][s0:, j], dtype=np.float64)
    h = np.asarray(zl['H'][s0:, j], dtype=np.float64)
    l = np.asarray(zl['L'][s0:, j], dtype=np.float64)
    if not np.isfinite(c).any():
        continue
    f = mtf_feat.features_col(c, h, l, j).astype(np.float64)
    w = np.array(m['w'], dtype=np.float64)
    b = float(m['b'])
    z = f[WARM:] @ w + b
    Pseg[:, j] = (1.0 / (1.0 + np.exp(-z))).astype(np.float32)
    if (j + 1) % 100 == 0:
        print(f'{j+1}/{Ng} {time.time()-t0:.0f}s', flush=True)

np.save(OUT + 'pack_p_0923_end.npy', Pseg)
np.save(OUT + 'tl_0923_end.npy', TL[i0:])
np.save(OUT + 'syms.npy', np.array(SYMS))
print(f'DONE 命中{matched}/{Ng}币 有限{np.isfinite(Pseg).sum()} {time.time()-t0:.0f}s')
