# -*- coding: utf-8 -*-
# P0 周训练流水线 — 完整脚本
# 执行: cd C:\Users\A\Desktop\text\quant-engine-go && python scripts\cron_weekly.py
import subprocess, json, sys, os, time

BASE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
os.chdir(BASE)

def run(cmd, timeout=None):
    """运行命令，返回(returncode, stdout)"""
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True, timeout=timeout)
    return r.returncode, r.stdout + r.stderr

def check_big_files():
    """检查暂存区是否有>5MB的文件"""
    code, out = run("git diff --cached --name-only")
    if code != 0:
        return True, f"git diff失败: {out}"
    
    big = []
    for f in out.strip().split("\n"):
        if not f:
            continue
        path = os.path.join(BASE, f)
        if os.path.exists(path):
            size = os.path.getsize(path)
            if size > 5 * 1024 * 1024:
                big.append(f"{size/1024/1024:.1f}MB {f}")
    
    if big:
        return False, "大文件:\n" + "\n".join(big)
    return True, "OK"

def main():
    print("="*60)
    print("P0 周训练流水线")
    print("="*60)
    
    # [1] 拉数据(后台)
    print("\n[1] 拉取60天5m K线...")
    log_path = os.path.join(BASE, "scripts", "_fetch.log")
    proc = subprocess.Popen(
        "cd scripts && python fetch_5m_big.py",
        stdout=open(log_path, "w"), stderr=subprocess.STDOUT, shell=True
    )
    
    # 等待完成（最多120分钟）
    cache = os.path.join(BASE, "scripts", ".cache_5m_60d.json")
    for i in range(720):  # 720 * 10s = 120min
        if proc.poll() is not None:
            break
        if os.path.exists(cache) and os.path.getsize(cache) > 100 * 1024 * 1024:
            # 文件存在且>100MB，等5分钟让fetch收尾
            time.sleep(300)
            break
        time.sleep(10)
    
    if proc.poll() is None:
        print(f"  fetch仍在运行(>120min)，继续...")
    else:
        print(f"  fetch完成，返回码: {proc.returncode}")
    
    if not os.path.exists(cache) or os.path.getsize(cache) < 100 * 1024 * 1024:
        print(f"ERROR: 缓存文件异常")
        return False
    
    print(f"  缓存大小: {os.path.getsize(cache)/1024/1024:.1f}MB")
    
    # [2] 训练
    print("\n[2] 训练P0...")
    code, out = run("cd ml_optimizations/p0_adaptive_labels && python ml_p0_train.py", timeout=1800)
    print(out[-500:])
    if code != 0:
        print("ERROR: 训练失败")
        return False
    
    results_path = "ml_optimizations/p0_adaptive_labels/results_p0.json"
    if not os.path.exists(results_path):
        print("ERROR: 无results_p0.json")
        return False
    
    results = json.load(open(results_path))
    
    # [3] 回测验证
    print(f"\n[3] 回测验证: PF={results['oos_pf']:.3f}")
    if results['oos_pf'] < 1.4:
        print(f"ERROR: PF={results['oos_pf']:.3f} < 1.4")
        return False
    print(f"  PF={results['oos_pf']:.3f} OK, WR={results['oos_wr']:.1f}%, 币={results['coins_passed']}")
    
    # [4] 类别平衡检查
    print("\n[4] 类别平衡检查...")
    dist = results['class_distribution']
    total = sum(dist.values())
    for cls, cnt in dist.items():
        pct = cnt/total*100
        if pct < 15 or pct > 70:
            print(f"ERROR: {cls}={pct:.1f}% 失衡")
            return False
    
    full_path = "ml_optimizations/p0_adaptive_labels/symbols_p0_full.json"
    full = json.load(open(full_path))
    buy = sum(1 for s in full['pf14'].values() if s['wr'] >= 50)
    sell = len(full['pf14']) - buy
    ratio = buy / len(full['pf14']) * 100
    if ratio < 35 or ratio > 65:
        print(f"ERROR: 多空失衡 buy={ratio:.1f}% sell={100-ratio:.1f}%")
        return False
    print(f"  多空: buy倾向{buy}({ratio:.0f}%) sell倾向{sell}({100-ratio:.0f}%) OK")
    
    # [5] 部署
    print("\n[5] 部署到生产...")
    run("cp ml_optimizations/p0_adaptive_labels/model_p0.txt scripts/ml_v6_results/model_v6.txt")
    run("cp ml_optimizations/p0_adaptive_labels/thresholds_p0.json scripts/ml_v6_results/thresholds_go.json")
    run("cp ml_optimizations/p0_adaptive_labels/symbols_p0_full.json scripts/ml_v6_results/symbols_v6_full.json")
    
    # 生成symbols_v6.json (数组)
    syms = sorted(full['pf14'].keys())
    json.dump({"pf14": syms}, open("scripts/ml_v6_results/symbols_v6.json", "w"), indent=2)
    print(f"  已部署: {len(syms)}币")
    
    # [6] 更新前端
    print("\n[6] 更新前端...")
    coins = []
    for sym, info in sorted(full['pf14'].items(), key=lambda x: -x[1].get('pf',0)):
        coins.append({
            'symbol': sym, 'pf': info.get('pf',0), 'trades': info.get('t',0),
            'wr': info.get('wr',0), 'buy_pf':0, 'buy_t':0, 'sell_pf':0, 'sell_t':0
        })
    smart = json.load(open("frontend/smart_coins.json"))
    smart['categories']['ml_pf14'] = {
        'label': 'ML PF≥1.4 (P0自适应horizon)',
        'desc': f'P0 OOS PF={results["oos_pf"]:.3f} 共{len(coins)}币',
        'count': len(coins), 'coins': coins
    }
    smart['version'] = 'p0-adaptive-horizon'
    smart['model'] = 'model_p0.txt'
    json.dump(smart, open("frontend/smart_coins.json", "w"), ensure_ascii=False, indent=2)
    print(f"  已更新: {len(coins)}币")
    
    # [7] 编译
    print("\n[7] 编译...")
    code, out = run("go build -o quant-engine-go.exe .", timeout=120)
    if code != 0:
        print(f"ERROR: 编译失败\n{out}")
        return False
    print("  编译OK")
    
    # [8] 回归
    print("\n[8] 回归测试...")
    checks = [
        ("model_v6.json", lambda d: d.get('feature_count')==35 and d.get('num_class')==3),
        ("symbols_v6.json", lambda d: len(d.get('pf14',[]))>0),
        # [2026-09-03] 原为 ==0.5 硬编码, 阈值一调就误报失败; 改为区间合理性检查
        ("thresholds_go.json", lambda d: 0.3 <= d.get('global',{}).get('long',0) <= 0.8),
        ("smart_coins.json", lambda d: d['categories']['ml_pf14']['count']>0),
    ]
    for fname, check in checks:
        try:
            data = json.load(open(fname))
            if not check(data):
                print(f"ERROR: {fname} 回归失败")
                return False
        except Exception as e:
            print(f"ERROR: {fname} {e}")
            return False
    print("  全部通过")
    
    # [9] git
    print("\n[9] Git提交...")
    tag = time.strftime("v1.53.%Y%m%d")
    run("git add frontend/smart_coins.json scripts/ml_v6_results/symbols_v6.json scripts/ml_v6_results/symbols_v6_full.json scripts/ml_v6_results/thresholds_go.json ml_optimizations/p0_adaptive_labels/ml_p0_train.py")
    run(f'git commit -m "cron: P0 retrain PF={results["oos_pf"]:.3f} {len(syms)}coins"')
    run(f'git tag -a {tag} -m "P0 weekly"')
    print(f"  tag: {tag}")
    
    # [10] push
    print("\n[10] Push...")
    ok, msg = check_big_files()
    if not ok:
        print(f"  跳过push: {msg}")
    else:
        run("git push origin main --tags", timeout=60)
        print("  push完成")
    
    print("\n" + "="*60)
    print("P0 周训练完成")
    print(f"  PF={results['oos_pf']:.3f}, WR={results['oos_wr']:.1f}%")
    print(f"  入选币: {len(syms)}, 日均: {results['oos_trades']/10:.0f}笔")
    print("="*60)
    return True

if __name__ == "__main__":
    success = main()
    sys.exit(0 if success else 1)
