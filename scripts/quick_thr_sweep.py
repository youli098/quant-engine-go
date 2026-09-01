#!/usr/bin/env python3
"""快速阈值扫描：0.50 / 0.55 / 0.60 对比信号量+回测PF/WR"""
import json, os, sys, time
import numpy as np
import lightgbm as lgb
from concurrent.futures import ThreadPoolExecutor, as_completed

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')
FEE = 0.08
TP_MULT = 8.0; SL_FLOOR = 1.5; SL_CAP = 12.0; MAX_HOLD = 18
MAX_POS = 5
COOLDOWN = 900

def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int)
    f = extract_ml_features_aligned(ts, c['o'], c['h'], c['l'], c['c'], c['v'])
    return f[:n, :35] if f is not None else None

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1]); k = 2.0/(p+1)
    for i in range(p+1, n): a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c > 0, a/c*100, 0)

def gate_and_backtest(sym_data_seg, thr):
    cl,h,l,ap,probs,ts = sym_data_seg
    n = len(cl)
    if n < 2: return []
    trades=[]
    last_exit_ts = -1e18
    for i in range(n-1):
        lp, sp, hp = probs[i,0], probs[i,1], probs[i,2]
        atr_v = ap[i]; tl, ts_ = thr, thr
        if atr_v > 1.5: tl += 0.05; ts_ += 0.05
        if hp > 0.90: continue
        longP = (lp >= tl) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= ts_) and (sp >= lp) and (sp >= hp)
        if not longP and not shortP: continue
        cur_ts = ts[i]
        if cur_ts < last_exit_ts + COOLDOWN*1000: continue
        direction = 'buy' if longP else 'sell'
        conf = max(lp, sp)
        sl_mult = 12.0 if conf>0.7 else 10.0 if conf>0.55 else 8.0 if conf>0.4 else 6.0
        sl_pct = min(max(atr_v*sl_mult, SL_FLOOR), SL_CAP)
        tp_pct = min(max(atr_v*TP_MULT, 2.0), SL_CAP)
        if direction == 'buy':
            slp = cl[i]*(1-sl_pct/100); tpp = cl[i]*(1+tp_pct/100)
            je = min(i+MAX_HOLD+1, n)
            hsl = np.argmax(l[i+1:je] <= slp) if je>i+1 else 0
            htp = np.argmax(h[i+1:je] >= tpp) if je>i+1 else 0
        else:
            slp = cl[i]*(1+sl_pct/100); tpp = cl[i]*(1-tp_pct/100)
            je = min(i+MAX_HOLD+1, n)
            hsl = np.argmax(h[i+1:je] >= slp) if je>i+1 else 0
            htp = np.argmax(l[i+1:je] <= tpp) if je>i+1 else 0
        if hsl==0 and htp==0: exit_price = cl[min(i+MAX_HOLD, n-1)]; exit_i = min(i+MAX_HOLD, n-1)
        elif hsl>0 and (htp==0 or hsl<htp): exit_price = slp; exit_i = i+hsl
        else: exit_price = tpp; exit_i = i+htp
        pnl = (exit_price/cl[i]-1)*100-FEE if direction=='buy' else (1-exit_price/cl[i])*100-FEE
        trades.append((cur_ts, pnl))
        last_exit_ts = ts[exit_i] if exit_i < n else cur_ts
    return trades

def run_for_threshold(thr):
    t0=time.time()
    d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
    all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
    g_start = min(all_ts); D=86400000
    OOS_S=g_start+int(50*D); OOS_E=g_start+int(60*D)
    booster = lgb.Booster(model_file=MODEL)
    syms = json.load(open(os.path.join(HERE,'ml_v6_results','symbols_v6.json'),encoding='utf-8'))['pf14']
    syms = [s for s in syms if s in candles and len(candles[s].get('ts',[]))>=200]
    
    def prep(sym):
        c=candles[sym]; ts=np.array(c['ts']); n=len(ts)
        mask=(ts>=OOS_S)&(ts<OOS_E); vi=np.where(mask)[0]
        if len(vi)<80: return sym,None
        seg={}
        for k,v in c.items():
            arr=np.asarray(v)
            if arr.ndim==0: continue
            seg[k]=arr[vi[0]:vi[-1]+1].tolist()
        cl=np.array(seg['c'],float); h=np.array(seg['h'],float); l=np.array(seg['l'],float)
        feat=feat35(seg)
        if feat is None or len(feat)==0: return sym,None
        ap=atr_pct(h,l,cl,14); probs=booster.predict(feat)
        ts_seg=ts[vi[0]:vi[-1]+1]
        return sym, (cl,h,l,ap,probs,ts_seg)
    
    data={}
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs={ex.submit(prep,s):s for s in syms}
        for fut in as_completed(futs):
            s,r=fut.result()
            if r is not None: data[s]=r
    
    per_coin_trades={}
    for s,r in data.items():
        tr=gate_and_backtest(r, thr)
        if tr: per_coin_trades[s]=tr
    
    global_events=[]
    for s,tr in per_coin_trades.items():
        for ts_val,pnl in tr:
            global_events.append((ts_val,s,pnl))
    global_events.sort(key=lambda x:x[0])
    active_until=[]
    passed_trades=[]
    for ts_val,s,pnl in global_events:
        active_until=[u for u in active_until if u>ts_val]
        if len(active_until)>=MAX_POS: continue
        hold_ms=MAX_HOLD*5*60*1000
        active_until.append(ts_val+hold_ms)
        passed_trades.append((ts_val,pnl))
    
    day_pnl={}
    for ts_val,pnl in passed_trades:
        day=(ts_val//D)*D
        day_pnl.setdefault(day,[]).append(pnl)
    total=len(passed_trades)
    pnls=[x[1] for x in passed_trades]
    w=[p for p in pnls if p>0]; lo=[p for p in pnls if p<0]
    pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
    wr=len(w)/len(pnls)*100 if pnls else 0
    days=len(day_pnl)
    daily_avg=total/days if days else 0
    return thr, total, daily_avg, pf, wr, days, time.time()-t0

print("=== 阈值扫描 (OOS 10天, MAX_POS=5, 冷却900s) ===")
for thr in [0.50, 0.55, 0.60]:
    result = run_for_threshold(thr)
    thr, total, daily_avg, pf, wr, days, elapsed = result
    print(f"THR={thr:.2f}: 总成交={total}笔 日均={daily_avg:.1f}笔 PF={pf:.3f} WR={wr:.1f}% ({days}天, {elapsed:.0f}s)")
