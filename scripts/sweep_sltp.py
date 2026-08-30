#!/usr/bin/env python3
# SL/TP × 持仓时间 扫描, 找 PF>=1.4 的最优组合 (对齐Go特征, 新模型)
import json, os, numpy as np, lightgbm as lgb, time
from concurrent.futures import ThreadPoolExecutor, as_completed
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')
FEE = 0.08
MAX_POS = 5; PER_ROUND = 3; COOLDOWN = 900
LONG_THR = 0.6; SHORT_THR = 0.6; HOLD_THR = 0.9
SL_FLOOR = 3.0; TP_FLOOR = 2.0

def dd_ratio_for(peak, base=0.50, slope=0.05, min_r=0.10):
    return max(min_r, base - peak * slope)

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
    feat = feat35({'ts': ts_seg.tolist(), 'c': cl.tolist(), 'h': h.tolist(), 'l': l.tolist(), 'o': o.tolist(), 'v': np.array(c.get('v',[0.0]*n))[s:e].tolist()})
    if feat is None or len(feat) == 0: return None
    raw = booster.predict(feat, raw_score=True)
    mx = raw.max(axis=1, keepdims=True)
    exps = np.exp(raw - mx); probs = exps / exps.sum(axis=1, keepdims=True)
    return {'cl': cl, 'h': h, 'l': l, 'ap': ap, 'probs': probs, 'ts': ts_seg}

def simulate(all_data, max_hold, dd_gate, dd_base, dd_slope, sl_l, sl_s, tp):
    all_signals = []
    for sym, data in all_data.items():
        if data is None: continue
        cl, h, l, ap, probs, ts = data['cl'], data['h'], data['l'], data['ap'], data['probs'], data['ts']
        n = min(len(cl), len(probs))
        for k in range(n):
            lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
            if hp > HOLD_THR: continue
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
            sl_p = cl[k] * (1 - max(atr_v * sl_l, SL_FLOOR) / 100)
            tp_p = cl[k] * (1 + max(atr_v * tp, TP_FLOOR) / 100)
        else:
            sl_p = cl[k] * (1 + max(atr_v * sl_s, SL_FLOOR) / 100)
            tp_p = cl[k] * (1 - max(atr_v * tp, TP_FLOOR) / 100)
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
    g_start = min(all_ts)
    g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts', [])) > 100)
    window_days = 5
    n_windows = int((g_end - g_start) / 86400000 - 10) // window_days
    windows = []
    for i in range(n_windows):
        ws = g_start + int(10 * 86400000) + int(i * window_days * 86400000)
        we = ws + int(window_days * 86400000)
        if we <= g_end: windows.append((ws, we))

    all_window_data = []
    for wi, (ws, we) in enumerate(windows):
        all_data = {}
        # [2026-08-30 修复] LightGBM Booster.predict 非线程安全, 多线程并发predict会被吞异常
        # 改为单线程预提取 (442币特征计算, 约60-120s, 可接受)
        for sym in candles:
            try:
                data = backtest_window(candles, sym, booster, ws, we)
                if data is not None: all_data[sym] = data
            except Exception: pass
        all_window_data.append(all_data)
        print(f"  窗口 {wi+1}/{len(windows)} 数据提取完成 ({len(all_data)}币)", flush=True)
    print(f"窗口提取完成 {len(all_window_data)}个, 耗时 {time.time()-t0:.0f}s", flush=True)

    # SL/TP 网格 + 持仓
    sl_l_grid = [5, 6, 8, 10]
    sl_s_grid = [4, 5, 6, 8]
    tp_grid = [5, 6, 8]
    hold_grid = [30, 60, 120, 180]
    combos = [(sl_l, sl_s, tp, mh) for sl_l in sl_l_grid for sl_s in sl_s_grid for tp in tp_grid for mh in hold_grid]
    print(f"组合: {len(combos)}, 阈值={LONG_THR}", flush=True)

    results = []
    for sl_l, sl_s, tp, mh in combos:
        wpfs = []; wns = []; alltr = []
        for all_data in all_window_data:
            trades = simulate(all_data, mh // 5, 2.0, 0.5, 0.05, sl_l, sl_s, tp)
            pnls = [p for _, p in trades]
            wpfs.append(pf(pnls) if pnls else 0)
            wns.append(len(trades))
            alltr += trades
        apf = np.mean(wpfs); ans = np.mean(wns)
        wr = sum(1 for _, p in alltr if p > 0) / len(alltr) * 100 if alltr else 0
        results.append((sl_l, sl_s, tp, mh, apf, np.std(wpfs), ans, wr))

    results.sort(key=lambda x: -x[4])
    print("=" * 96)
    print("SL/TP × 持仓 扫描 (对齐Go特征, 新模型, 阈值0.6)")
    print("=" * 96)
    print(f"{'SL_L':>4} {'SL_S':>4} {'TP':>3} {'持仓':>4} | {'PF':>6} {'PFstd':>6} {'信号':>6} {'WR%':>6}")
    print("-" * 96)
    for sl_l, sl_s, tp, mh, apf, std, ans, wr in results[:25]:
        mark = " <<<1.4" if apf >= 1.4 else ""
        print(f"{sl_l:>4} {sl_s:>4} {tp:>3} {mh:>3}m | {apf:>6.2f} {std:>6.2f} {ans:>6.0f} {wr:>6.1f}{mark}")
    print(f"\n耗时 {time.time()-t0:.0f}s")
    # 写文件
    out = [{'sl_l':a,'sl_s':b,'tp':c,'hold':d,'pf':round(e,3),'pf_std':round(f,3),'n':g,'wr':round(h,1)} for a,b,c,d,e,f,g,h in results]
    json.dump(out, open(os.path.join(HERE, 'sweep_sltp_result.json'), 'w', encoding='utf-8'), ensure_ascii=False, indent=2)

if __name__ == '__main__':
    main()
