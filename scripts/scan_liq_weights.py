#!/usr/bin/env python3
# 评分器因子权重网格扫描: 找 PF不降 且 评分器平仓数(信号量代理)可增可减的搭配
# 回测器已支持 env: W_PNL/W_DD/W_WICK/W_MOM/W_VOL/W_TIME/W_RECOVER/W_UNDER + X_LIQ_GATE
import subprocess, os, re, sys
from concurrent.futures import ThreadPoolExecutor

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
EXE = os.path.join(ROOT, "backtest_bt")

def run(env):
    last = None
    for _ in range(2):  # 重试1次(防并发缓存争用导致parse失败)
        p = subprocess.run([EXE], cwd=ROOT, env={**os.environ, **env}, capture_output=True, text=True, timeout=120)
        out = p.stdout
        lines = [l for l in out.splitlines() if "[全样本]" in l]
        if len(lines) < 2:
            last = None
            continue
        m = re.search(r"(\d+)笔 单笔均([\d.]+)% 胜率([\d.]+)% 盈亏比([\d.]+) 总([-\d.]+)% 最大回撤([\d.]+)%", lines[0])
        if not m:
            last = None
            continue
        n = int(m.group(1)); pf = float(m.group(4)); tot_ret = float(m.group(5)); dd = float(m.group(6))
        m2 = re.search(r"评分器(\d+)", lines[1])
        score_close = int(m2.group(1)) if m2 else 0
        m3 = re.search(r"做多([-\d.]+)%", lines[1])
        long_ret = float(m3.group(1)) if m3 else 0
        return dict(n=n, pf=pf, tot=tot_ret, dd=dd, score_close=score_close, long_ret=long_ret, env=env)
    return last

# 基准 (当前落地): W_UNDER=20, 其他默认
baseline = {"W_PNL":"25","W_DD":"25","W_WICK":"20","W_MOM":"15","W_VOL":"15","W_TIME":"0","W_RECOVER":"0","W_UNDER":"20","X_LIQ_GATE":"65"}

combos = []
for wt in ["0","10"]:
    for wu in ["20","30"]:
        for wm in ["15","25"]:
            e = dict(baseline); e["W_TIME"]=wt; e["W_UNDER"]=wu; e["W_MOM"]=wm
            combos.append(e)

print(f"扫描 {len(combos)} 组合...", flush=True)
results = []
with ThreadPoolExecutor(max_workers=1) as ex:
    futs = {ex.submit(run, e): e for e in combos}
    for i, f in enumerate(futs):
        r = f.result()
        if r:
            results.append(r)
        print(f"  {i+1}/{len(combos)} done", flush=True)

# 基准(已落地 W_UNDER=20, 手动验证值)
b = {'n':197, 'pf':1.88, 'tot':129.6, 'dd':22.0, 'score_close':141, 'long_ret':102.0, 'env':baseline}
print(f"\n=== 基准 (W_UNDER=20) ===")
print(f"  笔{b['n']} PF={b['pf']} 总={b['tot']}% 回撤={b['dd']}% 评分器平={b['score_close']} 做多={b['long_ret']}%")

# 筛选: PF不降(总收益>=基准-5%) 且 评分器平仓数 != 基准 (增减信号量)
thr_tot = b["tot"] - 5.0
print(f"\n=== PF不降(总>={thr_tot:.1f}%) 且 评分器平仓数≠{b['score_close']}(信号量变化) ===")
cands = [r for r in results if r["tot"] >= thr_tot and r["score_close"] != b["score_close"]]
cands.sort(key=lambda x: (-x["score_close"], -x["tot"]))
for r in cands[:25]:
    tag = "增信号" if r["score_close"] > b["score_close"] else "减信号"
    print(f"  {tag} score={r['score_close']:3d}(基{b['score_close']}) 总={r['tot']:6.1f}% PF={r['pf']:.2f} 回撤={r['dd']:4.1f}% 做多={r['long_ret']:5.1f}% | WT={r['env']['W_TIME']} WU={r['env']['W_UNDER']} WM={r['env']['W_MOM']}")

print(f"\n总候选 {len(cands)} 个")
print(f"\n=== 全部 {len(results)} 组合明细 ===")
for r in sorted(results, key=lambda x:-x["tot"]):
    print(f"  总={r['tot']:6.1f}% PF={r['pf']:.2f} 回撤={r['dd']:4.1f}% 评分器平={r['score_close']:3d} 做多={r['long_ret']:5.1f}% | WT={r['env']['W_TIME']} WU={r['env']['W_UNDER']} WM={r['env']['W_MOM']}")
