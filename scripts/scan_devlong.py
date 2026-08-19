import subprocess, os, csv
from concurrent.futures import ThreadPoolExecutor

combos = []
for dml in [2.5, 3.0, 3.5, 4.0, 5.0]:
    combos.append((dml,))
def work(c):
    dml=c[0]
    out=f"_devl_{dml}.csv"
    if os.path.exists(out) and os.path.getsize(out)>1000: return out
    env=dict(os.environ, ADX_MIN="25", DEV_FLOOR_SHORT="1.5", LONG_RSI_BEAR="20",
             DEV_ATR_MULT_LONG=str(dml), OUT_CSV=out)
    try:
        subprocess.run(["./bt_scan","-holdLong","96","-holdShort","48"],env=env,timeout=200,
                       stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
    except: return None
    return out if os.path.exists(out) else None

with ThreadPoolExecutor(max_workers=4) as ex:
    for i,r in enumerate(ex.map(work,combos)):
        print(f"处理 {i+1}/{len(combos)} -> {r}",flush=True)

def pf_of(path,direction):
    w=0.0;l=0.0;n=0
    with open(path) as f:
        for row in csv.DictReader(f):
            if row['Direction']!=direction: continue
            try: p=float(row['PnLPct'])/100
            except: continue
            n+=1
            if p>0: w+=p
            else: l+=-p
    return (w/l if l>0 else 0),n

print("\n=== 做多dev入场门槛扫描 (固定 ADX25/devFloor1.5/bearRSI20/HOLD多96) ===")
print("devMultLong | 多PF 多N | 空PF 空N | 总N | 日均×2.69")
for dml in [2.5,3.0,3.5,4.0,5.0]:
    f=f"_devl_{dml}.csv"
    if not os.path.exists(f): print(f"{dml} | 缺失"); continue
    gp,gn=pf_of(f,'buy'); sp,sn=pf_of(f,'sell')
    daily=(gn+sn)/60*2.69
    mark="✓" if gp>=1.2 and sp>=1.2 and (gn+sn)>=80 else ""
    print(f"{dml:>6} | {gp:.3f} {gn:>4} | {sp:.3f} {sn:>4} | {gn+sn:>4} | {daily:.0f} {mark}")
