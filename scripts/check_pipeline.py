#!/usr/bin/env python3
"""全链路自检: 训练→导出→编译→验证"""
import json, os, sys, subprocess, ast

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SCRIPTS = os.path.join(ROOT, 'scripts')
V6_DIR = os.path.join(SCRIPTS, 'ml_v6_results')
FRONTEND = os.path.join(ROOT, 'frontend')

def check(name, ok, msg=''):
    status = '✅' if ok else '❌'
    print(f'[{status}] {name}' + (f': {msg}' if msg else ''))
    return ok

def main():
    print('='*60)
    print('ML训练管道全链路自检 v2')
    print('='*60)
    all_ok = True

    # 1. 训练脚本语法
    train_py = os.path.join(SCRIPTS, 'ml_train_aligned.py')
    try:
        with open(train_py) as f:
            ast.parse(f.read())
        check('训练脚本语法', True)
    except SyntaxError as e:
        check('训练脚本语法', False, str(e))
        all_ok = False

    # 2. 关键参数检查
    with open(train_py) as f:
        src = f.read()
    checks = [
        ('MIN_EDGE=0.50', 'MIN_EDGE = 0.50' in src),
        ('动态SL/TP', 'dynamic_params_atr' in src),
        ('方向平衡', 'direction_stats' in src),
        ('Platt校准集', 'val_probs_calib' in src),
        ('过采样平衡', '过采样' in src or 'balance' in src.lower()),
    ]
    for name, ok in checks:
        check(name, ok)
        if not ok: all_ok = False

    # 3. Export脚本检查
    export_py = os.path.join(SCRIPTS, 'export_v6_for_go.py')
    with open(export_py) as f:
        src = f.read()
    check('Export Platt拟合', "platt_A" in src and "platt_B" in src)

    # 4. Go端校准检查
    ml_engine_go = os.path.join(ROOT, 'signal', 'ml_engine.go')
    with open(ml_engine_go) as f:
        go_src = f.read()
    go_checks = [
        ('Go plattA字段', 'plattA []float64' in go_src or 'plattA' in go_src),
        ('Go plattB字段', 'plattB []float64' in go_src or 'plattB' in go_src),
        ('Go Predict校准', 'Platt' in go_src and 'calibrat' in go_src.lower()),
    ]
    for name, ok in go_checks:
        check(name, ok)
        if not ok: all_ok = False

    # 5. f[31]修复检查 (Python + Go)
    feat_align_py = os.path.join(SCRIPTS, 'feat_align.py')
    with open(feat_align_py) as f:
        feat_src = f.read()
    check('Python f[31]修复', 'atr_24h_mean' in feat_src or 'atrMean' in feat_src or 'atr_mean' in feat_src)
    ml_feature_go = os.path.join(ROOT, 'signal', 'ml_feature.go')
    with open(ml_feature_go) as f:
        feat_go_src = f.read()
    check('Go f[31]修复', 'atrSum' in feat_go_src or 'atrMean' in feat_go_src)

    # 6. 输出文件检查
    expected_files = [
        os.path.join(V6_DIR, 'symbols_v6_full.json'),
        os.path.join(V6_DIR, 'thresholds_v6.json'),
        os.path.join(V6_DIR, 'thresholds_go.json'),
        os.path.join(V6_DIR, 'model_v6_wf.txt'),
        os.path.join(V6_DIR, 'val_probs_calib.npz'),
    ]
    for fp in expected_files:
        check(f'输出文件 {os.path.basename(fp)}', os.path.exists(fp))

    # 7. 编译Go
    print('\n[编译Go] go build -o quant-engine-go.exe .')
    r = subprocess.run(['go', 'build', '-o', 'quant-engine-go.exe', '.'],
                       cwd=ROOT, capture_output=True, text=True, timeout=120)
    check('Go编译', r.returncode == 0, r.stderr[:200] if r.returncode != 0 else 'OK')

    # 8. smart_coins.json 与 config.json 一致性
    smart_coins = os.path.join(FRONTEND, 'smart_coins.json')
    config_json = os.path.join(ROOT, 'config.json')
    if os.path.exists(smart_coins) and os.path.exists(config_json):
        sc = json.load(open(smart_coins, encoding='utf-8'))
        cfg = json.load(open(config_json, encoding='utf-8'))
        sc_count = len(sc.get('ml_pf14', {}))
        cfg_count = len(cfg.get('symbols', []))
        check(f'smart_coins({sc_count}) vs config({cfg_count})', abs(sc_count - cfg_count) <= 10,
              f'diff={abs(sc_count-cfg_count)}')

    # 9. 方向平衡报告
    symbols_v6 = os.path.join(V6_DIR, 'symbols_v6_full.json')
    if os.path.exists(symbols_v6):
        data = json.load(open(symbols_v6, encoding='utf-8')).get('pf14', {})
        buy_t = sum(v.get('buy_t', 0) for v in data.values())
        sell_t = sum(v.get('sell_t', 0) for v in data.values())
        ratio = buy_t / max(sell_t, 1)
        check(f'方向平衡 buy={buy_t} sell={sell_t} ratio={ratio:.2f}', 0.5 <= ratio <= 2.0)

    print('='*60)
    if all_ok:
        print('✅ 全链路自检通过')
        return 0
    else:
        print('❌ 全链路自检失败')
        return 1

if __name__ == '__main__':
    sys.exit(main())
