#!/usr/bin/env python3
"""
回归模型专属参数扫描 - 多进程并行
规则: pred > threshold 做多, pred < -threshold 做空
参数: 阈值 × TP × SL × 持仓 = 4×3×3×3 = 108 组合 × 10窗口
"""
import json, os, numpy as np, lightgbm as lgb, time
from concurrent.futures import ProcessPoolExecutor, as_completed
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_reg.txt')
RESULT = os.path.join(HERE, 'sweep_regression.json')
FEE = 0.08
MAX_POS = 5; PER_ROUND = 3; COOLDOWN = 900

def extract_window_data(candles, ws, we):
    ad = {}
    for sym in candles:
        try:
            c = candles[sym]
            if len(c.get('ts', [])) < 200: continue
            ts = np.array(c['ts'], int); o = np.array(c['o'], float); h = np.array(c['h'], float)
            l = np.array(c['l'], float); cl = np.array(c['c'], float); v = np.array(c.get('v', [0.0]*len(ts)), float)
            mask = (ts >= ws) & (ts < we)
            vi = np.where(mask)[0]
            if len(vi) < 50: continue
            s, e = vi[0], vi[-1] + 1
            feat = extract_ml_features_aligned(ts[s:e], o[s:e], h[s:e], l[s:e], cl[s:e], v[s:e])
            if feat is None: continue
            feat = feat[:, :35]
            ad[sym] = {'cl': cl[s:e], 'feat': feat}
        except: pass
    return ad

def simulate_fast(all_data, booster, max_hold, thr, tp_pct, sl_pct):
    """全量 predict + 快速模拟 (单进程, booster.predict 非线程安全)"""
    trades = []
    cooldown_until = {}
    positions = {}
    
    for sym, data in all_data.items():
        cl, feat = data['cl'], data['feat']
        n = min(len(cl), len(feat))
        if n < 20: continue
        preds = booster.predict(feat[:n])
        
        for k in range(n):
            p = preds[k]
            ts_val = k * 300000
            
            positions = {s: e for s, e in positions.items() if e > ts_val}
            cooldown_until = {s: e for s, e in cooldown_until.items() if e > ts_val}
            
            if sym in positions or sym in cooldown_until: continue
            if len(positions) >= MAX_POS: continue
            
            if p > thr:
                entry = cl[k]; tp = entry * (1 + tp_pct/100); sl = entry * (1 - sl_pct/100)
                je = min(k + max_hold + 1, len(cl))
                ep = None
                for j in range(k+1, je):
                    if cl[j] >= tp: ep = tp; break
                    if cl[j] <= sl: ep = sl; break
                if ep is None: ep = cl[je-1]
                pnl = (ep/entry - 1)*100 - FEE
                positions[sym] = ts_val + max_hold * 300000
                cooldown_until[sym] = positions[sym] + COOLDOWN * 1000
                trades.append(pnl)
            elif p < -thr:
                entry = cl[k]; tp = entry * (1 - tp_pct/100); sl = entry * (1 + sl_pct/100)
                je = min(k + max_hold + 1, len(cl))
                ep = None
                for j in range(k+1, je):
                    if cl[j] <= tp: ep = tp; break
                    if cl[j] >= sl: ep = sl; break
                if ep is None: ep = cl[je-1]
                pnl = (1 - ep/entry)*100 - FEE
                positions[sym] = ts_val + max_hold * 300000
                cooldown_until[sym] = positions[sym] + COOLDOWN * 1000
                trades.append(pnl)
    return trades

def main():
    t0 = time.time()
    d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
    all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
    g_start = min(all_ts); g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)
    
    # 10 窗口
    windows = []
    for i in range(int((g_end-g_start)/86400000-10)//5):
        ws = g_start+int(10*86400000)+int(i*5*86400000); we = ws+int(5*86400000)
        if we<=g_end: windows.append((ws,we))
    
    # 单线程预提取窗口数据
    all_window_data = []
    for wi,(ws,we) in enumerate(windows):
        all_window_data.append(extract_window_data(candles,ws,we))
        print(f"  窗口{wi+1}/{len(windows)} ({len(all_window_data[-1])}币)",flush=True)
    print(f"提取 {time.time()-t0:.0f}s",flush=True)
    
    booster = lgb.Booster(model_file=MODEL)
    
    # 网格: 阈值 × TP × SL × 持仓
    thr_grid = [0.15, 0.20, 0.25, 0.30]
    tp_grid = [0.5, 0.8, 1.0]
    sl_grid = [1.0, 1.5, 2.0]
    hold_grid = [12, 24, 36]  # 60m/120m/180m (5m根数)
    
    combos = [(t,tp,sl,h) for t in thr_grid for tp in tp_grid for sl in sl_grid for h in hold_grid]
    print(f"组合 {len(combos)} × {len(windows)}窗口 = {len(combos)*len(windows)}任务",flush=True)
    
    results = []
    for thr, tp_pct, sl_pct, mh in combos:
        wpfs, wns, alltr = [], [], []
        for ad in all_window_data:
            tr = simulate_fast(ad, booster, mh, thr, tp_pct, sl_pct)
            pn = np.array(trades) if (trades := np.array(tr)) is not None and len(tr)>0 else np.array([])
            wns.append(len(pn))
            if len(pn)>0:
                w = pn[pn>0]; l = pn[pn<0]
                wpfs.append(abs(w.sum()/l.sum()) if len(l)>0 and l.sum()!=0 else 9.9)
                alltr += tr
            else:
                wpfs.append(0)
        pn_all = np.array(alltr) if alltr else np.array([])
        wr = np.mean(pn_all>0)*100 if len(pn_all)>0 else 0
        w_sum = pn_all[pn_all>0] if len(pn_all[pn_all>0])>0 else np.array([0])
        l_sum = pn_all[pn_all<0] if len(pn_all[pn_all<0])>0 else np.array([1])
        pf = abs(w_sum.sum()/l_sum.sum()) if l_sum.sum()!=0 else 9.9
        results.append((thr,tp_pct,sl_pct,mh,np.mean(wpfs),np.std(wpfs),np.mean(wns),wr,pf))
        print(f"  thr={thr}% TP={tp_pct}% SL={sl_pct}% hold={mh*5}m → PF={np.mean(wpfs):.2f} WR={wr:.1f}% {np.mean(wns):.0f}笔/窗",flush=True)
    
    results.sort(key=lambda x:-x[4])
    print("\n"*2 + "="*90)
    print("回归模型专属参数扫描结果 (按PF排序)")
    print("="*90)
    print(f"{'阈值':>5}|{'TP':>5}{'SL':>5}{'持仓':>5}|{'PF':>6}{'std':>5}{'信号':>6}{'WR%':>6}{'总PF':>6}")
    print("-"*90)
    for thr,tp,sl,h,pf,std,ns,wr,tpf in results[:30]:
        mark = " <<<1.4" if pf>=1.4 else ""
        print(f"{thr:>4.2f}%|{tp:>4.1f}%{sl:>4.1f}%{h*5:>4}m|{pf:>5.2f}{std:>5.2f}{ns:>6.0f}{wr:>5.1f}{tpf:>5.2f}{mark}")
    
    json.dump([{'thr':r[0],'tp':r[1],'sl':r[2],'hold_m':r[3]*5,'pf':r[4],'pf_std':r[5],'n':r[6],'wr':r[7],'total_pf':r[8]} for r in results], open(RESULT,'w',encoding='utf-8'), ensure_ascii=False, indent=2)
    print(f"\n保存: {RESULT}")
    print(f"耗时: {time.time()-t0:.0f}s")

if __name__=='__main__':
    main()
