# -*- coding: utf-8 -*-
"""Go/Python 特征 parity 校验驱动 (46维, 含动量维 f[41..45]).

用法 (从 scripts/ 目录):
  python gen_featparity.py <SYM>     # 生成 .featparity_input.json + .featparity_ref.json
  # 然后从仓库根目录跑 cmd/featparity (产出 scripts/.featparity_go.json)
  python gen_featparity.py --compare # 对比 Go 输出 vs Python 参考, 报告逐维最大误差

参考特征: Python ml_train_v6.feat41(MOM_DIMS=5) 的最后一行 (Go ExtractMLFeatures 只算最后一根bar)。
输入 K 线与参考特征来自同一份缓存, 保证两侧消费完全相同的数据。
"""
import os, sys, json, importlib.util
import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location('mlv6', os.path.join(HERE, 'ml_train_v6.py'))
mv = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mv)

TOL_ABS = 1e-6
TOL_REL = 1e-6


def load_caches():
    raw5m = json.load(open(mv.CACHE_5M, encoding='utf-8'))['candles']
    c1h = {s: mv.bars_to_cols(v) for s, v in json.load(open(mv.CACHE_1H, encoding='utf-8'))['candles'].items()}
    c4h = {s: mv.bars_to_cols(v) for s, v in json.load(open(mv.CACHE_4H, encoding='utf-8'))['candles'].items()}
    return raw5m, c1h, c4h


def to_candle_json_list(cols):
    """并行数组dict{ts,o,h,l,c,v} -> [{ts,open,high,low,close,volume}]"""
    n = len(cols['ts'])
    out = []
    for i in range(n):
        out.append({
            'ts': int(cols['ts'][i]),
            'open': float(cols['o'][i]),
            'high': float(cols['h'][i]),
            'low': float(cols['l'][i]),
            'close': float(cols['c'][i]),
            'volume': float(cols['v'][i]),
        })
    return out


def bars_to_candle_json_list(bars):
    return [{
        'ts': int(b['ts']), 'open': float(b['o']), 'high': float(b['h']),
        'low': float(b['l']), 'close': float(b['c']), 'volume': float(b['vol']),
    } for b in bars]


def gen(sym):
    raw5m, c1h, c4h = load_caches()
    if sym not in raw5m:
        print(f"SKIP {sym}: 不在5m缓存")
        return False
    seg = raw5m[sym]
    if len(seg['ts']) < 200:
        print(f"SKIP {sym}: 5m bars不足({len(seg['ts'])})")
        return False
    inp = {
        'c5m': to_candle_json_list(seg),
        'c1h': bars_to_candle_json_list(json.load(open(mv.CACHE_1H, encoding='utf-8'))['candles'].get(sym, [])),
        'c4h': bars_to_candle_json_list(json.load(open(mv.CACHE_4H, encoding='utf-8'))['candles'].get(sym, [])),
    }
    with open(os.path.join(HERE, '.featparity_input.json'), 'w', encoding='utf-8') as f:
        json.dump(inp, f)
    # Python 参考: MOM_DIMS=5 的46维, 取最后一行 (对应 Go 的 last bar)
    mv.MOM_DIMS = 5
    feat = mv.feat41({k: list(v) for k, v in seg.items()}, c1h.get(sym), c4h.get(sym))
    if feat is None:
        print(f"SKIP {sym}: feat41 返回 None")
        return False
    ref = [float(x) for x in feat[-1]]
    with open(os.path.join(HERE, '.featparity_ref.json'), 'w', encoding='utf-8') as f:
        json.dump(ref, f)
    return True


def compare():
    go = json.load(open(os.path.join(HERE, '.featparity_go.json'), encoding='utf-8'))
    ref = json.load(open(os.path.join(HERE, '.featparity_ref.json'), encoding='utf-8'))
    if go is None:
        print("FAIL: Go 返回 null (ExtractMLFeatures 为 nil)")
        return 1
    if len(go) != len(ref):
        print(f"FAIL: 维度不一致 go={len(go)} ref={len(ref)}")
        return 1
    names = (['f%d' % i for i in range(35)]
             + ['f35_h1_dev_ema20', 'f36_h1_rsi14', 'f37_h1_atr_pct', 'f38_h1_trend',
                'f39_h4_dev_ema20', 'f40_h4_rsi14',
                'f41_h1_mom3', 'f42_h1_ema20_slope', 'f43_h1_rsi_delta',
                'f44_h4_mom1', 'f45_h4_ema20_slope'])
    worst, worst_i, bad = 0.0, -1, []
    for i, (g, r) in enumerate(zip(go, ref)):
        d = abs(g - r)
        rel = d / max(abs(r), 1e-12)
        if d > worst:
            worst, worst_i = d, i
        if d > TOL_ABS and rel > TOL_REL:
            bad.append((i, names[i] if i < len(names) else f'f{i}', g, r, d))
    nm = names[worst_i] if worst_i < len(names) else f'f{worst_i}'
    print(f"  max_abs_diff={worst:.3e} @ {nm}")
    if bad:
        for i, n, g, r, d in bad[:12]:
            print(f"    DIM {n}: go={g:.10g} ref={r:.10g} diff={d:.3e}")
        print("  FAIL")
        return 1
    print("  PASS")
    return 0


if __name__ == '__main__':
    if len(sys.argv) > 1 and sys.argv[1] == '--compare':
        sys.exit(compare())
    elif len(sys.argv) > 1:
        ok = gen(sys.argv[1])
        sys.exit(0 if ok else 2)
    else:
        print(__doc__)
        sys.exit(1)
