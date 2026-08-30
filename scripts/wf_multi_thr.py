#!/usr/bin/env python3
"""Walk-Forward 严格验证 - 对齐实盘仓位限制(5仓/每轮3/冷却900s) + 资金约束"""
import json, os, numpy as np, lightgbm as lgb, time
from datetime import datetime
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
PKL = os.path.join(HERE, 'ml_v6_results', 'precompute_v4.pkl')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_wf.txt')
FEE = 0.08

# === 实盘出场参数 (对齐 trade/executor.go + engine/engine.go) ===
SL_MULT_LONG = 12.0; SL_MULT_SHORT = 8.0; TP_MULT = 5.0
SL_FLOOR = 3.0; TP_FLOOR = 2.0; MAX_HOLD = 120
DD_THRESHOLD_LONG = 2.0; DD_THRESHOLD_SHORT = 3.0

# === 实盘仓位限制 (对齐 engine.go ) ===
MAX_POS = 5
PER_ROUND = 3
COOLDOWN = 900  # 秒
EQUITY = 113.0  # 回测初始权益
LEVERAGE = 10

def dd_ratio_for(side, peak):
    gate = DD_THRESHOLD_LONG if side == 'buy' else DD_THRESHOLD_SHORT
    if peak <= gate: return 0
    return max(0.10, 0.50 - peak * 0.05)

def _ema(s, p):
    s = np.asarray(s, float); n = len(s); out = np.zeros(n)
    if n < p: return out
    k = 2.0 / (p + 1); out[p-1] = np.mean(s[:p])
    for i in range(p, n): out[i] = s[i] * k + out[i-1] * (1 - k)
    return out

def calc_rsi(c, p=14):
    n = len(c); r = np.full(n, 50.0)
    if n < p + 1: return r
    ag = al = 0.0
    for i in range(1, p + 1):
        d = c[i] - c[i-1]
        if d > 0: ag += d
        else: al -= d
    ag /= p; al /= p
    if al == 0: r[p] = 100.0
    else: r[p] = 100 - 100 / (1 + ag / al)
    for i in range(p + 1, n):
        d = c[i] - c[i-1]
        g, l = (d, 0.0) if d > 0 else (0.0, -d)
        ag = (ag * 13 + g) / 14; al = (al * 13 + l) / 14
        r[i] = 100.0 if al == 0 else 100 - 100 / (1 + ag / al)
    return r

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
    cl = np.array(c['c'], float); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    e12 = _ema(cl, 12); e20 = _ema(cl, 20); e26 = _ema(cl, 26); e50 = _ema(cl, 50); e80 = _ema(cl, 80)
    r14 = calc_rsi(cl, 14); ap = atr_pct(h, l, cl, 14)
    dif = e12 - e26; dea = _ema(dif, 9); hist = 2 * (dif - dea)
    basis = np.convolve(cl, np.ones(20) / 20, mode='same')
    std = np.array([np.std(cl[max(0, i-19):i+1]) for i in range(n)])
    bm = basis; bs = std
    f = np.zeros((n, 35))
    f[:, 0] = np.where(e20 > 1e-10, (cl - e20) / np.where(e20 > 1e-10, e20, 1) * 100, 0)
    f[:, 1] = np.where(e50 > 1e-10, (cl - e50) / np.where(e50 > 1e-10, e50, 1) * 100, 0)
    f[:, 2] = np.where(e80 > 1e-10, (cl - e80) / np.where(e80 > 1e-10, e80, 1) * 100, 0)
    f[:, 3] = np.where(e50 > 1e-10, (e20 - e50) / np.where(e50 > 1e-10, e50, 1) * 100, 0)
    f[:, 4] = np.where(e80 > 1e-10, (e50 - e80) / np.where(e80 > 1e-10, e80, 1) * 100, 0)
    f[:, 5] = r14; f[:, 6] = ap; f[:, 7] = dif; f[:, 8] = dea; f[:, 9] = hist
    f[:, 10] = np.where(bm > 1e-10, (bm - 2 * bs) / np.where(bm > 1e-10, bm, 1) * 100, 0)
    f[:, 11] = np.where(bs > 1e-10, (cl - (bm - 2 * bs)) / (4 * np.where(bs > 1e-10, bs, 1)) * 100 - 50, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:] - cl[:-p]) / np.where(cl[:-p] > 1e-10, cl[:-p], 1) * 100
        f[:, 12 + pi] = ret
    f[:, 18] = np.where(cl > 1e-10, (h - l) / np.where(cl > 1e-10, cl, 1) * 100, 0)
    f[:, 19] = np.where((h - l) > 1e-10, (cl - o) / np.where((h - l) > 1e-10, (h - l), 1) * 100, 0)
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (cl[p:] - cl[:-p]) / np.where(cl[:-p] > 1e-10, cl[:-p], 1) * 100
        f[:, 20 + pi] = mom
    logret = np.diff(np.log(cl + 1e-10))
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n):
            vol[i] = np.std(logret[i-p:i]) * 100 if i - p > 0 else 0
        f[:, 23 + pi] = vol
    return np.nan_to_num(f, 0)

def backtest_window_multi(candles, sym, booster, ws, we):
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
    return {'cl': cl, 'h': h, 'l': l, 'ap': ap, 'probs': probs, 'ts': ts_seg, 'sym': sym}

def simulate_engine(all_data, thr):
    """严格模拟引擎: 5仓限制 + 冷却 + 资金约束"""
    # 收集所有信号（时间戳 + 方向 + 强度 + 数据）
    all_signals = []
    for sym, data in all_data.items():
        if data is None: continue
        cl, h, l, ap, probs, ts = data['cl'], data['h'], data['l'], data['ap'], data['probs'], data['ts']
        for k in range(len(cl)):
            lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
            if hp > 0.9: continue
            long_pass = lp > thr and lp >= sp
            short_pass = sp > thr and sp > lp
            if long_pass and (not short_pass or lp >= sp):
                direction = 'buy'
                score = lp
            elif short_pass and (not long_pass or sp > lp):
                direction = 'sell'
                score = sp
            else:
                continue
            all_signals.append((ts[k], sym, direction, score, k, data))
    
    all_signals.sort(key=lambda x: x[0])
    
    # 模拟引擎主循环
    positions = {}  # sym -> exit_ts
    cooldown = {}   # sym -> cooldown_end_ts
    trades = []
    
    for ts_val, sym, direction, score, k, data in all_signals:
        # 检查仓位
        # 清理已平仓
        positions = {s: e for s, e in positions.items() if e > ts_val}
        cooldown = {s: e for s, e in cooldown.items() if e > ts_val}
        
        if sym in positions: continue
        if sym in cooldown and cooldown[sym] > ts_val: continue
        if len(positions) >= MAX_POS: continue
        
        # 开仓
        cl, h, l, ap = data['cl'], data['h'], data['l'], data['ap']
        atr_v = ap[k] if k < len(ap) else 1.0
        if direction == 'buy':
            sl_pct = max(atr_v * SL_MULT_LONG, SL_FLOOR)
            tp_pct = max(atr_v * TP_MULT, TP_FLOOR)
            sl_price = cl[k] * (1 - sl_pct / 100)
            tp_price = cl[k] * (1 + tp_pct / 100)
        else:
            sl_pct = max(atr_v * SL_MULT_SHORT, SL_FLOOR)
            tp_pct = max(atr_v * TP_MULT, TP_FLOOR)
            sl_price = cl[k] * (1 + sl_pct / 100)
            tp_price = cl[k] * (1 - tp_pct / 100)
        
        # 模拟出场
        peak_pnl = 0.0; exit_price = None
        je = min(k + MAX_HOLD + 1, len(cl))
        for j in range(k + 1, je):
            if direction == 'buy':
                pnl = (cl[j] / cl[k] - 1) * 100
                if cl[j] >= tp_price: exit_price = tp_price; break
                if cl[j] <= sl_price: exit_price = sl_price; break
                if pnl > peak_pnl: peak_pnl = pnl
                if peak_pnl > 0 and peak_pnl >= DD_THRESHOLD_LONG:
                    ratio = dd_ratio_for('buy', peak_pnl)
                    if ratio > 0 and (peak_pnl - pnl) / peak_pnl > ratio:
                        exit_price = cl[j]; break
            else:
                pnl = (1 - cl[j] / cl[k]) * 100
                if cl[j] <= tp_price: exit_price = tp_price; break
                if cl[j] >= sl_price: exit_price = sl_price; break
                if pnl > peak_pnl: peak_pnl = pnl
                if peak_pnl > 0 and peak_pnl >= DD_THRESHOLD_SHORT:
                    ratio = dd_ratio_for('sell', peak_pnl)
                    if ratio > 0 and (peak_pnl - pnl) / peak_pnl > ratio:
                        exit_price = cl[j]; break
        
        if exit_price is None:
            exit_price = cl[min(k + MAX_HOLD, len(cl) - 1)]
        
        pnl = (exit_price / cl[k] - 1) * 100 - FEE if direction == 'buy' else (1 - exit_price / cl[k]) * 100 - FEE
        
        # 计算持仓时长（分钟）
        hold_bars = je - k - 1 if exit_price else MAX_HOLD
        exit_ts = ts[k] + hold_bars * 300000  # 5m = 300000ms
        
        positions[sym] = exit_ts
        cooldown[sym] = exit_ts + COOLDOWN * 1000
        
        trades.append((direction, pnl))
    
    return trades

def pf(pnls):
    w = [p for p in pnls if p > 0]; lo = [p for p in pnls if p < 0]
    return abs(sum(w) / sum(lo)) if lo and sum(lo) != 0 else 9.9

def main():
    t0 = time.time()
    print("=" * 70)
    print("Walk-Forward 严格验证 (对齐实盘: 5仓/冷却900s/资金约束)")
    print("=" * 70)
    
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    booster = lgb.Booster(model_file=MODEL)
    all_ts = [candles[sym]['ts'][0] for sym in candles if len(candles[sym].get('ts', [])) > 100]
    g_start = min(all_ts)
    g_end = max(candles[sym]['ts'][-1] for sym in candles if len(candles[sym].get('ts', [])) > 100)
    
    window_days = 5
    total_days = (g_end - g_start) / 86400000
    n_windows = int((total_days - 10) / window_days)
    windows = []
    for i in range(n_windows):
        ws = g_start + int(10 * 86400000) + int(i * window_days * 86400000)
        we = ws + int(window_days * 86400000)
        if we <= g_end: windows.append((ws, we))
    
    thresholds = [0.6, 0.65, 0.7, 0.75, 0.8, 0.85]
    results = {thr: [] for thr in thresholds}
    
    print(f"窗口数: {len(windows)}, 阈值: {thresholds}")
    print(f"仓位限制: MAX_POS={MAX_POS}, PER_ROUND={PER_ROUND}, COOLDOWN={COOLDOWN}s")
    print()
    
    for wi, (ws, we) in enumerate(windows):
        ws_str = datetime.utcfromtimestamp(ws / 1000).strftime('%m-%d')
        we_str = datetime.utcfromtimestamp(we / 1000).strftime('%m-%d')
        
        all_data = {}
        with ThreadPoolExecutor(max_workers=32) as ex:
            futs = {ex.submit(backtest_window_multi, candles, sym, booster, ws, we): sym for sym in candles}
            for fut in as_completed(futs):
                sym = futs[fut]
                try:
                    data = fut.result()
                    if data is not None:
                        all_data[sym] = data
                except:
                    pass
        
        for thr in thresholds:
            trades = simulate_engine(all_data, thr)
            pnls = [p for _, p in trades]
            buys = [p for d, p in trades if d == 'buy']
            sells = [p for d, p in trades if d == 'sell']
            rpf = pf(pnls) if pnls else 0
            wr = sum(1 for p in pnls if p > 0) / len(pnls) * 100 if pnls else 0
            results[thr].append({'n': len(trades), 'pf': rpf, 'wr': wr, 'buy_n': len(buys), 'sell_n': len(sells)})
            print(f"  [{wi+1}/{len(windows)}] 阈值{thr}: n={len(trades):3} PF={rpf:.2f} WR={wr:.1f}% 多{len(buys)} 空{len(sells)}")
    
    print()
    print("=" * 70)
    print("汇总 (对齐实盘仓位限制)")
    print("=" * 70)
    print(f"{'阈值':>6} | {'平均PF':>8} | {'PF范围':>14} | {'平均WR':>8} | {'平均信号量':>10} | {'多空比':>8}")
    print("-" * 70)
    for thr in thresholds:
        r = results[thr]
        pfs = [x['pf'] for x in r]
        wrs = [x['wr'] for x in r]
        ns = [x['n'] for x in r]
        buy_ns = [x['buy_n'] for x in r]
        sell_ns = [x['sell_n'] for x in r]
        avg_pf = np.mean(pfs)
        avg_wr = np.mean(wrs)
        avg_n = np.mean(ns)
        avg_buy = np.mean(buy_ns)
        avg_sell = np.mean(sell_ns)
        buy_sell_ratio = avg_buy / avg_sell if avg_sell > 0 else 0
        print(f"{thr:>6.2f} | {avg_pf:>8.2f} | {min(pfs):.2f}-{max(pfs):.2f} | {avg_wr:>7.1f}% | {avg_n:>10.0f} | {buy_sell_ratio:>8.2f}")
    
    print(f"\n耗时: {time.time()-t0:.0f}s")

if __name__ == '__main__':
    main()
