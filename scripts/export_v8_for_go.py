#!/usr/bin/env python3
"""导出v8模型为Go格式"""
import os, sys, json, numpy as np, lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
V8_DIR = os.path.join(HERE, 'ml_v8_results')

MODEL_TXT = os.path.join(V8_DIR, 'model_v8_20dim.txt')
OUT_JSON = os.path.join(V8_DIR, 'model_v8.json')
CALIB = os.path.join(V8_DIR, 'val_probs_calib.npz')

# 加载模型
booster = lgb.Booster(model_file=MODEL_TXT)
dump = booster.dump_model()

num_class = dump.get('num_class', 3)
feature_names = dump.get('feature_names', [f'f{i}' for i in range(20)])
num_features = dump.get('max_feature_idx', 0) + 1
tree_info = dump['tree_info']

print(f"num_class={num_class}")
print(f"num_features={num_features}")
print(f"tree_count={len(tree_info)}")

# 转换树结构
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

trees_out = []
for t in tree_info:
    trees_out.append({'tree_structure': convert_node(t['tree_structure'])})

# 加载Platt参数
platt_A = [1.0] * num_class
platt_B = [0.0] * num_class
if os.path.exists(CALIB):
    d = np.load(CALIB)
    # 重新计算Platt
    from sklearn.linear_model import LogisticRegression
    cal_probs = d['probs']
    cal_labels = d['labels']
    for cls in range(num_class):
        y_binary = (cal_labels == cls).astype(int)
        p = cal_probs[:, cls]
        logit_raw = np.log(p/(1-p+1e-10)+1e-10)
        lr = LogisticRegression(C=1e6, solver='lbfgs')
        lr.fit(logit_raw.reshape(-1,1), y_binary)
        platt_A[cls] = float(lr.coef_[0][0])
        platt_B[cls] = float(lr.intercept_[0])

# 构建模型JSON
model_json = {
    'version': 'v8-20dim',
    'num_class': num_class,
    'feature_count': num_features,
    'tree_count': len(trees_out),
    'feature_names': feature_names,
    'trees': trees_out,
    'platt_A': platt_A,
    'platt_B': platt_B,
    'best_thresholds': {
        'long': 0.6,
        'short': 0.6,
        'hold': 0.9,
    },
}

with open(OUT_JSON, 'w', encoding='utf-8') as f:
    json.dump(model_json, f, ensure_ascii=False)

sz = os.path.getsize(OUT_JSON) / 1024 / 1024
print(f"-> model_v8.json ({sz:.1f}MB)")
print(f"platt_A={platt_A}")
print(f"platt_B={platt_B}")

# 生成阈值文件
thresholds = {
    'global': {'long': 0.6, 'short': 0.6, 'hold': 0.9},
    'per_coin': {},
}
with open(os.path.join(V8_DIR, 'thresholds_v8.json'), 'w', encoding='utf-8') as f:
    json.dump(thresholds, f, ensure_ascii=False, indent=2)
print(f"-> thresholds_v8.json")

# 生成symbols_v8.json
with open(os.path.join(V8_DIR, 'symbols_v8_20dim.json'), encoding='utf-8') as f:
    syms = list(json.load(f).get('pf14', {}).keys())
with open(os.path.join(V8_DIR, 'symbols_v8.json'), 'w', encoding='utf-8') as f:
    json.dump(syms, f, ensure_ascii=False)
print(f"-> symbols_v8.json ({len(syms)} coins)")

print("\nDone!")