# -*- coding: utf-8 -*-
"""
Phase 9: 特征 parity 校验 (Python feat_align 35维 vs Go ExtractMLFeatures 35维)
1. 从缓存取真实币的 300 根5m K线, 写出 scripts/.featparity_input.json (lowercase keys)
2. (外部) go run ./cmd/featparity -> scripts/.featparity_go.json (35 floats, 生产代码)
3. 本脚本用 feat_align 算同样 35 维, 对比两者差异
"""
import json, os, numpy as np
import importlib.util

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location('fa', os.path.join(HERE, 'feat_align.py'))
fa = importlib.util.module_from_spec(spec); spec.loader.exec_module(fa)

CACHE = os.path.join(HERE, '.cache_5m_60d.json')
IN_JSON = os.path.join(HERE, '.featparity_input.json')
GO_JSON = os.path.join(HERE, '.featparity_go.json')


def main():
    d = json.load(open(CACHE, encoding='utf-8'))['candles']
    # 选一个有量能变化的真实币
    sym = 'BTC-USDT-SWAP'
    c = d[sym]
    n = 300
    ts = np.array(c['ts'][:n], int); o = np.array(c['o'][:n], float); h = np.array(c['h'][:n], float)
    l = np.array(c['l'][:n], float); cl = np.array(c['c'][:n], float); v = np.array(c['v'][:n], float)
    # 写出 lowercase keys, 数组形式
    rows = [{'ts': int(ts[i]), 'open': float(o[i]), 'high': float(h[i]),
             'low': float(l[i]), 'close': float(cl[i]), 'volume': float(v[i])} for i in range(n)]
    json.dump(rows, open(IN_JSON, 'w'))
    print(f'wrote {IN_JSON}: {n} bars of {sym}')

    # Python 侧
    fpy = fa.extract_ml_features_aligned(ts, o, h, l, cl, v)
    if fpy is None:
        print('ERROR: feat_align returned None'); return
    fpy = fpy[:n, :35]

    # Go 侧
    if not os.path.exists(GO_JSON):
        print('ERROR: Go output missing, run: go run ./cmd/featparity'); return
    fgo = np.array(json.load(open(GO_JSON)), float)
    if fgo.ndim == 0:
        print('ERROR: Go returned nil (n<80?)'); return
    print(f'Go feat dim: {fgo.shape}, Python feat dim: {fpy.shape}')

    # Go ExtractMLFeatures 返回最后一根特征 (与引擎实盘一致: 仅对最新K线预测)
    ri = n - 1
    diff = np.abs(fpy[ri] - fgo)
    maxd = diff.max(); mean = diff.mean()
    ok = maxd < 1e-6
    print(f'last row (i={ri}): maxdiff={maxd:.3e} meandiff={mean:.3e} {"PASS" if ok else "FAIL"}')
    if not ok:
        worst = int(np.argmax(diff))
        print(f'   worst dim {worst}: py={fpy[ri,worst]:.6f} go={fgo[worst]:.6f}')
    overall = maxd
    print(f'\nParity (Python feat_align[:35] vs Go ExtractMLFeatures last row): maxdiff={overall:.3e} -> {"PARITY OK (<1e-6)" if overall < 1e-6 else "PARITY FAIL"}')


if __name__ == '__main__':
    main()
