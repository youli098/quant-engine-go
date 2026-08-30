#!/usr/bin/env python3
# SL/TP 扫参 - 对齐 Go 实盘 dynamicParams (宽SL 窄TP), 找 PF>=1.4 的持仓+阈值组合
# Go实盘: SL=ATR*{6/8/10/12}(按confidence分档), TP=ATR*5(固定)
# 扫描: 持仓×回撤×阈值×TP倍数, 找真实可达的 PF
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')
FEE = 0.08
SL_FLOOR = 1.5; SL_CAP = 12.0; TP_FLOOR = 2.0; TP_CAP = 12.0
MAX_POS = 5; PER_ROUND = 3; COOLDOWN = 900

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p + 1, n): a[i] = (a[i-1] * (p-1) + tr[i]) / p
    return np.where(c > 0, a / c * 100, 0)

def feat35(c):
    n = len(c['ts'])
    if n < 80: return None
    ts = np.array(c['ts'], int); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    cl = np.array(c['c'], float); v = np.array(c.get('v', [0.0]*n), float)
    f = extract_ml_features_aligned(ts, o, h, l, cl, v)
    if f is None: return None
    return f[:, :35]

def dd_ratio_for(peak, base=0.50, slope=0.05, min_r=0.10):
    return max(min_r, base - peak * slope)

def backtest_window(candles, sym, booster, ws, we):
    c = candles[sym]
    ts = np.array(c['ts']); n = len(ts)
    if n < 200: return None
    mask = (ts >= ws) & (ts < we)
    vi = np.where(mask)[0]
    if len(vi) < 50: return None
    s, e = vi[0], vi[-1] + 1
    cl = np.array(c['c'], float)[s:e]; h = np.array(c['h'], float)[s:e]
    l = np.array(c['l'], float)[s:e]; o = np.array(c['o'], float)[s:e]
    ts_seg = ts[s:e]; v = np.array(c.get('v', [0.0]*n))[s:e].tolist()
    ap = atr_pct(h, l, cl, 14)
    feat = feat35({'ts': ts_seg.tolist(), 'c': cl.tolist(), 'h': h.tolist(), 'l': l.tolist(), 'o': o.tolist(), 'v': v})
    if feat is None or len(feat) == 0: return None
    raw = booster.predict(feat, raw_score=True)
    mx = raw.max(axis=1, keepdims=True); exps = np.exp(raw - mx); probs = exps / exps.sum(axis=1, keepdims=True)
    return {'cl': cl, 'h': h, 'l': l, 'ap': ap, 'probs': probs, 'ts': ts_seg}

def dynamicParams(confidence, atrPct, tp_mult):
    """对齐 Go dynamicParams: SL=ATR*分档(按confidence), TP=ATR*tp_mult"""
    if confidence > 0.7: slMult = 12.0
    elif confidence > 0.55: slMult = 10.0
    elif confidence > 0.4: slMult = 8.0
    else: slMult = 6.0
    sl = atrPct * slMult
    if sl < SL_FLOOR: sl = SL_FLOOR
    if sl > SL_CAP: sl = SL_CAP
    tp = atrPct * tp_mult
    if tp < TP_FLOOR: tp = TP_FLOOR
    if tp > TP_CAP: tp = TP_CAP
    return sl, tp

def simulate(all_data, max_hold, dd_gate, dd_base, dd_slope, thr, tp_mult):
    all_signals = []
    for sym, data in all_data.items():
        if data is None: continue
        cl, h, l, ap, probs, ts = data['cl'], data['h'], data['l'], data['ap'], data['probs'], data['ts']
        n = min(len(cl), len(probs))
        for k in range(n):
            lp, sp_, hp = probs[k, 0], probs[k, 1], probs[k, 2]
            if hp > thr: continue
            long_pass = lp > thr and lp >= sp_
            short_pass = sp_ > thr and sp_ > lp
            if long_pass:
                all_signals.append((ts[k], sym, 'buy', lp, k, data))
            elif short_pass:
                all_signals.append((ts[k], sym, 'sell', sp_, k, data))
    all_signals.sort(key=lambda x: x[0])
    positions = {}; cooldown = {}; trades = []
    for ts_val, sym, direction, score, k, data in all_signals:
        positions = {s: e for s, e in positions.items() if e > ts_val}
        cooldown = {s: e for s, e in cooldown.items() if e > ts_val}
        if sym in positions or sym in cooldown: continue
        if len(positions) >= MAX_POS: continue
        cl, h, l, ap = data['cl'], data['h'], data['l'], data['ap']
        atr_v = ap[k] if k < len(ap) else 1.0
        sl_pct, tp_pct = dynamicParams(score, atr_v, tp_mult)
        if direction == 'buy':
            sl_p = cl[k] * (1 - sl_pct / 100); tp_p = cl[k] * (1 + tp_pct / 100)
        else:
            sl_p = cl[k] * (1 + sl_pct / 100); tp_p = cl[k] * (1 - tp_pct / 100)
        peak = 0.0; exit_p = None
        je = min(k + max_hold + 1, len(cl))
        with np.errstate(divide='ignore', invalid='ignore'):
            for j in range(k + 1, je):
                if direction == 'buy':
                    pnl = (cl[j] / cl[k] - 1) * 100
                    if cl[j] >= tp_p: exit_p = tp_p; break
                    if cl[j] <= sl_p: exit_p = sl_p; break
                    if pnl > peak: peak = pnl
                    if peak > 0 and peak >= dd_gate:
                        ratio = dd_ratio_for(peak, dd_base, dd_slope)
                        if ratio > 0 and (peak - pnl) / peak > ratio:
                            exit_p = cl[j]; break
                else:
                    pnl = (1 - cl[j] / cl[k]) * 100
                    if cl[j] <= tp_p: exit_p = tp_p; break
                    if cl[j] >= sl_p: exit_p = sl_p; break
                    if pnl > peak: peak = pnl
                    if peak > 0 and peak >= dd_gate:
                        ratio = dd_ratio_for(peak, dd_base, dd_slope)
                        if ratio > 0 and (peak - pnl) / peak > ratio:
                            exit_p = cl[j]; break
        if exit_p is None: exit_p = cl[min(k + max_hold, len(cl) - 1)]
        pnl = (exit_p / cl[k] - 1) * 100 - FEE if direction == 'buy' else (1 - exit_p / cl[k]) * 100 - FEE
        positions[sym] = ts_val + max_hold * 300000
        cooldown[sym] = positions[sym] + COOLDOWN * 1000
        trades.append((direction, pnl))
    return trades

def pf(pnls):
    w = [p for p in pnls if p > 0]; lo = [p for p in pnls if p < 0]
    return abs(sum(w) / sum(lo)) if lo and sum(lo) != 0 else 9.9

def main():
    t0 = time.time()
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    booster = lgb.Booster(model_file=MODEL)
    all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts', [])) > 100]
    g_start = min(all_ts); g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts', [])) > 100)
    windows = []
    for i in range(int((g_end-g_start)/86400000-10)//5):
        ws = g_start+int(10*86400000)+int(i*5*86400000); we = ws+int(5*86400000)
        if we <= g_end: windows.append((ws, we))

    # 单线程预提取所有窗口 (LightGBM Booster.predict 非线程安全)
    all_window_data = []
    for wi, (ws, we) in enumerate(windows):
        ad = {}
        for sym in candles:
            try:
                r = backtest_window(candles, sym, booster, ws, we)
                if r is not None: ad[sym] = r
            except: pass
        all_window_data.append(ad)
        print(f"  窗口{wi+1}/{len(windows)} ({len(ad)}币)", flush=True)
    print(f"窗口提取 {time.time()-t0:.0f}s", flush=True)

    # 扫描网格: 持仓×回撤×阈值×TP倍数 (SL对齐Go confidence分档)
    hold_grid = [12, 24, 36]       # 60m/120m/180m (5m根数)
    dd_grid = [(2.0,0.50,0.05), (2.5,0.50,0.05), (2.0,0.40,0.05)]
    thr_grid = [0.5, 0.55, 0.6]
    tp_grid = [5, 6, 8]            # TP倍数 (Go默认5, 放宽到6/8看能否提PF)

    combos = [(mh, dg, t, tp) for mh in hold_grid for dg in dd_grid for t in thr_grid for tp in tp_grid]
    print(f"组合 {len(combos)}", flush=True)

    results = []
    for mh, (dg,db,ds), thr, tp in combos:
        wpfs = []; wns = []; alltr = []
        for ad in all_window_data:
            tr = simulate(ad, mh, dg, db, ds, thr, tp)
            pn = [p for _, p in tr]; wpfs.append(pf(pn) if pn else 0); wns.append(len(tr)); alltr += tr
        apf = np.mean(wpfs); wr = sum(1 for _, p in alltr if p > 0)/max(len(alltr),1)*100
        results.append((mh, dg, db, ds, thr, tp, apf, np.std(wpfs), np.mean(wns), wr))

    results.sort(key=lambda x: -x[6])
    print("="*100)
    print(f"{'持仓':>4}|{'DD门槛':>6}{'DD基':>5}{'斜率':>5}|{'阈值':>4}|{'TP':>3}|{'PF':>6}{'std':>6}{'信号':>6}{'WR%':>6}")
    print("-"*100)
    for mh, dg, db, ds, thr, tp, apf, std, ans, wr in results:
        mark = " <<<1.4" if apf >= 1.4 else ""
        print(f"{mh*5:>3}m | {dg:>5.1f}% {db:>4.2f} {ds:>4.2f} | {thr:>3.2f} | {tp:>2} | {apf:>5.2f} {std:>5.2f} {ans:>6.0f} {wr:>5.1f}{mark}")
    print(f"\n耗时 {time.time()-t0:.0f}s")

    out = [{'hold_m':int(a*5),'dd_gate':b,'dd_base':c,'dd_slope':d,'thr':e,'tp_mult':f,'pf':round(g,3),'pf_std':round(h,3),'n':int(i),'wr':round(j,1)} for a,b,c,d,e,f,g,h,i,j in results]
    json.dump(out, open(os.path.join(HERE,'sweep_sltp_aligned.json'),'w',encoding='utf-8'), ensure_ascii=False, indent=2)

if __name__ == '__main__':
    main()
