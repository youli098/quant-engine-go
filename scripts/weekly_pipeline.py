# -*- coding: utf-8 -*-
"""
每周重训全链路编排脚本
流程: 拉数据 → 对齐重训 → 导出Go模型 → 筛选 → 更新配置 → 编译

[2026-08-26 创建] 一键自动化, 供 hermes cron 调用
[2026-08-29 修正] Step2 改用 ml_train_aligned.py (Go feat_align 35维, 与实盘 ExtractMLFeatures 严格一致)
                  Step2.5 调用 export_v6_for_go.py 导出 model_v6.json + thresholds_go.json + smart_coins.json
                  Step5 跳过 update_smart_coins (已由 export 生成, 含 buy_pf/sell_pf, 避免覆盖)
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
    """从训练结果加载入选币"""
    if not os.path.exists(SYMS_FILE):
        print(f"❌ 未找到入选币文件: {SYMS_FILE}")
        return None
    with open(SYMS_FILE, encoding='utf-8') as f:
        d = json.load(f)
    pf14 = d.get('pf14', {})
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

    # 2. 对齐重训 (Go feat_align 35维, 与实盘 ExtractMLFeatures 严格一致)
    ok, out = run_cmd(
        f'{sys.executable} {os.path.join(HERE, "ml_train_aligned.py")}',
        "对齐重训(Go特征 35维)",
        timeout=600
    )
    report['steps'].append({'name': '对齐重训', 'ok': ok})
    if not ok:
        print("❌ 训练失败, 终止")
        return report

    # 2.5 导出 Go 模型 + 阈值 + 前端分类 (model_v6_wf.txt -> model_v6.json)
    ok, out = run_cmd(
        f'{sys.executable} {os.path.join(HERE, "export_v6_for_go.py")}',
        "导出 model_v6.json + thresholds_go.json + smart_coins.json",
        timeout=300
    )
    report['steps'].append({'name': '导出Go模型', 'ok': ok})
    if not ok:
        print("❌ 导出失败, 终止")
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

    # 5. smart_coins.json 已由 export_v6_for_go.py 生成 (含 buy_pf/sell_pf), 跳过避免覆盖
    print("\n[5] smart_coins.json 已由 export_v6_for_go.py 生成, 跳过")
    report['steps'].append({'name': '更新smart_coins', 'ok': True})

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
