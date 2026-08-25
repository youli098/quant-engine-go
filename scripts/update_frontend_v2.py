#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
前端更新器 v2.0
将回测筛选的PF≥1.4币种更新到前端smart_coins.json + config.json + thresholds_go.json
"""
import json, os, sys, time

BASE = os.path.dirname(os.path.abspath(__file__))
PROJECT = os.path.dirname(BASE)
BACKTEST_RESULTS = os.path.join(BASE, 'ml_v6_results', 'oos_summary_v6.json')
SMART_COINS = os.path.join(PROJECT, 'frontend', 'smart_coins.json')
CONFIG_JSON = os.path.join(PROJECT, 'config.json')
THRESHOLDS_JSON = os.path.join(BASE, 'ml_v6_results', 'thresholds_go.json')

def load_backtest_results():
    """加载回测结果 (v6 oos_summary_v6.json 格式)"""
    if not os.path.exists(BACKTEST_RESULTS):
        print(f"回测结果不存在: {BACKTEST_RESULTS}")
        return None
    
    with open(BACKTEST_RESULTS, encoding='utf-8') as f:
        raw = json.load(f)
    
    # 转换 v6 oos_summary_v6.json 格式 -> 脚本期望格式
    all_oos = raw.get('all_oos_results', {})
    stable = raw.get('stable_coins', [])
    
    pf14_coins = []
    for sym, v in all_oos.items():
        pf = v.get('pf', 0)
        if isinstance(pf, str) or pf == float('inf'):
            pf = 999.0
        if pf >= 1.4:
            pf14_coins.append({
                'symbol': sym,
                'pf': round(float(pf), 3),
                'trades': int(v.get('n_trades', 0)),
                'wr': round(float(v.get('wr', 0)), 1),
                'daily': round(float(v.get('daily', 0)), 1),
                'buy_pf': round(float(v.get('buy_pf', 0)), 3),
                'sell_pf': round(float(v.get('sell_pf', 0)), 3),
                'buy_trades': int(v.get('buy_trades', 0)),
                'sell_trades': int(v.get('sell_trades', 0)),
                'avg_hold': float(v.get('avg_hold', 0)),
                'avg_risk': float(v.get('avg_risk', 50)),
            })
    
    # 稳健币: PF≥1.4 + 做做空平衡 + 胜率≥52% + 回撤<50%
    stable_coins = []
    for item in stable:
        if len(item) >= 6:
            name, pf, trades, wr, dd, segs = item[0], item[1], item[2], item[3], item[4], item[5]
            if isinstance(pf, (int, float)) and pf < 999:
                stable_coins.append({
                    'symbol': name,
                    'pf': round(float(pf), 3),
                    'trades': int(trades),
                    'wr': round(float(wr), 1),
                    'buy_pf': 0, 'sell_pf': 0,
                    'buy_trades': 0, 'sell_trades': 0,
                    'avg_hold': 0, 'avg_risk': 50,
                })
    
    return {
        'timestamp': raw.get('timestamp', ''),
        'oos_days': round(raw.get('oos_days', 30), 1),
        'model': 'model_v6.json',
        'pf14_count': len(pf14_coins),
        'pf14_coins': pf14_coins,
        'stable_coins': stable_coins,
        'config': {'lt': 0.5, 'st': 0.48, 'min_dev': 0.0, 'mode': 'agg',
                   'min_strength': 0.0, 'min_risk': 0.0, 'sl_fixed': 1.2,
                   'tp_ratio': 2.0, 'hold_fixed': 120},
    }

def update_smart_coins(results, pf_threshold=1.4):
    """更新前端smart_coins.json"""
    pf14_coins = results.get('pf14_coins', [])
    stable_coins = results.get('stable_coins', [])
    
    # 构建前端格式
    smart_coins = {
        'version': 'v6',
        'generated_at': results['timestamp'],
        'oos_days': results['oos_days'],
        'model': results['model'],
        'categories': {
            'ml_pf14': {
                'label': 'ML PF≥1.4',
                'desc': f"OOS {results['oos_days']:.0f}天 PF≥1.4 共{len(pf14_coins)}币",
                'count': len(pf14_coins),
                'coins': pf14_coins,
            },
            'ml_stable': {
                'label': 'ML 稳健币',
                'desc': f'PF≥1.4 + 做做空平衡 + 胜率≥52% + 回撤<50% 共{len(stable_coins)}币',
                'count': len(stable_coins),
                'coins': stable_coins,
            },
        },
    }
    
    # 保存
    with open(SMART_COINS, 'w', encoding='utf-8') as f:
        json.dump(smart_coins, f, ensure_ascii=False, indent=2)
    
    print(f"smart_coins.json 已更新:")
    print(f"  ml_pf14: {len(pf14_coins)}币")
    print(f"  ml_stable: {len(stable_coins)}币")
    
    return pf14_coins

def update_config_json(pf14_coins):
    """更新config.json中的币种列表"""
    if not os.path.exists(CONFIG_JSON):
        print(f"config.json不存在: {CONFIG_JSON}")
        return
    
    with open(CONFIG_JSON, encoding='utf-8') as f:
        config = json.load(f)
    
    symbols = [c['symbol'] for c in pf14_coins]
    
    old_count = len(config.get('symbols', []))
    config['symbols'] = symbols
    
    # 添加多标签模型配置
    if 'ml_config' not in config:
        config['ml_config'] = {}
    
    config['ml_config']['version'] = 'v7'
    config['ml_config']['multi_label'] = True
    config['ml_config']['models'] = [
        'direction', 'strength', 'vol_regime', 'hold_period', 'risk_score'
    ]
    
    with open(CONFIG_JSON, 'w', encoding='utf-8') as f:
        json.dump(config, f, ensure_ascii=False, indent=2)
    
    print(f"config.json 已更新: {old_count} → {len(symbols)}币")

def update_thresholds_json(results, pf14_coins):
    """更新thresholds_go.json (从已有文件读取，只刷新per_coin PF信息)"""
    if os.path.exists(THRESHOLDS_JSON):
        with open(THRESHOLDS_JSON, encoding='utf-8') as f:
            thresholds = json.load(f)
        print(f"  thresholds_go.json 已存在: {len(thresholds.get('per_coin', {}))}币")
        return
    
    # 如果不存在，用回测结果创建
    config = results['config']
    thresholds = {
        'version': 'v6',
        'generated_at': results['timestamp'],
        'global': {
            'long': config['lt'],
            'short': config['st'],
        },
        'per_coin': {
            c['symbol']: {
                'long': config['lt'],
                'short': config['st'],
                'buy_pf': c.get('buy_pf', 0),
                'sell_pf': c.get('sell_pf', 0),
            }
            for c in pf14_coins
        },
    }
    
    with open(THRESHOLDS_JSON, 'w', encoding='utf-8') as f:
        json.dump(thresholds, f, ensure_ascii=False, indent=2)
    
    print(f"thresholds_go.json 已创建: {len(thresholds['per_coin'])}币")

def main():
    print("="*60)
    print("前端更新器 v2.0")
    print("="*60)
    
    # 加载回测结果
    print("\n[1/4] 加载回测结果...")
    results = load_backtest_results()
    if results is None:
        print("无法加载回测结果，请先运行回测")
        return
    
    print(f"  回测时间: {results['timestamp']}")
    print(f"  PF≥1.4: {results['pf14_count']}币")
    print(f"  配置: {results['config']}")
    
    # 更新smart_coins.json
    print("\n[2/4] 更新smart_coins.json...")
    pf14_coins = update_smart_coins(results)
    
    # 更新config.json
    print("\n[3/4] 更新config.json...")
    update_config_json(pf14_coins)
    
    # 更新thresholds_v7.json
    print("\n[4/4] 更新thresholds_v7.json...")
    update_thresholds_json(results, pf14_coins)
    
    print("\n" + "="*60)
    print("前端更新完成!")
    print(f"  PF≥1.4币种: {len(pf14_coins)}")
    print(f"  做多平均PF: {sum(c.get('buy_pf', 0) for c in pf14_coins) / len(pf14_coins):.2f}" if pf14_coins else "")
    print(f"  做空平均PF: {sum(c.get('sell_pf', 0) for c in pf14_coins) / len(pf14_coins):.2f}" if pf14_coins else "")
    print("="*60)

if __name__ == '__main__':
    main()
