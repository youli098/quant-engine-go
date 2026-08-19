import subprocess, os, csv
from concurrent.futures import ThreadPoolExecutor

# 扫做多出场/入场维度：DD_LONG(盈利回撤门槛) × RSI_LONG_BASE(做多RSI上限)
combos = []
for dd in [0.0, 0.2, 0.3, 0.5, 0.8, 1.0]:
    for rb in [15, 18, 20, 25]:
        combos.append((dd, rb))
def work(c):
    dd, rb = c
    out = f"_longdim_{dd}_{rb}.csv"
    if os.path.exists(out) and os.path.getsize(out) > 1000:
        return out
    env = dict(os.environ, DD_LONG=str(dd), RSI_LONG_BASE=str(rb), OUT_CSV=out)
    try:
        subprocess.run(["./bt_scan", "-holdLong", "96", "-holdShort", "48"], env=env, timeout=200,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except Exception:
        return None
    return out if os.path.exists(out) else None

with ThreadPoolExecutor(max_workers=3) as ex:
    for i, r in enumerate(ex.map(work, combos)):
        print(f"处理 {i+1}/{len(combos)} -> {r}", flush=True)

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

print("\n=== 做多维度扫描 (MR模式, DD_LONG × RSI_LONG_BASE) ===")
print("DD_LONG RSI_BASE | 多PF 多N | 空PF 空N | 总N")
best_long = 0.0; best_cfg = None
for dd, rb in combos:
    f=f"_longdim_{dd}_{rb}.csv"
    if not os.path.exists(f): print(f"{dd} {rb} 缺失"); continue
    gp,gn=pf_of(f,'buy'); sp,sn=pf_of(f,'sell')
    mark="★多PF>=1.3" if gp>=1.3 else ""
    print(f"{dd:>5} {rb:>5} | {gp:.3f} {gn:>4} | {sp:.3f} {sn:>4} | {gn+sn:>4} {mark}")
    if gp>best_long: best_long=gp; best_cfg=(dd,rb,gn,sn,gp,sp)
print(f"\n做多最高PF={best_long:.3f} @ DD_LONG={best_cfg[0]} RSI_BASE={best_cfg[1]} (多N{best_cfg[2]} 空N{best_cfg[3]} 空PF{best_cfg[5]:.3f})")
