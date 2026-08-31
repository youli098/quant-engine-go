# -*- coding: utf-8 -*-
"""
Phase 5: 将重训产出应用到 前端分类 + 引擎白名单 + config.json
- 读取 symbols_v6_full.json (pf/wr/t per symbol) + symbols_v6.json (pf14 列表)
- 写 frontend/smart_coins.json 的 categories.ml_pf14 (前端分类, app_v49.js 读取)
- 写 config.json 的 symbols (引擎白名单兜底, 与 cron weekly_retrain 行为一致)
- 备份原文件
"""
import json, os, shutil
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))
PROJECT = os.path.dirname(HERE)
OUT = os.path.join(HERE, 'ml_v6_results')
CONFIG = os.path.join(PROJECT, 'config.json')
SMART_COINS = os.path.join(PROJECT, 'frontend', 'smart_coins.json')
BACKUP = os.path.join(HERE, 'backups')
os.makedirs(BACKUP, exist_ok=True)


def main():
    ts = datetime.now().strftime('%Y%m%d_%H%M%S')
    full = json.load(open(os.path.join(OUT, 'symbols_v6_full.json'), encoding='utf-8'))['pf14']
    pf14_list = json.load(open(os.path.join(OUT, 'symbols_v6.json'), encoding='utf-8'))['pf14']
    print(f"入选币: {len(pf14_list)} (PF>=1.4)")

    # 1) frontend/smart_coins.json -> ml_pf14
    if os.path.exists(SMART_COINS):
        shutil.copy2(SMART_COINS, os.path.join(BACKUP, f'smart_coins_{ts}.json'))
    sc = json.load(open(SMART_COINS, encoding='utf-8')) if os.path.exists(SMART_COINS) else {}
    coins = []
    for sym in pf14_list:
        info = full.get(sym, {'pf': 0, 'wr': 0, 't': 0})
        coins.append({
            'symbol': sym,
            'pf': round(info.get('pf', 0), 3),
            'trades': info.get('t', 0),
            'wr': round(info.get('wr', 0), 1),
            'buy_pf': 0.0, 'buy_t': 0,
            'sell_pf': 0.0, 'sell_t': 0,
        })
    if 'categories' not in sc:
        sc['categories'] = {}
    sc['categories']['ml_pf14'] = {
        'label': 'ML PF≥1.4 (对齐重训)',
        'desc': f'Go特征对齐+真vol, OOS[50d,60d) PF≥1.4 共{len(coins)}币',
        'count': len(coins),
        'coins': coins,
    }
    sc['version'] = 'v6-aligned'
    sc['generated_at'] = datetime.now().isoformat()
    sc['model'] = 'model_v6.json'
    with open(SMART_COINS, 'w', encoding='utf-8') as f:
        json.dump(sc, f, ensure_ascii=False, indent=2)
    print(f"  ✓ frontend/smart_coins.json ml_pf14: {len(coins)}币")

    # 2) config.json -> symbols 白名单
    if os.path.exists(CONFIG):
        shutil.copy2(CONFIG, os.path.join(BACKUP, f'config_{ts}.json'))
    cfg = json.load(open(CONFIG, encoding='utf-8'))
    old = len(cfg.get('symbols', []))
    cfg['symbols'] = sorted(pf14_list)
    with open(CONFIG, 'w', encoding='utf-8') as f:
        json.dump(cfg, f, ensure_ascii=False, indent=2)
    print(f"  ✓ config.json symbols: {old} -> {len(pf14_list)}")


if __name__ == '__main__':
    main()
