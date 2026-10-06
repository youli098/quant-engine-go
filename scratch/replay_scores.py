# -*- coding: utf-8 -*-
"""对账实验: 把 mtf7b 包(实盘同款权重)在 2026-09-23→10-06 上重新打分,
   机器重放这段"实盘亏损期", 与真实账户逐日对账。
   只读生产文件, 全部落 scratch/。"""
import os, sys, json, time
import numpy as np

sys.path.insert(0, r'C:\Users\A\Desktop\text\short-opt-lab\scripts')
import mtf_feat

OUT = 'C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/replay_0923/'
os.makedirs(OUT, exist_ok=True)
HB = 96

# 1) 加载 mtf7b 包权重(实盘同款)
pack = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json', encoding='utf-8'))
models = pack['models']
syms = [s.replace('-USDT-SWAP', '') for s in models.keys()]
print(f'包内 {len(syms)} 币')

# 2) 对每币: 读 D:/okx 5m, 算7特征, sigmoid(w·x+b)=p_up, 取 09-23→10-06
t0 = time.time()
CUT0 = int(datetime(2026, 9, 23, tzinfo=timezone.utc).timestamp() * 1000)
CUT1 = int(datetime(2026, 10, 7, tzinfo=timezone.utc).timestamp() * 1000)

from datetime import datetime, timezone

# 5m grid时间轴(与旧网格同构): 直接用每币自己的K线时间
result = {}
for i, sym in enumerate(syms):
    try:
        rows = sorted(json.load(open(f'D:/okx/5m/{sym}_5m.json'))['rows'], key=lambda r: int(r[0]))
    except Exception:
        continue
    ts = np.array([int(r[0]) for r in rows], np.int64)
    o = np.array([float(r[1]) for r in rows]); h = np.array([float(r[2]) for r in rows])
    l = np.array([float(r[3]) for r in rows]); c = np.array([float(r[4]) for r in rows])
    # mom列需要全池 → 用币自身动量近似? 不行, 特征mom4/24/72是横截面去beta
    # → 本脚本只做p值方向核对的近似版: 用绝对动量(留待与引擎日志对照时注明口径差)
    f = mtf_feat.features_col(c, h, l, None)
    w = np.array(models[f'{sym}-USDT-SWAP']['w'], dtype=np.float64)
    b = float(models[f'{sym}-USDT-SWAP']['b'])
    if f.shape[1] != len(w):
        continue
    z = f @ w + b
    p = 1.0 / (1.0 + np.exp(-z))
    m = (ts >= CUT0) & (ts < CUT1)
    result[sym] = {'ts': ts[m].tolist(), 'p': p[m].astype(np.float32).tolist()}
    if (i+1) % 100 == 0:
        print(f'{i+1}/{len(syms)} {time.time()-t0:.0f}s', flush=True)

json.dump(result, open(OUT + 'pack_scores_0923_1006.json', 'w'))
print(f'done {len(result)}币 {time.time()-t0:.0f}s → {OUT}pack_scores_0923_1006.json')
