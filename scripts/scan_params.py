#!/usr/bin/env python3
"""扫描盈利回撤 + 最大持仓时间的最优参数"""
import json, os, numpy as np, lightgbm as lgb, time
from datetime import datetime
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')
FEE = 0.08
SL_MULT_LONG = 12.0; SL_MULT_SHORT = 8.0; TP_MULT = 5.0
SL_FLOOR = 3.0; TP_FLOOR = 2.0
MAX_POS = 5; PER_ROUND = 3; COOLDOWN = 900
LONG_THR = 0.6; SHORT_THR = 0.6; HOLD_THR = 0.9

def dd_ratio_for(peak, base=0.50, slope=0.05, min_r=0.10):
    r = base - peak * slope
    return max(min_r, r)

def atr_pct(h, l, c, p=14):
    """ATR% (trailing, 无泄漏) — 用于回测 SL/TP 计算"""
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p + 1, n): a[i] = (a[i-1] * (p-1) + tr[i]) / p
    return np.where(c > 0, a / c * 100, 0)

def feat35(c):
    """对齐 Go 实盘的 35维特征 (causal, 无泄漏), 返回 (n,35) 或 None"""
    n = len(c['ts'])
    if n < 80:
        return None
    ts = np.array(c['ts'], int)
    o = np.array(c['o'], float)
    h = np.array(c['h'], float)
    l = np.array(c['l'], float)
    cl = np.array(c['c'], float)
    v = np.array(c.get('v', [0.0] * n), float)
    f = extract_ml_features_aligned(ts, o, h, l, cl, v)
    if f is None:
        return None
    return f[:, :35]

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
    ts_seg = ts[s:e]
    ap = atr_pct(h, l, cl, 14)
    feat = feat35({'ts': ts_seg.tolist(), 'c': cl.tolist(), 'h': h.tolist(), 'l': l.tolist(), 'o': o.tolist()})
    if feat is None or len(feat) == 0: return None
    raw = booster.predict(feat, raw_score=True)
    mx = raw.max(axis=1, keepdims=True)
    exps = np.exp(raw - mx); probs = exps / exps.sum(axis=1, keepdims=True)
    return {'cl': cl, 'h': h, 'l': l, 'ap': ap, 'probs': probs, 'ts': ts_seg}

def simulate(all_data, max_hold, dd_gate, dd_base, dd_slope):
    all_signals = []
    for sym, data in all_data.items():
        if data is None: continue
        cl, h, l, ap, probs, ts = data['cl'], data['h'], data['l'], data['ap'], data['probs'], data['ts']
        n = min(len(cl), len(probs))
        for k in range(n):
            lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
            if hp > 0.9: continue
            long_pass = lp > LONG_THR and lp >= sp
            short_pass = sp > SHORT_THR and sp > lp
            if long_pass and (not short_pass or lp >= sp):
                all_signals.append((ts[k], sym, 'buy', lp, k, data))
            elif short_pass and (not long_pass or sp > lp):
                all_signals.append((ts[k], sym, 'sell', sp, k, data))
    all_signals.sort(key=lambda x: x[0])
    
    positions = {}; cooldown = {}; trades = []
    for ts_val, sym, direction, score, k, data in all_signals:
        positions = {s: e for s, e in positions.items() if e > ts_val}
        cooldown = {s: e for s, e in cooldown.items() if e > ts_val}
        if sym in positions or sym in cooldown: continue
        if len(positions) >= MAX_POS: continue
        
        cl, h, l, ap = data['cl'], data['h'], data['l'], data['ap']
        atr_v = ap[k] if k < len(ap) else 1.0
        if direction == 'buy':
            sl_p = cl[k] * (1 - max(atr_v * SL_MULT_LONG, SL_FLOOR) / 100)
            tp_p = cl[k] * (1 + max(atr_v * TP_MULT, TP_FLOOR) / 100)
        else:
            sl_p = cl[k] * (1 + max(atr_v * SL_MULT_SHORT, SL_FLOOR) / 100)
            tp_p = cl[k] * (1 - max(atr_v * TP_MULT, TP_FLOOR) / 100)
        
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
        hold = je - k - 1 if exit_p else max_hold
        exit_ts = ts[k] + hold * 300000
        positions[sym] = exit_ts
        cooldown[sym] = exit_ts + COOLDOWN * 1000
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
    all_ts = [candles[sym]['ts'][0] for sym in candles if len(candles[sym].get('ts', [])) > 100]
    g_start = min(all_ts)
    g_end = max(candles[sym]['ts'][-1] for sym in candles if len(candles[sym].get('ts', [])) > 100)
    window_days = 5
    n_windows = int((g_end - g_start) / 86400000 - 10) // window_days
    windows = []
    for i in range(n_windows):
        ws = g_start + int(10 * 86400000) + int(i * window_days * 86400000)
        we = ws + int(window_days * 86400000)
        if we <= g_end: windows.append((ws, we))

    # 参数扫描 (max_hold 单位: 分钟, 需换算为根数)
    max_holds_min = [30, 60, 90, 120, 180]  # 分钟
    max_holds = [m // 5 for m in max_holds_min]  # 换算为 5m 根数
    dd_params = [
        (2.0, 0.50, 0.05),  # 当前
        (1.5, 0.50, 0.05),  # 更敏感
        (2.0, 0.60, 0.05),  # 更宽松
        (2.0, 0.40, 0.05),  # 更紧
        (2.5, 0.50, 0.05),  # 高门槛
        (2.0, 0.50, 0.03),  # 更宽回撤
        (2.0, 0.50, 0.07),  # 更紧回撤
        (0.0, 0.50, 0.05),  # 关闭回撤
    ]
    
    combos = []
    for mh_min in max_holds_min:
        mh = mh_min // 5
        for dg, db, ds in dd_params:
            combos.append((mh_min, mh, dg, db, ds))
    
    print(f"窗口: {len(windows)}, 参数组合: {len(combos)}")
    print(f"阈值: {LONG_THR}, 仓位: {MAX_POS}, 冷却: {COOLDOWN}s")
    print()
    
    # 预提取所有窗口数据
    all_window_data = []
    for wi, (ws, we) in enumerate(windows):
        all_data = {}
        with ThreadPoolExecutor(max_workers=32) as ex:
            futs = {ex.submit(backtest_window, candles, sym, booster, ws, we): sym for sym in candles}
            for fut in as_completed(futs):
                sym = futs[fut]
                try:
                    data = fut.result()
                    if data is not None: all_data[sym] = data
                except: pass
        all_window_data.append(all_data)
        print(f"  窗口 {wi+1}/{len(windows)} 数据提取完成")
    
    print()
    results = []
    for mh_min, mh, dg, db, ds in combos:
        window_pfs = []; window_ns = []
        for wi, all_data in enumerate(all_window_data):
            trades = simulate(all_data, mh, dg, db, ds)
            pnls = [p for _, p in trades]
            rpf = pf(pnls) if pnls else 0
            window_pfs.append(rpf)
            window_ns.append(len(trades))
        avg_pf = np.mean(window_pfs)
        avg_n = np.mean(window_ns)
        pf_std = np.std(window_pfs)
        results.append((mh_min, dg, db, ds, avg_pf, pf_std, avg_n, window_pfs))
    
    results.sort(key=lambda x: -x[4])
    
    print("=" * 90)
    print("参数扫描结果 (按 PF 降序)")
    print("=" * 90)
    print(f"{'排名':>4} | {'持仓时间':>8} | {'DD门槛':>6} | {'DD基数':>6} | {'DD斜率':>6} | {'平均PF':>8} | {'PF标准差':>8} | {'平均信号':>8}")
    print("-" * 90)
    for rank, (mh, dg, db, ds, avg_pf, pf_std, avg_n, wpfs) in enumerate(results[:15], 1):
        print(f"{rank:>4} | {mh:>6}m | {dg:>5.1f}% | {db:>5.2f} | {ds:>5.2f} | {avg_pf:>7.2f} | {pf_std:>7.2f} | {avg_n:>8.0f}")
    
    print()
    print(f"最优参数: 持仓时间={results[0][0]}m, DD门槛={results[0][1]}%, DD基数={results[0][2]}, DD斜率={results[0][3]}")
    print(f"预期 PF={results[0][4]:.2f}, 信号量={results[0][6]:.0f}/窗口")
    print(f"耗时: {time.time()-t0:.0f}s")

if __name__ == '__main__':
    main()
