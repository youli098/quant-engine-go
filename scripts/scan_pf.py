#!/usr/bin/env python3
# 网格扫描: 寻找满足 做多PF>=1.2(尽量1.3) 做空PF>=1.2 信号均衡 日总>=80 的参数组合
# 维度: ADX_MIN, DEV_FLOOR_SHORT, LONG_RSI_BEAR
import subprocess, csv, os, sys, json
from concurrent.futures import ThreadPoolExecutor

ROOT = "C:/Users/YOULI/Desktop/max(1)/quant-engine-go"
BT = os.path.join(ROOT, "bt_scan")
CACHE = os.path.join(ROOT, "scripts", ".cache_5m_60d.json")
# 60天 = 60*24*12 = 17280 根5m。回测预热3456根, 剩下~13824根=~115天? 实际60天数据跑出几天
# 日均信号 = 总笔数 / 数据天数。先算数据覆盖天数:
# 读csv第一条和最后一条EntryTs算天数

def run_one(adx, devfloor, rsibear):
    env = dict(os.environ)
    env["ADX_MIN"] = str(adx)
    env["DEV_FLOOR_SHORT"] = str(devfloor)
    env["LONG_RSI_BEAR"] = str(rsibear)
    # 输出到唯一csv
    out = os.path.join(ROOT, f"_scan_{adx}_{devfloor}_{rsibear}.csv")
    env["OUT_CSV"] = out
    # bt_scan 默认输出 backtest_<ts>.csv, 我们用参数改? 它没有csv名flag.
    # 直接跑, 然后最新csv就是它. 为隔离, 先删已有csv, 跑完取最新.
    p = subprocess.run([BT], env=env, cwd=ROOT, capture_output=True, text=True, timeout=200)
    if p.returncode != 0:
        return None
    return out

def pf_of(csv_path):
    if not os.path.exists(csv_path):
        return None
    rows = list(csv.DictReader(open(csv_path)))
    if not rows:
        return None
    res = {"n": len(rows)}
    # 天数
    ts = [float(r["EntryTs"]) for r in rows if r.get("EntryTs")]
    if ts:
        days = (max(ts)-min(ts))/86400.0
        res["days"] = days
        res["per_day"] = len(rows)/days if days>0 else 0
    else:
        res["per_day"] = 0
    for side in ["buy","sell"]:
        s=[r for r in rows if r["Direction"]==side]
        if not s:
            res[side]={"n":0,"pf":0,"wr":0,"pnl":0}
            continue
        wins=[float(r["PnLPct"]) for r in s if float(r["PnLPct"])>0]
        loss=[float(r["PnLPct"]) for r in s if float(r["PnLPct"])<=0]
        pf=sum(wins)/abs(sum(loss)) if sum(loss)!=0 else 99
        wr=100*len(wins)/len(s)
        res[side]={"n":len(s),"pf":pf,"wr":wr,"pnl":sum(float(r["PnLPct"]) for r in s)}
    return res

def main():
    adxs=[20,25,30]
    devs=[0.5,1.0,1.5,2.0]
    rsib=[15,18,20]
    combos=[(a,d,r) for a in adxs for d in devs for r in rsib]
    print(f"总组合 {len(combos)} 个, 8线程并行, 每个~12s")
    results=[]
    def work(c):
        a,d,r=c
        out=run_one(a,d,r)
        if not out: return None
        res=pf_of(out)
        if not res: return None
        res["adx"],res["devfloor"],res["rsibear"]=a,d,r
        return res
    with ThreadPoolExecutor(max_workers=4) as ex:
        for i,res in enumerate(ex.map(work, combos)):
            if res:
                results.append(res)
                sys.stdout.write(f"\r处理 {i+1}/{len(combos)}")
                sys.stdout.flush()
    # 筛选
    passed=[]
    for r in results:
        lo=r["buy"]["pf"]; sh=r["sell"]["pf"]
        pd=r["per_day"]
        nb=r["buy"]["n"]; ns=r["sell"]["n"]
        if lo>=1.2 and sh>=1.2 and pd>=80:
            # 均衡: 做多/做空笔数比例在 0.5~2.0
            ratio = max(nb,ns)/max(1,min(nb,ns))
            if ratio<=2.0:
                passed.append(r)
    passed.sort(key=lambda r:-(r["buy"]["pf"]+r["sell"]["pf"]))
    print(f"\n\n=== 满足条件版本 (做多PF>=1.2 做空PF>=1.2 日总>=80 均衡) ===")
    print(f"共 {len(passed)} 个")
    for r in passed[:10]:
        print(f"ADX={r['adx']} DEVFLOOR={r['devfloor']} RSIBEAR={r['rsibear']} | "
              f"做多PF={r['buy']['pf']:.3f}({r['buy']['n']}笔) 做空PF={r['sell']['pf']:.3f}({r['sell']['n']}笔) | "
              f"日总={r['per_day']:.0f} 总收益={r['buy']['pnl']+r['sell']['pnl']:.1f}%")
    # 全量存档
    with open(os.path.join(ROOT,"_scan_results.json"),"w") as f:
        json.dump(results,f,indent=1)
    print("\n全部结果存 _scan_results.json")

if __name__=="__main__":
    main()
