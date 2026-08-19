#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""盈利回撤分方向网格扫描: 做多DD x 做空DD, 每组合跑 cmd/backtest(走同一份缓存)。
输出: 全样本PF / 做多PF / 做空PF / 三段WF / 超时平仓笔数变化。
"""
import subprocess, re, os, sys
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
VALUES = [0.3, 0.5, 1.0, 2.0]

def run_combo(dd_long, dd_short):
    env = dict(os.environ)
    env["DD_LONG"] = str(dd_long)
    env["DD_SHORT"] = str(dd_short)
    # 只跑全样本+三段(不存csv省时)
    p = subprocess.run(
        ["go", "run", "./cmd/backtest"],
        cwd=ROOT, env=env, capture_output=True, text=True, timeout=300)
    out = p.stdout + p.stderr
    # 解析
    def grab(pat):
        m = re.search(pat, out)
        return m.group(1) if m else "?"
    full = re.search(r"\[全样本\] (\d+)笔 单笔均([\d.]+)% 胜率([\d.]+)% 盈亏比([\d.]+) 总([-\d.]+)%", out)
    longp = re.search(r"做多([-\d.]+)% 做空([-\d.]+)%", out)
    segs = re.findall(r"\[第\d段\] \d+笔 单笔均[\d.]+% 胜率[\d.]+% 盈亏比([\d.]+)", out)
    judge = re.search(r"三段盈亏比 ([\d.]+) / ([\d.]+) / ([\d.]+) → (\S+)", out)
    timeout_n = re.search(r"超时(\d+)", out)
    if not full:
        return dd_long, dd_short, {"err": out[-500:]}
    return dd_long, dd_short, {
        "n": int(full.group(1)),
        "wr": float(full.group(3)),
        "pf": float(full.group(4)),
        "tot": float(full.group(5)),
        "long": float(longp.group(1)) if longp else None,
        "short": float(longp.group(2)) if longp else None,
        "segs": [float(x) for x in segs],
        "judge": judge.group(4) if judge else "?",
        "timeout": int(timeout_n.group(1)) if timeout_n else None,
    }

def main():
    combos = [(dl, ds) for dl in VALUES for ds in VALUES]
    print(f"总组合 {len(combos)} (做多DD x 做空DD), 并行8线程")
    results = {}
    with ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(run_combo, dl, ds): (dl, ds) for dl, ds in combos}
        done = 0
        for f in as_completed(futs):
            dl, ds = futs[f]
            try:
                _, _, r = f.result()
            except Exception as e:
                r = {"err": str(e)}
            results[(dl, ds)] = r
            done += 1
            if "err" in r:
                print(f"  [{done}/{len(combos)}] {dl}/{ds} ERROR: {r['err'][:200]}")
            else:
                print(f"  [{done}/{len(combos)}] 多DD={dl} 空DD={ds} | PF={r['pf']} 多={r['long']} 空={r['short']} 三段={r['segs']} {r['judge']} 超时={r['timeout']}")
    # 排序输出最优
    print("\n=== 按全样本PF排序(剔除不通过) ===")
    valid = [(k, v) for k, v in results.items() if "err" not in v and v["judge"] == "通过"]
    valid.sort(key=lambda kv: kv[1]["pf"], reverse=True)
    for (dl, ds), v in valid:
        print(f"多DD={dl} 空DD={ds} | PF={v['pf']} 多={v['long']} 空={v['short']} 三段={v['segs']} 总={v['tot']}% 超时={v['timeout']}")
    if not valid:
        print("无全通过组合")

if __name__ == "__main__":
    main()
