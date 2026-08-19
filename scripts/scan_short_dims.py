import subprocess, os, csv
from concurrent.futures import ThreadPoolExecutor

# 做空维度：固定做多达标参数(DD_LONG=0.5, RSI_LONG_BASE=15)，扫做空相关env
# 维度：DEV_FLOOR_SHORT(做空dev下限) × RSI_SHORT_FLOOR(做空RSI下限) × DEV_ATR_MULT_SHORT(做空dev倍数)
combos = []
for dfs in [0.3, 0.8, 1.2, 1.5, 2.0]:
    for rsf in [60, 65, 70]:
        for dams in [2.5, 3.0, 4.0]:
            combos.append((dfs, rsf, dams))
def work(c):
    dfs, rsf, dams = c
    out = f"_shortdim_{dfs}_{rsf}_{dams}.csv"
    if os.path.exists(out) and os.path.getsize(out) > 1000:
        return out
    env = dict(os.environ, DD_LONG="0.5", RSI_LONG_BASE="15",
               DEV_FLOOR_SHORT=str(dfs), RSI_SHORT_FLOOR=str(rsf),
               DEV_ATR_MULT_SHORT=str(dams), OUT_CSV=out)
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

print("\n=== 做空维度扫描 (固定做多DD_LONG=0.5/RSI15) ===")
print("devFloor  RSI空  devMult空 | 多PF 多N | 空PF 空N | 总N")
ok=[]
for dfs, rsf, dams in combos:
    f=f"_shortdim_{dfs}_{rsf}_{dams}.csv"
    if not os.path.exists(f): continue
    gp,gn=pf_of(f,'buy'); sp,sn=pf_of(f,'sell')
    if gp>=1.3 and sp>=1.2: ok.append((dfs,rsf,dams,gp,gn,sp,sn))
    mark="★双达标" if (gp>=1.3 and sp>=1.2) else ""
    print(f"{dfs:>5} {rsf:>5} {dams:>6} | {gp:.3f} {gn:>4} | {sp:.3f} {sn:>4} | {gn+sn:>4} {mark}")
print(f"\n双达标组合数: {len(ok)}")
for x in ok:
    print(f"  devFloor={x[0]} RSI空={x[1]} devMult空={x[2]} | 多PF={x[3]:.3f}(N{x[4]}) 空PF={x[5]:.3f}(N{x[6]})")
