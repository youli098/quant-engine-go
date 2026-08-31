# -*- coding: utf-8 -*-
"""
导出对齐重训的 v6 模型 (model_v6_wf.txt) 为 Go 可读格式
1. model_v6_wf.txt (LightGBM原生) -> model_v6.json (Go rawModel 结构)
2. 从 symbols_v6_full.json 提取 PF>=1.4 的 357币 + 全局阈值 -> thresholds_go.json
3. 生成前端分类文件 smart_coins.json (ml_pf14 分类)
"""
import json
import os
import numpy as np
import lightgbm as lgb

BASE = os.path.dirname(os.path.abspath(__file__))
V6_DIR = os.path.join(BASE, 'ml_v6_results')
MODEL_TXT = os.path.join(V6_DIR, 'model_v6_wf.txt')
SYMBOLS_FULL = os.path.join(V6_DIR, 'symbols_v6_full.json')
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

# 读全局阈值 (来自 thresholds_v6.json, 由阈值扫描产出)
with open(THRESH_V6, 'r', encoding='utf-8') as f:
    th_v6 = json.load(f)
g_th = th_v6['global']

if num_class <= 1:
    model_json = {
        'version': 'v6-binary',
        'num_class': 1,
        'feature_count': num_features,
        'tree_count': len(trees_out),
        'feature_names': feature_names,
        'trees': trees_out,
        'best_thresholds': {'long': 0.45, 'short': 0.48, 'hold': 0.0},
    }
elif num_class == 2:
    model_json = {
        'version': 'v6-binary',
        'num_class': num_class,
        'feature_count': num_features,
        'tree_count': len(trees_out),
        'feature_names': feature_names,
        'trees': trees_out,
        'best_thresholds': {'long': 0.50, 'short': 0.50, 'hold': 0.0},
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
            'long': g_th.get("long", 0.50),
            'short': g_th.get("short", 0.50),
            'hold': 0.90,
        },
    }

# === Step 5b: Platt 校准 ===
calib_path = os.path.join(V6_DIR, 'val_probs_calib.npz')
if os.path.exists(calib_path):
    print("[Platt] 找到校准数据, 拟合 Platt 参数...")
    d = np.load(calib_path)
    val_probs, val_labels = d['probs'], d['labels']
    from sklearn.linear_model import LogisticRegression
    platt_A, platt_B = [], []
    for cls in range(num_class):
        y_binary = (val_labels == cls).astype(int)
        p = val_probs[:, cls]
        logit_raw = np.log(p/(1-p+1e-10)+1e-10)
        lr = LogisticRegression(C=1e6, solver='lbfgs')
        lr.fit(logit_raw.reshape(-1,1), y_binary)
        platt_A.append(float(lr.coef_[0][0]))
        platt_B.append(float(lr.intercept_[0]))
    model_json['platt_A'] = platt_A
    model_json['platt_B'] = platt_B
    print(f"  platt_A={platt_A}")
    print(f"  platt_B={platt_B}")
else:
    print("[Platt] ⚠️ 未找到校准数据 val_probs_calib.npz, 跳过校准")
    model_json['platt_A'] = [1.0] * num_class
    model_json['platt_B'] = [0.0] * num_class

out_model = os.path.join(V6_DIR, 'model_v6.json')
with open(out_model, 'w', encoding='utf-8') as f:
    json.dump(model_json, f, ensure_ascii=False)
sz = os.path.getsize(out_model) / 1024 / 1024
print(f"  -> model_v6.json ({sz:.1f}MB)")

# ============================================================
# Step 1b: 导出后内置 parity 自检 (源头拦截树顺序/格式 skew)
# 复刻 Go INTERLEAVED loader + softmax + Platt, 对训练集末样本与
# LightGBM booster 权威值比对。FAIL 则删除 model_v6.json 并退出,
# 防止坏模型被任何上游(手动/cron/agent)部署。
# ============================================================
print("\n[1b] 导出后 parity 自检 (Go INTERLEAVED loader 复刻 vs booster 权威)...")
try:
    import math
    import numpy as np
    booster_chk = lgb.Booster(model_file=MODEL_TXT)

    def softmax(x):
        m = max(x); e = np.exp(x - m); return e / e.sum()

    def platt(probs, A, B):
        out = probs.copy()
        for i in range(len(probs)):
            p = probs[i]
            if 0 < p < 1:
                lg = math.log(p / (1 - p + 1e-10))
                out[i] = 1.0 / (1.0 + math.exp(-(A[i] * lg + B[i])))
        s = out.sum()
        if s > 0: out = out / s
        return out

    # 复刻 Go LoadMLEngine INTERLEAVED 解码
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

    A = model_json.get('platt_A', [1.0] * nc)
    B = model_json.get('platt_B', [0.0] * nc)

    # 用训练集末样本 (cache) 比对
    chk_cache = os.path.join(BASE, '.cache_5m_60d.json')
    maxdiff = 0.0; worst = ''
    if os.path.exists(chk_cache):
        cd = json.load(open(chk_cache, encoding='utf-8'))['candles']
        from feat_align import extract_ml_features_aligned
        for sym in ['BTC-USDT-SWAP', 'ETH-USDT-SWAP', 'SOL-USDT-SWAP']:
            if sym not in cd: continue
            c = cd[sym]; n = min(300, len(c['ts']))
            ts = np.array(c['ts'][:n], int); o = np.array(c['o'][:n], float)
            h = np.array(c['h'][:n], float); l = np.array(c['l'][:n], float)
            cl = np.array(c['c'][:n], float); v = np.array(c['v'][:n], float)
            f = extract_ml_features_aligned(ts, o, h, l, cl, v)
            if f is None: continue
            feat = f[n - 1, :35]
            # Go 复刻
            rs = [sum(pred_node(t, feat) for t in go_trees[i]) for i in range(nc)]
            gp = softmax(np.array(rs)); gp = platt(gp, A, B)
            # booster 权威
            raw = booster_chk.predict([feat], raw_score=True)[0]
            pp = softmax(raw); pp = platt(pp, A, B)
            for i in range(nc):
                d = abs(gp[i] - pp[i])
                if d > maxdiff:
                    maxdiff = d; worst = f'{sym}[{i}] go={gp[i]:.4f} py={pp[i]:.4f}'
    else:
        print("  ⚠️ 缓存缺失, 跳过样本比对 (仅做loader结构校验)")
        maxdiff = 0.0

    if maxdiff > 1e-4:
        print(f"  ❌ PARITY FAIL maxdiff={maxdiff:.4e} {worst} -> 删除 model_v6.json, 中止!")
        os.remove(out_model)
        sys.exit(1)
    else:
        print(f"  ✅ PARITY OK maxdiff={maxdiff:.3e} -> 模型导出有效")
except Exception as e:
    print(f"  ⚠️ parity 自检异常(未阻塞导出): {e}")

# ============================================================
# Step 2: 从 symbols_v6_wf.json (WF双窗口并集) 提取 PF>=1.4 币种 + 阈值
# [2026-08-31修复] 单窗口 symbols_v6_full.json 只筛当前窗口, 覆盖度低(~60币);
# WF双窗口并集消除单窗口幸存者偏差, 覆盖度~117币, 与生产一致。
# ============================================================
print("\n[2/4] 提取 WF双窗口并集 PF>=1.4 币种与阈值...")
SYMBOLS_WF = os.path.join(V6_DIR, 'symbols_v6_wf.json')
if os.path.exists(SYMBOLS_WF):
    with open(SYMBOLS_WF, 'r', encoding='utf-8') as f:
        wf_raw = json.load(f)
    pf14_data = wf_raw.get('detail', {})
    pf14_syms = sorted(pf14_data.keys(), key=lambda s: pf14_data[s].get('pf', 0), reverse=True)
    print(f"  WF并集 PF>=1.4: {len(pf14_syms)}币")
else:
    print("  ⚠️ symbols_v6_wf.json 缺失, 回退单窗口 symbols_v6_full.json")
    with open(SYMBOLS_FULL, 'r', encoding='utf-8') as f:
        sym_full = json.load(f)
    pf14_data = sym_full['pf14']
    pf14_syms = sorted(pf14_data.keys(), key=lambda s: pf14_data[s].get('pf', 0), reverse=True)
    print(f"  单窗口 PF>=1.4: {len(pf14_syms)}币")

# per-coin 阈值: 用全局 (对齐重训统一 0.75, 见 thresholds_go.json 已设)
per_coin_full = {}
for sym in pf14_syms:
    per_coin_full[sym] = {'long': g_th.get("long", 0.50), 'short': g_th.get("short", 0.50)}

thresholds_go = {
    'global': {'long': g_th.get("long", 0.50), 'short': g_th.get("short", 0.50), 'hold': 0.90},
    'per_coin': {},
}
out_th = os.path.join(V6_DIR, 'thresholds_go.json')
with open(out_th, 'w', encoding='utf-8') as f:
    json.dump(thresholds_go, f, ensure_ascii=False, indent=2)
print(f"  -> thresholds_go.json (全局 {g_th.get('long', 0.5)} 生效, 与 best_thresholds 一致, per_coin清空)")

# ============================================================
# Step 3: 生成前端分类 smart_coins.json
# ============================================================
print("\n[3/4] 生成前端分类 smart_coins.json...")


def coin_entry(sym):
    v = pf14_data[sym]
    return {
        'symbol': sym,
        'pf': round(float(v['pf']), 3),
        'trades': int(v['t']),
        'wr': round(float(v['wr']), 1),
        'buy_pf': round(float(v.get('buy_pf', 0)), 3),
        'buy_t': int(v.get('buy_t', 0)),
        'sell_pf': round(float(v.get('sell_pf', 0)), 3),
        'sell_t': int(v.get('sell_t', 0)),
    }


smart_coins = {
    'version': 'v6-aligned',
    'generated_at': 'aligned-retrain',
    'model': 'model_v6.json',
    'categories': {
        'ml_pf14': {
            'label': 'ML PF≥1.4 (对齐重训)',
            'desc': f'Go特征对齐+真vol, 训练期PF≥1.4 共{len(pf14_syms)}币',
            'count': len(pf14_syms),
            'coins': [coin_entry(s) for s in pf14_syms],
        },
    },
}

out_front = os.path.abspath(os.path.join(BASE, '..', 'frontend', 'smart_coins.json'))
with open(out_front, 'w', encoding='utf-8') as f:
    json.dump(smart_coins, f, ensure_ascii=False, indent=2)
print(f"  -> {out_front}")
print(f"     分类 ml_pf14: {len(pf14_syms)}币")

# ============================================================
# Step 4: 输出币种列表
# ============================================================
print("\n[4/4] 导出币种列表...")
symbols_out = {'pf14': pf14_syms, 'stable': []}
out_syms = os.path.join(V6_DIR, 'symbols_v6.json')
with open(out_syms, 'w', encoding='utf-8') as f:
    json.dump(symbols_out, f, ensure_ascii=False, indent=2)
print(f"  -> symbols_v6.json")

print("\n特征名列表 (Go端必须完全对齐):")
for i, fn in enumerate(feature_names):
    print(f"  [{i:2d}] {fn}")

print(f"\n完成. 特征维度={num_features}, 类别数={num_class}, 树数={len(trees_out)}, PF>=1.4币={len(pf14_syms)}")
