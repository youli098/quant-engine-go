#!/usr/bin/env python3
# 完整因子网格扫描: 每个组合输出 做多PF/做空PF/总PF + 评分器平仓数(信号量) + 止损笔数
# 回测器env: W_PNL/W_DD/W_WICK/W_MOM/W_VOL/W_TIME/W_RECOVER/W_UNDER + X_LIQ_GATE
import subprocess, os, re
from concurrent.futures import ThreadPoolExecutor

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
EXE = os.path.join(ROOT, "backtest_bt")

def run(env):
    for _ in range(2):
        p = subprocess.run([EXE], cwd=ROOT, env={**os.environ, **env}, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=120)
        out = p.stdout
        lines = [l for l in out.splitlines() if "[全样本]" in l]
        if len(lines) < 2:
            continue
        m = re.search(r"(\d+)笔 单笔均([\d.]+)% 胜率([\d.]+)% 盈亏比([\d.]+) 总([-\d.]+)% 最大回撤([\d.]+)%", lines[0])
        if not m:
            continue
        n = int(m.group(1)); tot = float(m.group(5)); dd = float(m.group(6))
        m2 = re.search(r"做多([-\d.]+)% 做空([-\d.]+)% · 止损(\d+) 止盈(\d+) 超时(\d+) 盈利回撤(\d+) 移动止损(\d+) 评分器(\d+)", lines[1])
        if not m2:
            continue
        long_ret = float(m2.group(1)); short_ret = float(m2.group(2))
        stop = int(m2.group(3)); score_close = int(m2.group(8))
        return dict(n=n, tot=tot, dd=dd, long_ret=long_ret, short_ret=short_ret, stop=stop, score=score_close, env=env)
    return None

combos = []
for wu in ["0","10","20","30","40"]:
    for wm in ["5","15","25"]:
        for wt in ["0","10"]:
            e = {"W_PNL":"25","W_DD":"25","W_WICK":"20","W_MOM":wm,"W_VOL":"15","W_TIME":wt,"W_RECOVER":"0","W_UNDER":wu,"X_LIQ_GATE":"65"}
            combos.append(e)

print(f"扫描 {len(combos)} 组合 (W_UNDER x W_MOM x W_TIME)...", flush=True)
results = {}
with ThreadPoolExecutor(max_workers=2) as ex:
    futs = {ex.submit(run, e): e for e in combos}
    for i, f in enumerate(futs):
        r = f.result()
        if r:
            key = (r['env']['W_UNDER'], r['env']['W_MOM'], r['env']['W_TIME'])
            results[key] = r
        print(f"  {i+1}/{len(combos)} done", flush=True)

print("\n=== 完整表 (W_UNDER / W_MOM / W_TIME | 做多% / 做空% / 总% / 回撤% / 评分器平仓(信号量) / 止损笔) ===")
print("基准: W_UNDER=20 W_MOM=15 W_TIME=0 => 做多102.0% 做空27.6% 总129.6% 评分器141")
for key in sorted(results.keys(), key=lambda k: (k[0], k[1], k[2])):
    r = results[key]
    print(f"  U={key[0]:>2} M={key[1]:>2} T={key[2]:>2} | 做多{r['long_ret']:6.1f}% 做空{r['short_ret']:5.1f}% 总{r['tot']:6.1f}% 回撤{r['dd']:4.1f}% 评分器{r['score']:3d} 止损{r['stop']:2d}")
