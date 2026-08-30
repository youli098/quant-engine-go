#!/usr/bin/env python3
"""
回归模型参数扫描 - 极速版 (先 predict 一次, 后 108 组合复用)
"""
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_reg.txt')
RESULT = os.path.join(HERE, 'sweep_regression.json')
FEE = 0.08; MAX_POS = 5; COOLDOWN = 900

def extract_and_predict(candles, ws, we, booster):
    """提取窗口 + 一次性 predict"""
    ad = {}
    for sym in candles:
        try:
            c = candles[sym]
            if len(c.get('ts', [])) < 200: continue
            ts = np.array(c['ts'], int); o = np.array(c['o'], float); h = np.array(c['h'], float)
            l = np.array(c['l'], float); cl = np.array(c['c'], float); v = np.array(c.get('v', [0.0]*len(ts)), float)
            mask = (ts >= ws) & (ts < we); vi = np.where(mask)[0]
            if len(vi) < 50: continue
            s, e = vi[0], vi[-1] + 1
            feat = extract_ml_features_aligned(ts[s:e], o[s:e], h[s:e], l[s:e], cl[s:e], v[s:e])
            if feat is None: continue
            feat = feat[:, :35]
            preds = booster.predict(feat[:len(cl[s:e])])
            ad[sym] = {'cl': cl[s:e], 'preds': preds}
        except: pass
    return ad

def sim(ad, max_hold, thr, tp_pct, sl_pct):
    trades = []
    for sym, data in ad.items():
        cl, preds = data['cl'], data['preds']
        n = min(len(cl), len(preds))
        pos_until = 0; cd_until = 0; n_pos = 0
        for k in range(n):
            p = preds[k]; ts = k * 300000
            if ts > pos_until: n_pos = 0
            if ts < cd_until: continue
            if n_pos >= MAX_POS: continue
            if p > thr:
                entry = cl[k]; tp = entry*(1+tp_pct/100); sl = entry*(1-sl_pct/100)
                je = min(k+max_hold+1, len(cl)); ep = cl[je-1]
                for j in range(k+1, je):
                    if cl[j] >= tp: ep = tp; break
                    if cl[j] <= sl: ep = sl; break
                pnl = (ep/entry-1)*100 - FEE
                pos_until = ts + max_hold*300000; cd_until = pos_until + COOLDOWN*1000; n_pos += 1
                trades.append(pnl)
            elif p < -thr:
                entry = cl[k]; tp = entry*(1-tp_pct/100); sl = entry*(1+sl_pct/100)
                je = min(k+max_hold+1, len(cl)); ep = cl[je-1]
                for j in range(k+1, je):
                    if cl[j] <= tp: ep = tp; break
                    if cl[j] >= sl: ep = sl; break
                pnl = (1-ep/entry)*100 - FEE
                pos_until = ts + max_hold*300000; cd_until = pos_until + COOLDOWN*1000; n_pos += 1
                trades.append(pnl)
    return trades

def main():
    t0 = time.time()
    d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
    all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
    g_start = min(all_ts); g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)
    
    windows = []
    for i in range(int((g_end-g_start)/86400000-10)//5):
        ws = g_start+int(10*86400000)+int(i*5*86400000); we = ws+int(5*86400000)
        if we<=g_end: windows.append((ws,we))
    
    booster = lgb.Booster(model_file=MODEL)
    
    # 预提取+预预测
    all_data = []
    for wi,(ws,we) in enumerate(windows):
        ad = extract_and_predict(candles, ws, we, booster)
        all_data.append(ad)
        print(f"  窗口{wi+1}/{len(windows)} ({len(ad)}币)",flush=True)
    print(f"预提取+预预测 {time.time()-t0:.0f}s",flush=True)
    
    combos = [(t,tp,sl,h) for t in [0.15,0.20,0.25,0.30] for tp in [0.5,0.8,1.0] for sl in [1.0,1.5,2.0] for h in [12,24,36]]
    print(f"组合 {len(combos)}",flush=True)
    
    results = []
    for thr, tp_pct, sl_pct, mh in combos:
        wpfs, wns, alltr = [], [], []
        for ad in all_data:
            tr = sim(ad, mh, thr, tp_pct, sl_pct)
            pn = np.array(tr) if tr else np.array([])
            wns.append(len(pn))
            if len(pn)>0:
                w = pn[pn>0]; l = pn[pn<0]
                wpfs.append(abs(w.sum()/l.sum()) if len(l)>0 and l.sum()!=0 else 9.9)
                alltr += tr
            else:
                wpfs.append(0)
        pn_all = np.array(alltr) if alltr else np.array([])
        wr = np.mean(pn_all>0)*100 if len(pn_all)>0 else 0
        pf = abs(pn_all[pn_all>0].sum()/pn_all[pn_all<0].sum()) if len(pn_all[pn_all>0])>0 and len(pn_all[pn_all<0])>0 and pn_all[pn_all<0].sum()!=0 else 9.9
        results.append((thr,tp_pct,sl_pct,mh,np.mean(wpfs),np.std(wpfs),np.mean(wns),wr,pf))
    
    results.sort(key=lambda x:-x[4])
    print("\n"*2 + "="*90)
    print("回归模型参数扫描 (阈值% × TP% × SL% × 持仓m → PF)")
    print("="*90)
    print(f"{'阈值':>5}|{'TP':>5}{'SL':>5}{'持仓':>5}|{'PF':>6}{'std':>5}{'信号':>6}{'WR%':>6}")
    print("-"*90)
    for r in results[:20]:
        thr,tp,sl,h,pf,std,ns,wr,tpf = r
        mark = " <<<1.4" if pf>=1.4 else ""
        print(f"{thr:>4.2f}%|{tp:>4.1f}%{sl:>4.1f}%{h*5:>4}m|{pf:>5.2f}{std:>5.2f}{ns:>6.0f}{wr:>5.1f}{mark}")
    
    json.dump([{'thr':r[0],'tp':r[1],'sl':r[2],'hold_m':r[3]*5,'pf':r[4],'pf_std':r[5],'n':r[6],'wr':r[7]} for r in results], open(RESULT,'w',encoding='utf-8'), ensure_ascii=False, indent=2)
    print(f"\n保存: {RESULT}")
    print(f"耗时: {time.time()-t0:.0f}s")

if __name__=='__main__':
    main()
