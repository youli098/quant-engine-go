#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把 [[ts,o,h,l,c]] 格式转成 Go feat_export 期望的 {candles:{sym:{ts:[],o:[],h:[],l:[],c:[]}}} 格式。
用法: conv_1m_to_go.py <src.json> <dst.json>
"""
import json, os, sys
HERE=os.path.dirname(os.path.abspath(__file__))
src=sys.argv[1] if len(sys.argv)>1 else os.path.join(HERE,'.cache_1m_7d_full.json')
dst=sys.argv[2] if len(sys.argv)>2 else os.path.join(HERE,'.cache_1m_7d_full_go.json')
d=json.load(open(src,encoding='utf-8'))
candles=d.get('candles',d)
out={'candles':{}}
for sym,rows in candles.items():
    if not rows: continue
    ts=[r[0] for r in rows]; o=[r[1] for r in rows]; h=[r[2] for r in rows]; l=[r[3] for r in rows]; c=[r[4] for r in rows]
    out['candles'][sym]={'ts':ts,'o':o,'h':h,'l':l,'c':c}
json.dump(out,open(dst,'w',encoding='utf-8'),separators=(',',':'))
print(f"转换 {len(out['candles'])}币 -> {dst}")
