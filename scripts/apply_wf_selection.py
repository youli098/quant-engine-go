# -*- coding: utf-8 -*-
"""应用 WF 并集 116 币 到生产闸门:
1) scripts/ml_v6_results/symbols_v6.json  (引擎白名单, 读 pf14)
2) frontend/smart_coins.json 的 categories.ml_pf14 (前端分类展示)
不碰 config.json (含密钥且引擎已忽略)
"""
import json, os

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, 'ml_v6_results')
ROOT = os.path.dirname(HERE)
WF = os.path.join(OUT, 'symbols_v6_wf.json')
PROD = os.path.join(OUT, 'symbols_v6.json')
FRONT = os.path.join(ROOT, 'frontend', 'smart_coins.json')

wf = json.load(open(WF, encoding='utf-8'))
pf14 = wf['pf14']
detail = wf.get('detail', {})
assert len(pf14) >= 100, f'期望>=100币(并集), 实际{len(pf14)}'

# 1) 引擎白名单
json.dump({'pf14': pf14, 'stable': []}, open(PROD, 'w', encoding='utf-8'),
          ensure_ascii=False, indent=2)
print(f'[1] 引擎白名单 symbols_v6.json -> {len(pf14)} 币')

# 2) 前端分类
sc = json.load(open(FRONT, encoding='utf-8'))
cat = sc['categories']['ml_pf14']
cat['coins'] = [{'symbol': s,
                 'pf': detail.get(s, {}).get('pf', 0.0),
                 'trades': detail.get(s, {}).get('t', 0),
                 'wr': detail.get(s, {}).get('wr', 0.0),
                 'buy_pf': 0.0, 'buy_t': 0, 'sell_pf': 0.0, 'sell_t': 0}
                for s in pf14]
cat['count'] = len(pf14)
cat['desc'] = f'Go特征对齐+真vol, WF双窗口并集 PF>=1.4 共{len(pf14)}币'
json.dump(sc, open(FRONT, 'w', encoding='utf-8'), ensure_ascii=False, indent=2)
print(f'[2] 前端分类 smart_coins.json/ml_pf14 -> {len(pf14)} 币')

print('DONE')
