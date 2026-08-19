#!/usr/bin/env python3
# 做多PF扫描: RSI_LONG_BASE × LONG_DEV_MULT × holdLong
# 对齐实盘: REGIME_TF=1H, STRATEGY=T1(纯做多), 删devRecover后的回测器
import subprocess, csv, os, sys
from concurrent.futures import ThreadPoolExecutor

BASE = r"C:\Users\YOULI\Desktop\max(1)\quant-engine-go"
EXE = os.path.join(BASE, "cmd", "backtest", "backtest.exe")
OUTDIR = os.path.join(BASE, "scripts", "scan_long_out")
os.makedirs(OUTDIR, exist_ok=True)

RSI_LIST = [12, 15, 18]
DEV_LIST = [2.0, 2.5, 3.0]
HOLD_LIST = [96, 180]

def run_one(rsi, dev, hold):
    tag = f"r{rsi}_d{dev}_h{hold}"
    out_csv = os.path.join(OUTDIR, f"{tag}.csv")
    env = dict(os.environ)
    env.update({
        "REGIME_TF": "1H",
        "STRATEGY": "T1",          # 纯做多
        "RSI_LONG_BASE": str(rsi),
        "LONG_DEV_MULT": str(dev),
        "DD_LONG": "1.0",
        "DD_SHORT": "1.0",
        "OUT_CSV": out_csv,
        "NO_SAVE_CSV": "1",
    })
    # holdLong 用 flag
    cmd = [EXE, "-holdLong", str(hold)]
    try:
        subprocess.run(cmd, env=env, timeout=300,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except Exception as e:
        return (tag, None, str(e))
    # 读CSV算做多PF
    try:
        with open(out_csv, encoding="utf-8-sig", newline="") as f:
            rows = list(csv.DictReader(f))
        if not rows:
            return (tag, None, "empty")
        pnl = [float(x["PnLPct"]) for x in rows]
        n = len(pnl)
        gw = sum(p for p in pnl if p > 0)
        gl = -sum(p for p in pnl if p < 0)
        pf = gw / gl if gl > 0 else 999
        win = sum(1 for p in pnl if p > 0) / n * 100
        tmin = min(int(x["EntryTs"]) for x in rows)
        tmax = max(int(x["ExitTs"]) for x in rows)
        days = (tmax - tmin) / 86400000
        per_day = n / days if days > 0 else 0
        return (tag, (n, pf, win, sum(pnl), per_day), None)
    except Exception as e:
        return (tag, None, str(e))

jobs = [(r, d, h) for r in RSI_LIST for d in DEV_LIST for h in HOLD_LIST]
print(f"总组合: {len(jobs)}", flush=True)

results = {}
with ThreadPoolExecutor(max_workers=4) as ex:
    futs = {ex.submit(run_one, *j): j for j in jobs}
    done = 0
    for fut in futs:
        tag, res, err = fut.result()
        done += 1
        if res:
            results[tag] = res
        else:
            print(f"  FAIL {tag}: {err}", flush=True)
        if done % 5 == 0:
            print(f"进度 {done}/{len(jobs)}", flush=True)

# 输出表格, 按PF降序
print("\n=== 做多PF扫描 (STRATEGY=T1, REGIME_TF=1H) ===")
print(f"{'组合':<16} {'笔数':>5} {'PF':>6} {'胜率':>7} {'收益%':>8} {'日均':>6}")
rows_out = []
for tag, (n, pf, win, tot, pd) in results.items():
    rows_out.append((tag, n, pf, win, tot, pd))
rows_out.sort(key=lambda x: -x[2])
for tag, n, pf, win, tot, pd in rows_out:
    print(f"{tag:<16} {n:>5} {pf:>6.2f} {win:>6.1f}% {tot:>7.1f}% {pd:>5.1f}")

# 找当前基线 (r15_d2.5_h96)
if "r15_d2.5_h96" in results:
    n, pf, win, tot, pd = results["r15_d2.5_h96"]
    print(f"\n基线 r15_d2.5_h96: PF={pf:.2f} 笔数={n} 日均={pd:.1f}")
