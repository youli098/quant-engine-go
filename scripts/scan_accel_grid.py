# -*- coding: utf-8 -*-
"""加速度窗口WIN × 强度门槛ACCEL_THR 网格扫描 (回测严谨, 非hermes-verify前缀)
对齐引擎: RSI<15做多 / surge+range做空 / SL6 TP8 / 回撤多1.0空2.0 / DIR=15m
"""
import os, sys, subprocess, time
import re
HERE = os.path.dirname(os.path.abspath(__file__))
def run(env):
    e = dict(os.environ); e.update(env)
    try:
        out = subprocess.run([sys.executable, "scripts/bt_slope_accel.py"], env=e,
                             cwd=os.path.dirname(HERE), capture_output=True, text=True, timeout=120)
        for ln in out.stdout.splitlines():
            if "合计" in ln:
                nums = re.findall(r'([\d.]+)%', ln)
                cnt = re.search(r'(\d+)笔', ln)
                pf = re.search(r'PF=\s*([\d.]+)', ln)
                tot = re.search(r'总([+-]?[\d.]+)%', ln)
                if cnt and pf and tot:
                    return env.get("TAG"), cnt.group(1), pf.group(1), tot.group(1)
    except Exception as ex:
        return env.get("TAG"), "ERR", str(ex), ""
    return env.get("TAG"), "?", "?", ""
tasks = []
for win in [10, 20, 30, 40]:
    for thr in [0.0, 0.01, 0.03, 0.05]:
        tasks.append({"TAG": f"WIN{win}/THR{thr}",
            "SIG":"5","DIR":"15","EXIT":"5","HOLD":"60","TP_ATR":"8","TP_SHORT":"8",
            "SHORT_REGIME":"range","SHORT_MODE":"surge","LONG_RSI":"15",
            "SL_LONG":"6","SL_SHORT":"6","DD_LONG":"1.0","DD_SHORT":"2.0",
            "ACCEL":"on","SLOPE_WIN":str(win),"ACCEL_THR":str(thr)})
from concurrent.futures import ThreadPoolExecutor
t0=time.time()
with ThreadPoolExecutor(max_workers=12) as ex:
    res = list(ex.map(run, tasks))
print(f"{'组合':<14} {'信号量':<8} {'PF':<7} {'总%'}")
for tag, cnt, pf, tot in sorted(res, key=lambda x: x[0]):
    print(f"{tag:<14} {cnt:<8} {pf:<7} {tot}")
print(f"耗时{time.time()-t0:.1f}s")
