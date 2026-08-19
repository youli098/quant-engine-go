import subprocess, glob, os, csv
from concurrent.futures import ThreadPoolExecutor

CACHE = ".cache_5m_60d.json"
combos = []
for hl in [96, 180, 300, 480, 720]:
    combos.append((hl,))
def work(c):
    hl = c[0]
    out = f"_hold_{hl}.csv"
    if os.path.exists(out) and os.path.getsize(out) > 1000:
        return out
    env = dict(os.environ,
               ADX_MIN="25", DEV_FLOOR_SHORT="1.5", LONG_RSI_BEAR="20",
               OUT_CSV=out)
    cmd = ["./bt_scan", "-holdLong", str(hl), "-holdShort", "48"]
    try:
        subprocess.run(cmd, env=env, timeout=200,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except Exception as e:
        return None
    return out if os.path.exists(out) else None

with ThreadPoolExecutor(max_workers=4) as ex:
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

print("\n=== HOLD多维度扫描结果 (固定 ADX25/devFloor1.5/bearRSI20) ===")
print("HOLD多(分) | 多PF 多N | 空PF 空N | 总N | 日均(×2.69)")
for hl in [96,180,300,480,720]:
    f=f"_hold_{hl}.csv"
    if not os.path.exists(f): 
        print(f"{hl:>6} | 缺失"); continue
    gp,gn=pf_of(f,'buy'); sp,sn=pf_of(f,'sell')
    daily=(gn+sn)/60*2.69
    mark="✓双达标" if gp>=1.2 and sp>=1.2 and (gn+sn)>=80 else ""
    print(f"{hl:>6} | {gp:.3f} {gn:>4} | {sp:.3f} {sn:>4} | {gn+sn:>4} | {daily:.0f} {mark}")
