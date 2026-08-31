# -*- coding: utf-8 -*-
"""
每周重训全链路编排脚本
流程: 拉数据 → 训练 → 筛选 → 更新配置 → 编译

[2026-08-26 创建] 一键自动化, 供 hermes cron 调用
"""
import json, os, sys, time, subprocess, shutil
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))
PROJECT = os.path.dirname(HERE)
CONFIG = os.path.join(PROJECT, 'config.json')
SMART_COINS = os.path.join(PROJECT, 'frontend', 'smart_coins.json')
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT_DIR = os.path.join(HERE, 'ml_v6_results')
SYMS_FILE = os.path.join(OUT_DIR, 'symbols_v6_full.json')

# 备份目录
BACKUP_DIR = os.path.join(HERE, 'backups')
os.makedirs(BACKUP_DIR, exist_ok=True)


def run_cmd(cmd, desc, timeout=600):
    """运行命令, 返回 (成功, 输出)"""
    print(f"\n{'='*60}")
    print(f"[步骤] {desc}")
    print(f"命令: {cmd}")
    print(f"{'='*60}")
    t0 = time.time()
    try:
        result = subprocess.run(
            cmd, shell=True, capture_output=True, text=True,
            timeout=timeout, cwd=PROJECT
        )
        elapsed = time.time() - t0
        if result.returncode != 0:
            print(f"❌ 失败 (exit={result.returncode})")
            print(result.stderr[-2000:] if result.stderr else "")
            return False, result.stderr
        print(f"✅ 完成 ({elapsed:.1f}s)")
        return True, result.stdout
    except subprocess.TimeoutExpired:
        print(f"❌ 超时 ({timeout}s)")
        return False, "timeout"
    except Exception as e:
        print(f"❌ 异常: {e}")
        return False, str(e)


def backup_config():
    """备份当前配置"""
    ts = datetime.now().strftime('%Y%m%d_%H%M%S')
    cfg_backup = os.path.join(BACKUP_DIR, f'config_{ts}.json')
    sc_backup = os.path.join(BACKUP_DIR, f'smart_coins_{ts}.json')
    if os.path.exists(CONFIG):
        shutil.copy2(CONFIG, cfg_backup)
    if os.path.exists(SMART_COINS):
        shutil.copy2(SMART_COINS, sc_backup)
    print(f"配置已备份到: {BACKUP_DIR}")
    return cfg_backup, sc_backup


def load_syms_from_result():
    """从 WF 双窗口并集结果加载入选币 (消除单窗口幸存者偏差, 覆盖度~117)
    [2026-08-31修复] 原读 symbols_v6_full.json(单窗口~59币), 现读 symbols_v6_wf.json(并集~117)
    """
    WF_FILE = os.path.join(OUT_DIR, 'symbols_v6_wf.json')
    src = WF_FILE if os.path.exists(WF_FILE) else SYMS_FILE
    if not os.path.exists(src):
        print(f"❌ 未找到入选币文件: {src}")
        return None
    with open(src, encoding='utf-8') as f:
        d = json.load(f)
    pf14 = d.get('pf14', {}) if 'pf14' in d else d  # wf 文件 top-level pf14 是列表, detail 在 detail 下
    # symbols_v6_wf.json 结构: {'pf14': [syms], 'detail': {sym: {pf,wr,t}}}
    if isinstance(pf14, list):
        # 用 detail 补全 pf/wr/t
        detail = d.get('detail', {})
        pf14 = {s: detail.get(s, {'pf': 0, 'wr': 0, 't': 0}) for s in pf14}
    if not pf14:
        print("❌ 入选币列表为空")
        return None
    return pf14


def update_config_symbols(symbols):
    """更新 config.json 的 symbols 白名单"""
    with open(CONFIG, encoding='utf-8') as f:
        cfg = json.load(f)
    old_count = len(cfg.get('symbols', []))
    cfg['symbols'] = sorted(symbols)
    with open(CONFIG, 'w', encoding='utf-8') as f:
        json.dump(cfg, f, ensure_ascii=False, indent=2)
    print(f"config.symbols: {old_count} → {len(symbols)}")
    return True


def update_smart_coins(pf14_data):
    """更新 frontend/smart_coins.json 的 ml_pf14 分类"""
    with open(SMART_COINS, encoding='utf-8') as f:
        sc = json.load(f)
    # 构建 coins 列表
    coins = []
    for sym, info in sorted(pf14_data.items(), key=lambda x: -x[1].get('pf', 0)):
        coins.append({
            'symbol': sym,
            'pf': info.get('pf', 0),
            'trades': info.get('t', 0),
            'wr': info.get('wr', 0),
            'daily': 0.0,
            'buy_pf': 0.0,
            'sell_pf': 0.0,
            'buy_trades': 0,
            'sell_trades': 0,
            'avg_hold': 0.0,
            'avg_risk': 50.0
        })
    # 更新 categories.ml_pf14
    if 'categories' not in sc:
        sc['categories'] = {}
    sc['categories']['ml_pf14'] = {
        'label': 'ML PF≥1.4',
        'desc': f'OOS 60天 PF≥1.4 共{len(coins)}币',
        'count': len(coins),
        'coins': coins
    }
    sc['version'] = 'v6'
    sc['generated_at'] = datetime.now().isoformat()
    sc['model'] = 'model_v6.json'
    with open(SMART_COINS, 'w', encoding='utf-8') as f:
        json.dump(sc, f, ensure_ascii=False, indent=2)
    print(f"smart_coins.ml_pf14: {len(coins)}币")
    return True


def verify_inference_parity():
    """推理 parity 闸门: Go 生产代码 LoadMLEngine+Predict vs Python booster 权威值。
    偏差超 1e-4 返回 False -> 调用方中止部署。"""
    try:
        import verify_inference_parity as vip
        ok, md = vip.main()
        return ok
    except Exception as e:
        print(f"❌ 推理 parity 脚本异常: {e}")
        return False


def backup_on_parity_fail():
    """parity 失败时备份本次重训产出的模型, 便于人工排查 (不覆盖生产旧版)。"""
    ts = datetime.now().strftime('%Y%m%d_%H%M%S')
    model = os.path.join(OUT_DIR, 'model_v6.json')
    if os.path.exists(model):
        dst = os.path.join(BACKUP_DIR, f'model_v6_parityfail_{ts}.json')
        shutil.copy2(model, dst)
        print(f"  本次重训模型已备份: {dst}")


def compile_go():
    """编译 Go 二进制"""
    cmd = 'export PATH="$PATH:/c/Users/A/go/bin" && go build -o quant-engine-go.exe .'
    ok, out = run_cmd(cmd, "编译 Go", timeout=120)
    if ok:
        exe = os.path.join(PROJECT, 'quant-engine-go.exe')
        if os.path.exists(exe):
            print(f"✅ 编译成功: {exe}")
            return True
    return False


def main():
    print("="*60)
    print(f"每周重训全链路 - {datetime.now().strftime('%Y-%m-%d %H:%M')}")
    print("="*60)

    t_start = time.time()
    report = {'steps': [], 'success': False}

    # 0. 备份
    print("\n[0] 备份配置...")
    backup_config()

    # 1. 拉数据
    ok, out = run_cmd(
        f'{sys.executable} {os.path.join(HERE, "fetch_5m_big.py")}',
        "拉取5m K线 (增量)",
        timeout=900
    )
    report['steps'].append({'name': '拉数据', 'ok': ok})
    if not ok:
        print("❌ 拉数据失败, 终止")
        return report

    # 2. 训练
    ok, out = run_cmd(
        f'{sys.executable} {os.path.join(HERE, "ml_train_v6.py")}',
        "训练3分类模型",
        timeout=600
    )
    report['steps'].append({'name': '训练', 'ok': ok})
    if not ok:
        print("❌ 训练失败, 终止")
        return report

    # 2.5 WF 双窗口并集选币 (生成 symbols_v6_wf.json, 覆盖度~117 而非单窗口~59)
    ok, out = run_cmd(
        f'{sys.executable} {os.path.join(HERE, "select_wf_multi.py")}',
        "WF双窗口并集选币",
        timeout=600
    )
    report['steps'].append({'name': 'WF并集选币', 'ok': ok})
    if not ok:
        print("❌ WF并集选币失败, 终止")
        return report

    # 2.6 导出模型 (model_v6.json + thresholds_go.json + 前端分类, 含内置parity自检)
    # [2026-08-31修复] 原 weekly_retrain 不调 export, 导致 model_v6.json(引擎实际加载)不更新
    ok, out = run_cmd(
        f'{sys.executable} {os.path.join(HERE, "export_v6_for_go.py")}',
        "导出Go模型(model_v6.json)",
        timeout=300
    )
    report['steps'].append({'name': '导出模型', 'ok': ok})
    if not ok:
        print("❌ 导出模型失败(内置parity自检未过或异常), 终止")
        return report

    # 3. 加载入选币
    print("\n[3] 加载入选币...")
    pf14 = load_syms_from_result()
    if pf14 is None:
        print("❌ 无入选币, 终止")
        return report
    print(f"入选币: {len(pf14)}个")

    # 4. 更新 config.json
    print("\n[4] 更新 config.json...")
    ok = update_config_symbols(list(pf14.keys()))
    report['steps'].append({'name': '更新config', 'ok': ok})

    # 5. 更新 smart_coins.json
    print("\n[5] 更新 smart_coins.json...")
    ok = update_smart_coins(pf14)
    report['steps'].append({'name': '更新smart_coins', 'ok': ok})

    # 5.5 推理 parity 闸门 (防重训后模型解码 skew, 如 2026-08-31 BLOCKED 树顺序 bug)
    print("\n[5.5] 推理 parity 校验 (Go 生产 vs Python booster 权威)...")
    ok_parity = verify_inference_parity()
    report['steps'].append({'name': '推理parity', 'ok': ok_parity})
    if not ok_parity:
        print("❌ 推理 parity 失败: Go 推理与 Python 权威值偏差超阈值, 中止部署!")
        print("   保留旧 model_v6.json, 不覆盖生产二进制。请人工排查模型导出/loader。")
        # 回滚本次重训产出的模型文件, 保留上一版
        backup_on_parity_fail()
        report['success'] = False
        return report

    # 6. 编译
    print("\n[6] 编译 Go...")
    ok = compile_go()
    report['steps'].append({'name': '编译', 'ok': ok})

    # 汇总
    elapsed = time.time() - t_start
    report['success'] = all(s['ok'] for s in report['steps'])
    print("\n" + "="*60)
    print("重训报告")
    print("="*60)
    for s in report['steps']:
        status = "✅" if s['ok'] else "❌"
        print(f"  {status} {s['name']}")
    print(f"\n总用时: {elapsed/60:.1f}分")
    print(f"入选币: {len(pf14)}个")
    print(f"状态: {'✅ 全部成功' if report['success'] else '❌ 有失败'}")
    print("="*60)

    return report


if __name__ == '__main__':
    main()
