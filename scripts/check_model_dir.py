#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# 用 Go 加载的同一套模型 (LoadMLEngine) 在 Python 里还原 Predict, 统计 buy/sell 比例
# 验证: 实盘偏空是行情导致还是特征/模型错配
import json, os, sys, math
import numpy as np

HERE=os.path.dirname(os.path.abspath(__file__))
# 读模型 (Go导出的 model.json)
m=json.load(open(os.path.join(HERE,'ml_1m_full/model.json'),encoding='utf-8'))
trees=m['trees'] if 'trees' in m else m.get('tree_info',[])
print('num trees:',len(trees))

def predict_tree(node,feat):
    # 简化: 假设 dump 的树结构含 split_feature / threshold / left/right / leaf_value
    if 'leaf_value' in node or 'LeafValue' in node:
        return float(node.get('leaf_value',node.get('LeafValue',0)))
    sf=node.get('split_feature',node.get('SplitFeature',0))
    th=node.get('threshold',node.get('Threshold',0))
    if feat[sf]<=th:
        return predict_tree(node.get('left_child',node.get('LeftChild',{})),feat)
    else:
        return predict_tree(node.get('right_child',node.get('RightChild',{})),feat)

def predict_raw(feat):
    s=0.0
    for t in trees:
        root=t['root_node'] if 'root_node' in t else t
        s+=predict_tree(root,feat)
    return s

# 读特征
rows=[]
with open(os.path.join(HERE,'ml_go_1m_fb5/feat_bt.txt'),encoding='utf-8') as f:
    for line in f:
        line=line.strip()
        if line: rows.append([float(x) for x in line.split()])
rows=np.array(rows)
print('feat_bt rows:',len(rows))

buy=sell=0
for r in rows:
    raw=predict_raw(r)
    short_p=1.0/(1.0+math.exp(-raw))
    long_p=1-short_p
    if long_p>0.6 and long_p>=short_p: buy+=1
    elif short_p>0.6 and short_p>long_p: sell+=1
print(f'Python还原Predict: buy={buy} sell={sell} 比例={buy/(buy+sell+1):.2f}')
