# -*- coding: utf-8 -*-
"""
导出 v6 模型为 Go 可读格式
1. model_v6.txt (LightGBM原生) -> model_v6.json (Go rawModel 结构)
2. 提取全部 151币 PF>=1.4 + 42币稳健 的 per-coin 阈值
3. 生成前端分类文件 smart_coins.json (只保留两个分类)
"""
import json
import os
import sys
import lightgbm as lgb

BASE = os.path.dirname(os.path.abspath(__file__))
V6_DIR = os.path.join(BASE, 'ml_v6_results')
MODEL_TXT = os.path.join(V6_DIR, 'model_v6.txt')
SUMMARY = os.path.join(V6_DIR, 'oos_summary_v6.json')
THRESH_V6 = os.path.join(V6_DIR, 'thresholds_v6.json')

# ============================================================
# Step 1: 模型转 JSON (对齐 Go ml_engine.go rawModel 结构)
# ============================================================
print("[1/4] 转换 LightGBM 模型为 Go JSON 格式...")
booster = lgb.Booster(model_file=MODEL_TXT)
dump = booster.dump_model()

num_class = dump.get('num_class', 3)
feature_names = dump.get('feature_names', [])
num_features = dump.get('max_feature_idx', 0) + 1
tree_info = dump['tree_info']

print(f"  num_class={num_class}")
print(f"  num_features={num_features}")
print(f"  tree_count={len(tree_info)}")


def convert_node(node):
    """LightGBM dump_model 节点 -> Go GBMNode 结构"""
    if 'leaf_value' in node:
        return {'leaf_value': float(node['leaf_value'])}

    out = {
        'split_feature': int(node['split_feature']),
        'threshold': float(node['threshold']),
        'decision_type': node.get('decision_type', '<='),
        'default_left': bool(node.get('default_left', True)),
    }
    if 'left_child' in node:
        out['left_child'] = convert_node(node['left_child'])
    if 'right_child' in node:
        out['right_child'] = convert_node(node['right_child'])
    return out


trees_out = []
for t in tree_info:
    trees_out.append({'tree_structure': convert_node(t['tree_structure'])})

# 读全局阈值
with open(THRESH_V6, 'r', encoding='utf-8') as f:
    th_v6 = json.load(f)
g_th = th_v6['global']

# 2分类模型适配: num_class=2时,best_thresholds不含hold
if num_class == 2:
    model_json = {
        'version': 'v6-binary',
        'num_class': num_class,
        'feature_count': num_features,
        'tree_count': len(trees_out),
        'feature_names': feature_names,
        'trees': trees_out,
        'best_thresholds': {
            'long': 0.50,
            'short': 0.50,
            'hold': 0.0,
        },
    }
else:
    model_json = {
        'version': 'v6',
        'num_class': num_class,
        'feature_count': num_features,
        'tree_count': len(trees_out),
        'feature_names': feature_names,
        'trees': trees_out,
        'best_thresholds': {
            'long': g_th['long'],
            'short': g_th['short'],
            'hold': 0.90,
        },
    }

out_model = os.path.join(V6_DIR, 'model_v6.json')
with open(out_model, 'w', encoding='utf-8') as f:
    json.dump(model_json, f, ensure_ascii=False)
sz = os.path.getsize(out_model) / 1024 / 1024
print(f"  -> model_v6.json ({sz:.1f}MB)")

# ============================================================
# Step 2: 提取 151币 + 42稳健币 的完整阈值
# ============================================================
print("\n[2/4] 提取 151币/42币 per-coin 阈值...")
with open(SUMMARY, 'r', encoding='utf-8') as f:
    summ = json.load(f)

all_oos = summ['all_oos_results']
stable_list = summ['stable_coins']
stable_syms = [x[0] for x in stable_list]

# 151币: PF>=1.4
pf14_syms = []
for sym, v in all_oos.items():
    pf = v['pf']
    if isinstance(pf, str):
        continue
    if pf >= 1.4:
        pf14_syms.append(sym)
pf14_syms.sort(key=lambda s: all_oos[s]['pf'], reverse=True)

print(f"  PF>=1.4: {len(pf14_syms)}币")
print(f"  稳健币:  {len(stable_syms)}币")

# per-coin 阈值: 稳健币用自己校调的, 其余151币用全局
per_coin_42 = th_v6.get('per_coin', {})
per_coin_full = {}
for sym in pf14_syms:
    if sym in per_coin_42:
        per_coin_full[sym] = per_coin_42[sym]
    else:
        per_coin_full[sym] = {'long': g_th['long'], 'short': g_th['short']}

thresholds_go = {
    'global': g_th,
    'per_coin': per_coin_full,
}
out_th = os.path.join(V6_DIR, 'thresholds_go.json')
with open(out_th, 'w', encoding='utf-8') as f:
    json.dump(thresholds_go, f, ensure_ascii=False, indent=2)
print(f"  -> thresholds_go.json ({len(per_coin_full)}币阈值)")

# ============================================================
# Step 3: 生成前端分类 (只保留两个分类)
# ============================================================
print("\n[3/4] 生成前端分类 smart_coins.json...")


def coin_entry(sym):
    v = all_oos[sym]
    pf = v['pf']
    return {
        'symbol': sym,
        'pf': round(float(pf), 3) if not isinstance(pf, str) else 999.0,
        'trades': int(v['n_trades']),
        'wr': round(float(v['wr']), 1),
        'max_dd': round(float(v['max_dd']), 2),
        'seg_pfs': [round(float(p), 2) if p != float('inf') else 999.0 for p in v.get('seg_pfs', [])],
    }


smart_coins = {
    'version': 'v6',
    'generated_at': summ['timestamp'],
    'oos_days': round(summ['oos_days'], 1),
    'model': 'model_v6.json',
    'categories': {
        'ml_pf14': {
            'label': 'ML PF≥1.4',
            'desc': f'OOS {summ["oos_days"]:.0f}天 PF≥1.4 共{len(pf14_syms)}币',
            'count': len(pf14_syms),
            'coins': [coin_entry(s) for s in pf14_syms],
        },
        'ml_stable': {
            'label': 'ML 稳健币',
            'desc': f'PF≥1.4 + 分段PF≥1.1 + 胜率≥52% + 回撤<50% 共{len(stable_syms)}币',
            'count': len(stable_syms),
            'coins': [coin_entry(s) for s in stable_syms],
        },
    },
}

out_front = os.path.join(BASE, '..', 'frontend', 'smart_coins.json')
out_front = os.path.abspath(out_front)
with open(out_front, 'w', encoding='utf-8') as f:
    json.dump(smart_coins, f, ensure_ascii=False, indent=2)
print(f"  -> {out_front}")
print(f"     分类1 ml_pf14:  {len(pf14_syms)}币")
print(f"     分类2 ml_stable: {len(stable_syms)}币")

# ============================================================
# Step 4: 输出币种列表供 config.json 使用
# ============================================================
print("\n[4/4] 导出币种列表...")
symbols_out = {
    'pf14': pf14_syms,
    'stable': stable_syms,
}
out_syms = os.path.join(V6_DIR, 'symbols_v6.json')
with open(out_syms, 'w', encoding='utf-8') as f:
    json.dump(symbols_out, f, ensure_ascii=False, indent=2)
print(f"  -> symbols_v6.json")

print("\n特征名列表 (Go端必须完全对齐):")
for i, fn in enumerate(feature_names):
    print(f"  [{i:2d}] {fn}")

print(f"\n完成. 特征维度={num_features}, 类别数={num_class}, 树数={len(trees_out)}")
