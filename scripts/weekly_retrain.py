# -*- coding: utf-8 -*-
"""Weekly retrain pipeline (v7.1 版, 适配 ml_train_v6.py + tb标签 + v1.55.1)

流程:
  1. 备份当前模型 (backup_weekly_YYYYMMDD/)
  2. 拉取60天5m K线 (fetch_5m_big.py 增量, 后台跑)
  3. 重训 (ml_train_v6.py: tb标签 + 自举conf + 不对称障碍; 内部OOS筛PF>=1.4)
  4. 特征 parity (check_feature_parity.py + go cmd/featparity)
  5. 推理 parity (verify_inference_parity.py)
  6. 导出 (model_v6.txt -> model_v6_wf.txt -> export_v6_for_go.py -> model_v6.json)
  7. 前端+白名单 (apply_retrain_outputs.py: PF>=1.4 -> smart_coins.json ml_pf14 + config.json)
  8. 编译 + 回归测试 (go build + go test)
  9. git commit + tag + push (push失败不致命)
  10. 输出汇总报告

用法: python scripts/weekly_retrain.py
退出码: 0=成功 1=失败(保留旧模型, 需人工介入)
"""
import subprocess, json, sys, os, time, shutil, glob
from datetime import datetime

BASE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
V6 = os.path.join(BASE, 'scripts', 'ml_v6_results')
SCRIPTS = os.path.join(BASE, 'scripts')
GO = 'C:/Users/A/go/bin/go.exe'           # go 不在 PATH
PY = sys.executable                         # 当前 python
# 统一用带 go PATH 的环境跑子命令
ENV = dict(os.environ)
ENV['PATH'] = 'C:/Users/A/go/bin;' + ENV.get('PATH', '')

TAG_DATE = datetime.now().strftime('%Y%m%d')


def run(cmd, timeout=3600, cwd=None):
    """运行命令(带go PATH), 返回 (returncode, stdout+stderr)"""
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True,
                       timeout=timeout, cwd=cwd or BASE, env=ENV)
    return r.returncode, (r.stdout or '') + (r.stderr or '')


def step(n, name):
    print(f"\n{'='*60}\n[{n}] {name}\n{'='*60}", flush=True)


def backup_current():
    """备份当前生产模型, 失败可回滚"""
    dst = os.path.join(V6, f'backup_weekly_{TAG_DATE}')
    if os.path.exists(dst):
        print(f"  备份已存在: {dst}, 跳过")
        return True
    os.makedirs(dst, exist_ok=True)
    ok = True
    for f in ['model_v6.json', 'model_v6.txt', 'model_v6_wf.txt',
              'thresholds_go.json', 'symbols_v6.json', 'symbols_v6_full.json',
              'val_probs_calib.npz']:
        src = os.path.join(V6, f)
        if os.path.exists(src):
            shutil.copy2(src, os.path.join(dst, f))
    print(f"  ✓ 备份 -> {dst}")
    return ok


def fetch_data():
    """增量拉取60天5m, 等待完成; 校验缓存新鲜度(最后K线<2h前)"""
    log = os.path.join(SCRIPTS, '_weekly_fetch.log')
    proc = subprocess.Popen(
        f'"{sys.executable}" fetch_5m_big.py',
        cwd=SCRIPTS, shell=True, env=ENV,
        stdout=open(log, 'w'), stderr=subprocess.STDOUT)
    cache = os.path.join(SCRIPTS, '.cache_5m_60d.json')
    deadline = time.time() + 60 * 60  # 60min: 增量~10min, 首次全量~50min
    while time.time() < deadline:
        if proc.poll() is not None:
            break
        time.sleep(15)
    if proc.poll() is None:
        proc.kill()
        print("  ⚠️ fetch 超60min被终止, 用现有缓存继续")
    else:
        print(f"  fetch 完成, returncode={proc.returncode} (详见 _weekly_fetch.log)")
    if not os.path.exists(cache):
        print("  ERROR: 无缓存文件")
        return False
    sz = os.path.getsize(cache) / 1024 / 1024
    print(f"  缓存 {sz:.0f}MB")
    if sz < 100:
        print("  ERROR: 缓存 <100MB")
        return False
    # 新鲜度校验: BTC 最后 K 线应 < 2h 前 (5m K线, 最多滞后1根)
    try:
        import time as _t
        d = json.load(open(cache, encoding='utf-8'))
        btc_ts = d['candles']['BTC-USDT-SWAP']['ts'][-1]
        lag_h = (_t.time() - btc_ts / 1000) / 3600
        print(f"  缓存新鲜度: BTC 最后K线滞后 {lag_h:.1f}h")
        if lag_h > 6:
            print("  ⚠️ 缓存滞后>6h (可能fetch没追上或OKX限流), 继续但结果可能偏旧")
    except Exception as ex:
        print(f"  ⚠️ 新鲜度校验失败: {ex}")
    return True


def parity_features():
    """特征 parity: 生成input -> go计算 -> python比对"""
    c1, o1 = run(f'"{PY}" scripts/check_feature_parity.py')
    c2, o2 = run(f'"{GO}" run ./cmd/featparity', cwd=BASE)
    c3, o3 = run(f'"{PY}" scripts/check_feature_parity.py')
    ok = 'PARITY OK' in o3 or 'PASS' in o3
    tail = [l for l in o3.splitlines() if 'maxdiff' in l or 'PARITY' in l or 'PASS' in l]
    print('  ' + ('\n  '.join(tail[-3:]) if tail else o3[-200:]))
    return ok


def parity_inference():
    c, o = run(f'"{PY}" scripts/verify_inference_parity.py')
    tail = [l for l in o.splitlines() if 'PASS' in l or 'maxdiff' in l or 'ERROR' in l]
    print('  ' + ('\n  '.join(tail[-2:]) if tail else o[-200:]))
    return 'PASS' in o


def oos_result():
    """从训练日志/自检读 OOS 汇总 (训练脚本已打印, 我们转储后解析)"""
    # apply_retrain_outputs 会报入选币数; symbols_v6.json 有最终列表
    syms = json.load(open(os.path.join(V6, 'symbols_v6.json'), encoding='utf-8'))['pf14']
    return len(syms)


def main():
    t0 = time.time()
    print("=" * 60)
    print(f"Weekly Retrain v7.1  {datetime.now().isoformat()}")
    print("=" * 60, flush=True)

    step(1, '备份当前模型')
    backup_current()

    step(2, '拉取 60天 5m K线 (增量)')
    if not fetch_data():
        return False

    # [2026-09-03] 41维: 刷新 1H/4H 缓存 (多周期特征 f[35..40] 依赖)。
    # ml_train_v6.py 有硬校验: 1H/4H 缺失或过期>72h 会中止重训(拒绝假41维模型)。
    step(2.5, '刷新 1H/4H 缓存 (fetch_1h_4h.py)')
    c, o = run(f'"{sys.executable}" scripts/fetch_1h_4h.py', timeout=1800)
    if c != 0:
        print(f"  ⚠️ 1H/4H 缓存刷新失败 rc={c}; 若现有缓存已过期>72h, 训练步骤将中止(硬校验)")
    for l in o.splitlines():
        if '最新bar距今' in l or '警告' in l:
            print('  ' + l.strip()[:110])

    step(3, '重训 ml_train_v6.py (tb标签+自举+不对称障碍)')
    c, o = run(f'"{PY}" scripts/ml_train_v6.py', timeout=3600)
    # 打印关键行
    for kw in ['训练集:', '类别:', 'Early stopping', 'OOS结果', '入选币聚合',
               '树数量', 'PF=', 'ERROR', '自检']:
        for l in o.splitlines():
            if kw in l:
                print('  ' + l.strip()[:110])
                break
    if c != 0:
        print(f"  ERROR: 训练失败 rc={c}")
        print(o[-500:])
        return False
    if '入选币聚合' not in o and 'PF=' not in o:
        print("  ERROR: 未找到OOS聚合结果")
        return False

    step(4, '特征 parity')
    if not parity_features():
        print('  ERROR: 特征 parity 失败 (Python/Go特征不一致, 禁止部署)')
        return False

    step(5, '推理 parity')
    if not parity_inference():
        print('  ERROR: 推理 parity 失败 (Go加载模型不一致, 禁止部署)')
        return False

    step(6, '导出 model_v6.json (txt -> wf -> json)')
    shutil.copy2(os.path.join(V6, 'model_v6.txt'), os.path.join(V6, 'model_v6_wf.txt'))
    c, o = run(f'"{PY}" scripts/export_v6_for_go.py')
    tail = [l for l in o.splitlines() if '完成' in l or 'ERROR' in l]
    print('  ' + ('\n  '.join(tail[-2:]) if tail else o[-200:]))
    if c != 0:
        return False

    step(7, '筛选 PF>=1.4 -> 前端 smart_coins.json + config 白名单')
    c, o = run(f'"{PY}" scripts/apply_retrain_outputs.py')
    for l in o.splitlines():
        if '入选' in l or '✓' in l or 'ERROR' in l:
            print('  ' + l.strip())
    if c != 0:
        return False

    step(8, '编译 + 回归测试')
    # 引擎24h在跑, exe被Windows锁定不能直接覆盖 → 先编 .new 再替换
    c, o = run(f'"{GO}" build -o quant-engine-go.exe.new .')
    if c != 0:
        print(f"  ERROR: 编译失败\n{o[-300:]}")
        return False
    print('  ✓ go build (quant-engine-go.exe.new) OK')
    try:
        os.replace(os.path.join(BASE, 'quant-engine-go.exe.new'),
                   os.path.join(BASE, 'quant-engine-go.exe'))
        print('  ✓ 已替换 quant-engine-go.exe (引擎未运行)')
    except PermissionError:
        print('  ⚠️ 引擎正在运行, exe 被锁定 → 新 exe 保留为 quant-engine-go.exe.new')
        print('     ⚠️ 重启引擎前必须手动替换: replace quant-engine-go.exe.new -> quant-engine-go.exe')
    c, o = run(f'"{GO}" test ./signal/ ./trade/ -count=1')
    print('  ' + ('  ✓ tests OK' if c == 0 else f'  ⚠️ tests: {o[-300:]}'))

    n_coins = oos_result()
    step(9, 'git commit + tag + push')
    tag = f'v1.55.{TAG_DATE}'  # 训练周 tag
    # 训练脚本可能已改 model 文件(被ignore), commit 代码+币表+阈值
    files = ' '.join([
        'scripts/ml_train_v6.py', 'scripts/feat_align.py', 'signal/ml_feature.go',
        'frontend/smart_coins.json',
        'scripts/ml_v6_results/symbols_v6.json',
        'scripts/ml_v6_results/symbols_v6_full.json',
        'scripts/ml_v6_results/thresholds_go.json',
        'scripts/ml_v6_results/val_probs_calib.npz',
    ])
    run(f'git add {files}')
    c, o = run(f'git commit -m "cron: weekly retrain v7.1 {n_coins}coins (auto)"')
    print('  commit: ' + ('OK' if c == 0 else o[-200:]))
    run(f'git tag {tag} 2>nul || git tag {tag}')
    c, o = run('git push origin main', timeout=120)
    print('  push: ' + ('OK' if c == 0 else f'⚠️ {o[-150:]} (手动推)'))
    c, o = run(f'git push origin {tag}', timeout=60)
    print('  push tag: ' + ('OK' if c == 0 else '⚠️ 跳过(手动推)'))

    step(10, '汇总')
    print(f"  入选币(PF>=1.4): {n_coins}")
    print(f"  总耗时: {(time.time()-t0)/60:.1f} min")
    print(f"  下一步: 重启 quant-engine-go.exe 加载新模型")
    return True


if __name__ == '__main__':
    ok = main()
    sys.exit(0 if ok else 1)
