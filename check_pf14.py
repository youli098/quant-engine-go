#!/usr/bin/env python3
import json

# symbols_v6.json (模型产出)
d = json.load(open('scripts/ml_v6_results/symbols_v6.json', encoding='utf-8'))
pf14 = d.get('pf14', [])
print(f'symbols_v6.json 顶层pf14数量: {len(pf14)}')
print(f'前5个: {pf14[:5]}')

# smart_coins.json (前端)
d2 = json.load(open('frontend/smart_coins.json', encoding='utf-8'))
cats = d2.get('categories', {})
for k, v in cats.items():
    print(f'smart_coins.json {k}: {v.get("count")} coins')

# 交集
set14 = set(pf14)
for k, v in cats.items():
    sc = set(c['symbol'] for c in v.get('coins', []))
    print(f'交集 {k}: {len(set14 & sc)}/{len(sc)}')

# config.json
cfg = json.load(open('config.json', encoding='utf-8'))
cfg_syms = set(cfg.get('symbols', []))
print(f'config.json symbols: {len(cfg_syms)}')
print(f'config ∩ pf14: {len(cfg_syms & set14)}')
