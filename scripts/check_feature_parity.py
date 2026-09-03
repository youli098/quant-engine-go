# -*- coding: utf-8 -*-
"""
Phase 9: 特征 parity 校验 (Python feat41 41维 vs Go ExtractMLFeatures 41维)
1. 从缓存取真实币的 300 根5m K线 + 其全部 1H/4H K线, 写出 scripts/.featparity_input.json
2. (外部) go run ./cmd/featparity -> scripts/.featparity_go.json (41 floats, 生产代码)
3. 本脚本用 ml_train_v6.feat41 算同样 41 维, 对比两者末行差异

[2026-09-03 T25a] 升级到 41 维: 新增 6 维多周期上下文(1H dev/rsi/atr/trend + 4H dev/rsi),
对齐方式与 Go signal/ml_feature.go 严格一致(前向填充, 无未来泄漏)。
"""
import json, os, numpy as np
import importlib.util

HERE = os.path.dirname(os.path.abspath(__file__))
# 复用训练脚本的 feat41 (与 Go 41维定义同源, 保证权威值一致)
spec = importlib.util.spec_from_file_location('mt', os.path.join(HERE, 'ml_train_v6.py'))
mt = importlib.util.module_from_spec(spec); spec.loader.exec_module(mt)

CACHE_5M = os.path.join(HERE, '.cache_5m_60d.json')
CACHE_1H = os.path.join(HERE, '.cache_1H_60d.json')
CACHE_4H = os.path.join(HERE, '.cache_4H_60d.json')
IN_JSON = os.path.join(HERE, '.featparity_input.json')
GO_JSON = os.path.join(HERE, '.featparity_go.json')


def to_rows(c, n=None):
    """dict {'ts','o','h','l','c','v'} -> list of {ts,open,high,low,close,volume}"""
    ts = c['ts'] if n is None else c['ts'][:n]
    out = []
    for i in range(len(ts)):
        out.append({
            'ts': int(c['ts'][i]), 'open': float(c['o'][i]), 'high': float(c['h'][i]),
            'low': float(c['l'][i]), 'close': float(c['c'][i]), 'volume': float(c['v'][i]),
        })
    return out


def main():
    d5 = json.load(open(CACHE_5M, encoding='utf-8'))['candles']
    d1 = json.load(open(CACHE_1H, encoding='utf-8'))['candles'] if os.path.exists(CACHE_1H) else {}
    d4 = json.load(open(CACHE_4H, encoding='utf-8'))['candles'] if os.path.exists(CACHE_4H) else {}
    sym = 'BTC-USDT-SWAP'
    if sym not in d5:
        print('ERROR: BTC-USDT-SWAP 不在缓存'); return
    c = d5[sym]
    n = 300
    # [2026-09-03] 用末300根(预热场景): 1H/4H 已warm, 对齐bar在序列尾部, 多周期维度有效(非早期0填充).
    # 对齐生产: 引擎每轮用最新5m bar 预测, 1H/4H 缓存为长序列. 首300根会触发早期零填充假阴性.
    bars5m = {k: c[k][-n:] for k in ('ts', 'o', 'h', 'l', 'c', 'v')}
    c1h = d1.get(sym)
    c4h = d4.get(sym)
    # 写出 5m(300) + 全部1H/4H(供对齐), 数组形式
    payload = {
        'c5m': to_rows(bars5m, n),
        'c1h': to_rows(c1h) if c1h else [],
        'c4h': to_rows(c4h) if c4h else [],
    }
    json.dump(payload, open(IN_JSON, 'w'))
    print(f'wrote {IN_JSON}: 5m={n}bars 1H={len(payload["c1h"])}bars 4H={len(payload["c4h"])}bars of {sym}')

    # Python 权威 (41维)
    fpy = mt.feat41(bars5m, c1h, c4h)
    if fpy is None:
        print('ERROR: feat41 returned None'); return
    print(f'Python feat41 dim: {fpy.shape}')

    # Go 侧 (生产代码)
    if not os.path.exists(GO_JSON):
        print('ERROR: Go output missing, run: go run ./cmd/featparity'); return
    fgo = np.array(json.load(open(GO_JSON)), float)
    if fgo.ndim == 0:
        print('ERROR: Go returned nil (n<80?)'); return
    print(f'Go feat dim: {fgo.shape}')

    # Go ExtractMLFeatures 返回最后一根特征 (仅对最新K线预测)
    ri = n - 1
    diff = np.abs(fpy[ri] - fgo)
    maxd = diff.max(); mean = diff.mean()
    ok = maxd < 1e-6
    print(f'last row (i={ri}): maxdiff={maxd:.3e} meandiff={mean:.3e} {"PASS" if ok else "FAIL"}')
    if not ok:
        worst = int(np.argmax(diff))
        print(f'   worst dim {worst}: py={fpy[ri,worst]:.6f} go={fgo[worst]:.6f}')
        # 标注 worst 维度属于 5m基底还是多周期
        tag = '多周期(35-40)' if worst >= 35 else '5m基底(0-34)'
        print(f'   -> dim {worst} 属于 {tag}')
    overall = maxd
    print(f'\nParity (Python feat41 vs Go ExtractMLFeatures last row, 41维): '
          f'maxdiff={overall:.3e} -> {"PARITY OK (<1e-6)" if overall < 1e-6 else "PARITY FAIL"}')


if __name__ == '__main__':
    main()
