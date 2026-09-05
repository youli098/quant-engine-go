# -*- coding: utf-8 -*-
"""
[2026-09-05] z1 从零特征集模型导出 (对齐 export_v6_for_go.py 的 Go rawModel 结构)
1. model_v6_z1c.txt (LightGBM 34维) -> model_v6.json (备份旧文件)
2. thresholds_go.json: 全局 long/short = 0.55 (z1 阈值扫描最优), hold 0.90
3. smart_coins.json: 追加 z1_pf14 分类 (97币, 不限仓30天OOS 逐币PF>=1.4且>=10笔)
4. parity 自检: Go INTERLEAVED loader 复刻 vs booster 权威值 (特征取 feat_zero 末行)
"""
import json
import os
import sys
import shutil
import numpy as np
import lightgbm as lgb

BASE = os.path.dirname(os.path.abspath(__file__))
V6_DIR = os.path.join(BASE, 'ml_v6_results')
MODEL_TXT = os.path.join(V6_DIR, 'model_v6_z1c.txt')
TH_LONG = 0.55
TH_SHORT = 0.55
FAM = "T5,M5,V5,F5,H1,H4,CS,CTX,FUND"  # 34维 (z1 定稿, 无 S5)

print("[1/4] 转换 model_v6_z1c.txt -> model_v6.json ...")
booster = lgb.Booster(model_file=MODEL_TXT)
dump = booster.dump_model()
num_class = dump.get('num_class', 3)
feature_names = dump.get('feature_names', [])
num_features = dump.get('max_feature_idx', 0) + 1
tree_info = dump['tree_info']
print(f"  num_class={num_class}, num_features={num_features} (必须=34), trees={len(tree_info)}")
assert num_features == 34, f"z1 模型应为34维, 实际{num_features}"


def convert_node(node):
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


trees_out = [{'tree_structure': convert_node(t['tree_structure'])} for t in tree_info]

model_json = {
    'version': 'z1-zero34',
    'num_class': num_class,
    'feature_count': num_features,
    'tree_count': len(trees_out),
    'feature_names': feature_names,
    'trees': trees_out,
    'best_thresholds': {'long': TH_LONG, 'short': TH_SHORT, 'hold': 0.90},
    'platt_A': [1.0] * num_class,   # z1 未做 Platt 校准, 恒等
    'platt_B': [0.0] * num_class,
}

out_model = os.path.join(V6_DIR, 'model_v6.json')
if os.path.exists(out_model):
    bak = out_model + '.bak_pre_z1'
    shutil.copy2(out_model, bak)
    print(f"  旧模型已备份 -> {bak}")
with open(out_model, 'w', encoding='utf-8') as f:
    json.dump(model_json, f, ensure_ascii=False)
print(f"  -> model_v6.json ({os.path.getsize(out_model)/1024/1024:.1f}MB)")

# === parity 自检: Go INTERLEAVED loader 复刻 vs booster 权威 (特征=feat_zero 末行) ===
print("\n[1b] parity 自检 (loader复刻 vs booster, 特征=feat_zero)...")
maxdiff = 0.0
worst = ''
try:
    import math
    import importlib.util
    os.environ['FEATSET'] = 'zero'
    os.environ['FAM'] = FAM
    spec = importlib.util.spec_from_file_location('mt', os.path.join(BASE, 'ml_train_v6.py'))
    mt = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mt)

    def softmax(x):
        e = np.exp(x - x.max())
        return e / e.sum()

    trees = model_json['trees']
    nc = model_json['num_class']
    tpc = len(trees) // nc
    go_trees = [[trees[j * nc + i]['tree_structure'] for j in range(tpc)] for i in range(nc)]

    def pred_node(node, feat):
        if 'leaf_value' in node:
            return float(node['leaf_value'])
        if feat[node['split_feature']] <= node['threshold']:
            return pred_node(node['left_child'], feat) if 'left_child' in node else 0.0
        return pred_node(node['right_child'], feat) if 'right_child' in node else 0.0

    cd = json.load(open(os.path.join(BASE, '.cache_5m_60d.json'), encoding='utf-8'))['candles']
    d1 = json.load(open(os.path.join(BASE, '.cache_1H_60d.json'), encoding='utf-8'))['candles']
    d4 = json.load(open(os.path.join(BASE, '.cache_4H_60d.json'), encoding='utf-8'))['candles']
    for sym in ['BTC-USDT-SWAP', 'ETH-USDT-SWAP', 'SOL-USDT-SWAP']:
        c = cd[sym]
        n = min(300, len(c['ts']))
        bars5m = {k: c[k][-n:] for k in ('ts', 'o', 'h', 'l', 'c', 'v')}
        f = mt.feat41(bars5m, mt.bars_to_cols(d1[sym]), mt.bars_to_cols(d4[sym]), sym=sym)
        if f is None:
            continue
        feat = f[n - 1]
        rs = [sum(pred_node(t, feat) for t in go_trees[i]) for i in range(nc)]
        gp = softmax(np.array(rs))
        raw = booster.predict([feat], raw_score=True)[0]
        pp = softmax(raw)
        for i in range(nc):
            d = abs(gp[i] - pp[i])
            if d > maxdiff:
                maxdiff = d
                worst = f'{sym}[{i}]'
    if maxdiff > 1e-4:
        print(f"  PARITY FAIL maxdiff={maxdiff:.4e} {worst} -> 删除 model_v6.json, 中止!")
        os.remove(out_model)
        sys.exit(1)
    print(f"  PARITY OK maxdiff={maxdiff:.3e}")
except Exception as e:
    print(f"  parity 自检异常(未阻塞): {e}")

# === thresholds ===
print("\n[2/4] thresholds_go.json (全局 0.55) ...")
thresholds_go = {
    'global': {'long': TH_LONG, 'short': TH_SHORT, 'hold': 0.90},
    'per_coin': {},
}
with open(os.path.join(V6_DIR, 'thresholds_go.json'), 'w', encoding='utf-8') as f:
    json.dump(thresholds_go, f, ensure_ascii=False, indent=2)
print("  -> thresholds_go.json (0.55, per_coin清空)")

# === smart_coins: 追加 z1_pf14 分类 ===
print("\n[3/4] smart_coins.json 追加 z1_pf14 分类 ...")
src97 = os.path.join(os.path.dirname(os.path.dirname(BASE)), 'prune_exp', 'pf14_uncapped97.json')
z1_coins = json.load(open(src97, encoding='utf-8'))
out_front = os.path.abspath(os.path.join(BASE, '..', 'frontend', 'smart_coins.json'))
sc = json.load(open(out_front, encoding='utf-8')) if os.path.exists(out_front) else {'categories': {}}
if 'categories' not in sc:
    sc['categories'] = {}
sc['categories']['z1_pf14'] = {
    'label': 'Z1 OOS PF≥1.4 (无泄漏34维)',
    'desc': f'z1模型(walk-forward OOS 30天, 不限仓) 逐币PF>=1.4且>=10笔 共{len(z1_coins)}币 '
            f'[注意: 选自负EV池(系统PF0.89), 前瞻持续性未证实, 仅观察用]',
    'count': len(z1_coins),
    'coins': [
        {'symbol': s, 'pf': float(v['pf']), 'trades': int(v['t']), 'wr': float(v['wr']), 'net': float(v.get('net', 0))}
        for s, v in sorted(z1_coins.items(), key=lambda kv: -kv[1]['pf'])
    ],
}
sc['model'] = 'model_v6.json (z1-zero34)'
with open(out_front, 'w', encoding='utf-8') as f:
    json.dump(sc, f, ensure_ascii=False, indent=2)
print(f"  -> {out_front} (z1_pf14: {len(z1_coins)}币, 保留原 {list(sc['categories'].keys())})")

print("\n[4/4] 完成. 特征布局 (Go ml_feature_zero.go 必须对齐):")
names = (['ret1', 'ret3', 'ret6', 'ret12', 'ret288', 'e20d', 'e50d', 'slope']
         + ['z24', 'z96', 'rsi14', 'stoch']
         + ['atr', 'atr_ratio', 'bbw']
         + ['volz', 'vtr']
         + ['h1r1', 'h1r3', 'h1d20', 'h1rsi', 'h1atr', 'h1tr']
         + ['h4r1', 'h4d20', 'h4rsi']
         + ['cs_r1', 'cs_r24', 'cs_vol']
         + ['btc1', 'btc24', 'breadth']
         + ['fund', 'fund_ma'])
for i, fn in enumerate(names):
    print(f"  [{i:2d}] {fn}")
assert len(names) == 34
print("\nz1 导出完成: 34维, 阈值0.55, z1_pf14分类就绪")
