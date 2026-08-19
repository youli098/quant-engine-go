import csv, json, sys, os

base = r"C:\Users\YOULI\Desktop\max(1)\quant-engine-go"
files = {
 'A':'backtest_20260814_085420.csv','B':'backtest_20260814_085437.csv',
 'C':'backtest_20260814_085455.csv','D':'backtest_20260814_085513.csv',
 'E':'backtest_20260814_085531.csv',
}
tags = {'A':'基线(STB=4.0)','B':'+减速1.2','C':'+上影0.5','D':'+减速+上影','E':'STB6+减速1.5'}

def pf(rs):
    w=sum(max(0,float(x['PnLPct'])) for x in rs); l=sum(max(0,-float(x['PnLPct'])) for x in rs)
    n=len(rs); win=sum(1 for x in rs if float(x['PnLPct'])>0)
    tot=sum(float(x['PnLPct']) for x in rs)
    return n,(win/n*100 if n else 0),(w/l if l else 0),tot

print(f"{'方案':20} | {'空N':>4} {'空WR':>5} {'空PF':>5} {'空收%':>7} | {'多N':>4} {'多WR':>5} {'多PF':>5} {'多收%':>7} | {'总N':>4}")
for t in ['A','B','C','D','E']:
    rows=list(csv.DictReader(open(os.path.join(base,files[t]))))
    L=pf([x for x in rows if x['Direction']=='buy'])
    S=pf([x for x in rows if x['Direction']=='sell'])
    A=pf(rows)
    print(f"{tags[t]:20} | {S[0]:4d} {S[1]:5.1f} {S[2]:5.2f} {S[3]:7.1f} | {L[0]:4d} {L[1]:5.1f} {L[2]:5.2f} {L[3]:7.1f} | {A[0]:4d}")

print("\n=== 三段WF ===")
for t in ['A','B','C','D','E']:
    log=open(os.path.join(base,f"bt_{t}.log")).read()
    segs=[l.split('] ')[-1] for l in log.split('\n') if l.startswith('[第') and '盈亏比' in l]
    j=[l for l in log.split('\n') if l.startswith('[判定]')]
    print(f"{t}: " + " | ".join(segs) + " || " + (j[-1] if j else 'NO'))
