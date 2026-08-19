# -*- coding: utf-8 -*-
"""把 fetch_ohlcv.py 的输出 (.cache_5m_v.json 结构 {candles:{sym:{...}}})
转成回测脚本读取的格式 (.cache_5m_sl_scan.json 平铺 {sym:{ts,o,h,l,c}})
用法: python convert_cache.py
"""
import json, os

HERE = os.path.dirname(os.path.abspath(__file__))
SRC = os.path.join(HERE, '.cache_5m_v.json')
DST = os.path.join(HERE, '.cache_5m_sl_scan.json')

with open(SRC, encoding='utf-8') as f:
    d = json.load(f)

coins = d.get('candles', d)
# 转平铺
out = {}
for sym, v in coins.items():
    out[sym] = {k: v[k] for k in ('ts', 'o', 'h', 'l', 'c') if k in v}

with open(DST, 'w', encoding='utf-8') as f:
    json.dump(out, f)

# 统计
lens = [len(v['c']) for v in out.values()]
if lens:
    mn, mx, avg = min(lens), max(lens), sum(lens)/len(lens)
    print(f"转换完成: {len(out)}币")
    print(f"K线数: min={mn} max={mx} avg={avg:.0f}")
    print(f"天数范围: {mn*5/60/24:.1f} ~ {mx*5/60/24:.1f}天")
