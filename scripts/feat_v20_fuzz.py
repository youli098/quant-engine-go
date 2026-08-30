#!/usr/bin/env python3
"""feat_v20_fuzz.py — 双端一致性闸门。

读取 Go featfuzz 程序写出的输入(.featfuzz_input.json)与 Go 特征(.featfuzz_go.json)，
用 feat_v20.extract_feat_v20_matrix 同输入重算，断言最后一 bar 的 20 维 max|diff| < 1e-9。
失败即说明 Python 与 Go 公式不一致，训练产物作废。"""
import json, numpy as np, sys
sys.path.insert(0, '.')
from feat_v20 import extract_feat_v20_matrix

inp = json.load(open('scripts/.featfuzz_input.json', encoding='utf-8'))
go_feat = np.array(json.load(open('scripts/.featfuzz_go.json', encoding='utf-8')))

py_mat = extract_feat_v20_matrix(
    inp['opens'], inp['highs'], inp['lows'], inp['closes'],
    inp['volumes'], inp['timestamps'], inp['btc_closes'])
if py_mat is None:
    print("FAIL: Python 返回 None"); sys.exit(1)

py_last = py_mat[-1]
diff = np.abs(py_last - go_feat)
max_diff = diff.max()
arg = int(np.argmax(diff))

print(f"Go 特征: {np.round(go_feat, 4)}")
print(f"Py 特征: {np.round(py_last, 4)}")
print(f"max|diff| = {max_diff:.3e}  @dim={arg} ({diff[arg]:.3e})")
if max_diff > 1e-9:
    print("FAIL: 双端特征不一致，超过 1e-9 闸门")
    sys.exit(1)
print("PASS: 双端特征逐字一致 (max|diff| < 1e-9)")
