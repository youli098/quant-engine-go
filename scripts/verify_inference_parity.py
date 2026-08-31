# -*- coding: utf-8 -*-
"""
推理 parity 校验 (Python booster 权威 vs Go 生产代码 LoadMLEngine+Predict)
防止重训后模型格式/类别数/loader 改动导致静默 skew (如 2026-08-31 BLOCKED 树顺序 bug)。

用法:
  1. 本脚本生成固定样本 scripts/.inferparity_input.json
  2. 调用方需先 `go run ./cmd/inferparity` 产出 scripts/.inferparity_go.json
  3. 本脚本比对两者, 返回 (ok, maxdiff)

固定样本取自缓存末300根 (离线, 不依赖实时网络, cron 可跑)。
"""
import json, os, math, subprocess, sys
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_TXT = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')
MODEL_JSON = os.path.join(HERE, 'ml_v6_results', 'model_v6.json')
IN_JSON = os.path.join(HERE, '.inferparity_input.json')
GO_JSON = os.path.join(HERE, '.inferparity_go.json')

SYMS = ['BTC-USDT-SWAP', 'ETH-USDT-SWAP', 'SOL-USDT-SWAP', 'DOGE-USDT-SWAP', 'PEPE-USDT-SWAP']
TOL = 1e-4  # 允许浮点误差


def softmax(x):
    m = max(x)
    e = np.exp(x - m)
    return e / e.sum()


def platt_calibrate(probs, A, B):
    out = probs.copy()
    for i in range(len(probs)):
        p = probs[i]
        if 0 < p < 1:
            logit = math.log(p / (1 - p + 1e-10))
            out[i] = 1.0 / (1.0 + math.exp(-(A[i] * logit + B[i])))
    s = out.sum()
    if s > 0:
        out = out / s
    return out


def build_sample():
    d = json.load(open(CACHE, encoding='utf-8'))['candles']
    sample = {}
    for sym in SYMS:
        if sym not in d:
            continue
        c = d[sym]
        n = min(300, len(c['ts']))
        rows = [{'ts': int(c['ts'][i]), 'open': float(c['o'][i]), 'high': float(c['h'][i]),
                 'low': float(c['l'][i]), 'close': float(c['c'][i]), 'volume': float(c['v'][i])}
                for i in range(n)]
        sample[sym] = rows
    payload = {'model': MODEL_JSON, 'symbols': sample}
    json.dump(payload, open(IN_JSON, 'w'), ensure_ascii=False)
    return len(sample)


def python_authority():
    booster = lgb.Booster(model_file=MODEL_TXT)
    raw = json.load(open(MODEL_JSON, encoding='utf-8'))
    A = raw.get('platt_A', [1.0, 1.0, 1.0])
    B = raw.get('platt_B', [0.0, 0.0, 0.0])
    # 从缓存取同样样本
    d = json.load(open(CACHE, encoding='utf-8'))['candles']
    out = {}
    for sym in SYMS:
        if sym not in d:
            continue
        c = d[sym]
        n = min(300, len(c['ts']))
        # 取末行特征: 用 feat_align 对齐 Go ExtractMLFeatures (只用末根)
        from feat_align import extract_ml_features_aligned
        ts = np.array(c['ts'][:n], int); o = np.array(c['o'][:n], float)
        h = np.array(c['h'][:n], float); l = np.array(c['l'][:n], float)
        cl = np.array(c['c'][:n], float); v = np.array(c['v'][:n], float)
        f = extract_ml_features_aligned(ts, o, h, l, cl, v)
        if f is None:
            out[sym] = [0.0, 0.0, 0.0]
            continue
        feat = f[n - 1, :35]
        raw_scores = booster.predict([feat], raw_score=True)[0]  # 未 softmax 的 raw score, 对齐 Go predictTree 累加
        probs = softmax(raw_scores)
        calibrated = platt_calibrate(probs, A, B)
        out[sym] = [float(x) for x in calibrated]
    return out


def main():
    if not os.path.exists(CACHE):
        print('ERROR: 缓存缺失, 无法生成固定样本')
        return False, 1.0
    if not os.path.exists(MODEL_TXT):
        print('ERROR: model_v6_wf.txt 缺失')
        return False, 1.0

    n_sym = build_sample()
    print(f'[infer-parity] 生成 {n_sym} 币固定样本 -> {IN_JSON}')

    # 跑 Go inferparity (生产代码)
    env = dict(os.environ)
    env['PATH'] = env.get('PATH', '') + ':/c/Users/A/go/bin'
    r = subprocess.run('go run ./cmd/inferparity',
                       shell=True, capture_output=True, text=True, errors='replace',
                       cwd=os.path.dirname(HERE), env=env)
    if r.returncode != 0:
        print(f'ERROR: go run ./cmd/inferparity 失败:\n{r.stderr[-1500:]}')
        return False, 1.0
    if not os.path.exists(GO_JSON):
        print('ERROR: Go 未产出 .inferparity_go.json')
        return False, 1.0

    go_out = json.load(open(GO_JSON, encoding='utf-8'))
    py_out = python_authority()

    maxdiff = 0.0
    worst = ''
    for sym in py_out:
        if sym not in go_out:
            print(f'  WARN {sym}: Go 缺失')
            continue
        gp = go_out[sym]
        pp = py_out[sym]
        for i in range(3):
            diff = abs(gp[i] - pp[i])
            if diff > maxdiff:
                maxdiff = diff
                worst = f'{sym}[{i}] go={gp[i]:.4f} py={pp[i]:.4f}'

    ok = maxdiff < TOL
    print(f'[infer-parity] maxdiff={maxdiff:.4e} worst={worst} -> {"PASS" if ok else "FAIL"}')
    if not ok:
        print('  Go 推理与 Python booster 权威值偏差超阈值 -> 模型解码可能有误, 中止部署')
    return ok, maxdiff


if __name__ == '__main__':
    ok, md = main()
    sys.exit(0 if ok else 1)
