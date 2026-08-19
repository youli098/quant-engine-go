import subprocess, os, csv, glob
from concurrent.futures import ThreadPoolExecutor

STRATS = ["MR", "RSI_BB", "MOM", "TREND", "SR"]
def work(st):
    out = f"_go_{st}.csv"
    if os.path.exists(out) and os.path.getsize(out) > 1000:
        return out
    env = dict(os.environ)
    if st != "MR":
        env["STRATEGY"] = st
    env["OUT_CSV"] = out
    try:
        subprocess.run(["./bt_scan", "-holdLong", "96", "-holdShort", "48"], env=env, timeout=200,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except Exception:
        return None
    return out if os.path.exists(out) else None

with ThreadPoolExecutor(max_workers=3) as ex:
    for i, r in enumerate(ex.map(work, STRATS)):
        print(f"处理 {i+1}/{len(STRATS)} -> {r}", flush=True)

def pf_of(path, direction):
    w=0.0; l=0.0; n=0
    with open(path) as f:
        for row in csv.DictReader(f):
            if row['Direction']!=direction: continue
            try: p=float(row['PnLPct'])/100
            except: continue
            n+=1
            if p>0: w+=p
            else: l+=-p
    return (w/l if l>0 else 0), n

print("\n=== Go原生回测 各策略PF (157币/60天, 出场与引擎100%对齐) ===")
print("策略 | 多PF 多N | 空PF 空N | 总N | 日均×2.69")
for st in STRATS:
    f=f"_go_{st}.csv"
    if not os.path.exists(f): print(f"{st} 缺失"); continue
    gp,gn=pf_of(f,'buy'); sp,sn=pf_of(f,'sell')
    daily=(gn+sn)/60*2.69
    print(f"{st:7} | {gp:.3f} {gn:>4} | {sp:.3f} {sn:>4} | {gn+sn:>4} | {daily:.0f}")
