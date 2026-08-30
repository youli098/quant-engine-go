#!/usr/bin/env python3
"""Walk-Forward 过拟合检测: 固定模型, 滚动窗口回测, 对齐实盘出场(SL/TP/盈利回撤/超时)"""
import json, os, numpy as np, lightgbm as lgb, time
from datetime import datetime
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, "ml_v6_results", "model_v6_wf.txt")
FEE = 0.08

# === 实盘出场参数 (对齐 trade/executor.go + engine/engine.go) ===
SL_MULT_LONG = 12.0   # 做空 SL = ATR * 12
SL_MULT_SHORT = 8.0   # 做多 SL = ATR * 8
TP_MULT = 5.0         # TP = ATR * 5
SL_FLOOR = 3.0        # SL 最低 3%
TP_FLOOR = 2.0        # TP 最低 2%
MAX_HOLD = 120        # 最大持仓 120 分钟

# 盈利回撤参数 (对齐 ddThresholdLong=2.0, ddThresholdShort=3.0, ddRatioFor)
DD_THRESHOLD_LONG = 2.0
DD_THRESHOLD_SHORT = 3.0

def dd_ratio_for(side, peak):
    if side == 'buy':
        gate = DD_THRESHOLD_LONG
    else:
        gate = DD_THRESHOLD_SHORT
    if peak <= gate:
        return 0
    r = 0.50 - peak * 0.05
    return max(0.10, r)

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

def backtest_window(candles, sym, booster, ws, we, platt_A=None, platt_B=None, LONG_THR=0.5, SHORT_THR=0.5, HOLD_THR=0.9):
    """对齐实盘出场的回测: SL/TP/盈利回撤/超时"""
    c = candles[sym]
    ts = np.array(c['ts']); n = len(ts)
    if n < 200: return []
    
    # 时间戳 → 索引
    mask = (ts >= ws) & (ts < we)
    vi = np.where(mask)[0]
    if len(vi) < 50: return []
    s, e = vi[0], vi[-1] + 1
    
    cl = np.array(c['c'], float)[s:e]; h = np.array(c['h'], float)[s:e]; l = np.array(c['l'], float)[s:e]
    o = np.array(c['o'], float)[s:e]
    ts_seg = ts[s:e]
    ap = atr_pct(h, l, cl, 14)
    feat = feat35({'ts': ts_seg.tolist(), 'c': cl.tolist(), 'h': h.tolist(), 'l': l.tolist(), 'o': o.tolist()})
    if feat is None or len(feat) == 0: return []
    
    raw = booster.predict(feat, raw_score=True)
    mx = raw.max(axis=1, keepdims=True)
    exps = np.exp(raw - mx); probs = exps / exps.sum(axis=1, keepdims=True)
    if platt_A is not None and platt_B is not None:
        for i in range(3):
            p = probs[:, i].copy(); mask = (p > 0) & (p < 1)
            logit = np.log(p / (1 - p + 1e-10)); cal = 1.0 / (1.0 + np.exp(-(platt_A[i] * logit + platt_B[i]))); p[mask] = cal[mask]; probs[:, i] = p
    s_sum = probs.sum(axis=1, keepdims=True); probs = probs / s_sum
    
    idx = np.arange(s, min(e, n - 1))
    
    trades = []
    for k in range(len(feat)):
        lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
        
        if hp > HOLD_THR:
            continue
        long_pass = lp > LONG_THR and lp >= sp
        short_pass = sp > SHORT_THR and sp > lp
        
        if long_pass and (not short_pass or lp >= sp):
            direction = 'buy'
        elif short_pass and (not long_pass or sp > lp):
            direction = 'sell'
        else:
            continue
        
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
        
        peak_pnl = 0.0
        exit_price = None
        reason = ''
        
        je = min(k + MAX_HOLD + 1, len(cl))
        if je <= k + 1:
            continue
        
        for j in range(k + 1, je):
            if direction == 'buy':
                pnl = (cl[j] / cl[k] - 1) * 100
                if cl[j] >= tp_price:
                    exit_price = tp_price; reason = 'TP'; break
                if cl[j] <= sl_price:
                    exit_price = sl_price; reason = 'SL'; break
                if pnl > peak_pnl:
                    peak_pnl = pnl
                if peak_pnl > 0:
                    dd_gate = DD_THRESHOLD_LONG
                    ratio = dd_ratio_for('buy', peak_pnl)
                    if peak_pnl >= dd_gate and ratio > 0:
                        retract = (peak_pnl - pnl) / peak_pnl
                        if retract > ratio:
                            exit_price = cl[j]; reason = f'DD(peak{peak_pnl:.1f}->cur{pnl:.1f})'; break
            else:
                pnl = (1 - cl[j] / cl[k]) * 100
                if cl[j] <= tp_price:
                    exit_price = tp_price; reason = 'TP'; break
                if cl[j] >= sl_price:
                    exit_price = sl_price; reason = 'SL'; break
                if pnl > peak_pnl:
                    peak_pnl = pnl
                if peak_pnl > 0:
                    dd_gate = DD_THRESHOLD_SHORT
                    ratio = dd_ratio_for('sell', peak_pnl)
                    if peak_pnl >= dd_gate and ratio > 0:
                        retract = (peak_pnl - pnl) / peak_pnl
                        if retract > ratio:
                            exit_price = cl[j]; reason = f'DD(peak{peak_pnl:.1f}->cur{pnl:.1f})'; break
        
        if exit_price is None:
            exit_price = cl[min(k + MAX_HOLD, len(cl) - 1)]
            reason = f'TIMEOUT({MAX_HOLD}m)'
        
        pnl_final = (exit_price / cl[k] - 1) * 100 - FEE if direction == 'buy' else (1 - exit_price / cl[k]) * 100 - FEE
        trades.append((int(ts_seg[k]), direction, pnl_final, reason))
    
    return trades

def pf(pnls):
    w = [p for p in pnls if p > 0]; lo = [p for p in pnls if p < 0]
    return abs(sum(w) / sum(lo)) if lo and sum(lo) != 0 else 9.9

def main():
    t0 = time.time()
    print("=" * 60)
    print("Walk-Forward 过拟合检测 (固定模型, 滚动窗口)")
    print("=" * 60)
    
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    all_ts = [candles[sym]['ts'][0] for sym in candles if len(candles[sym].get('ts', [])) > 100]
    g_start = min(all_ts)
    g_end = max(candles[sym]['ts'][-1] for sym in candles if len(candles[sym].get('ts', [])) > 100)
    
    booster = lgb.Booster(model_file=MODEL)
    # 注意: 新模型 Platt B 为负值会进一步压低概率, 回测用 raw softmax + 自适应阈值
    # Platt 校准在回测中效果不佳(训练集拟合, 测试集退化), 故回测不用
    platt_A = None; platt_B = None
    # raw softmax 概率中位约 0.25, 0.35 仍全拦死; 用 0.2 让信号出来观察稳定性
    LONG_THR = 0.2; SHORT_THR = 0.2; HOLD_THR = 0.9
    print(f"模型: {MODEL} (raw softmax, 阈值={LONG_THR})")
    
    # 6 个 5 天窗口
    window_days = 5
    total_days = (g_end - g_start) / 86400000
    n_windows = int((total_days - 10) / window_days)
    windows = []
    for i in range(n_windows):
        ws = g_start + int(10 * 86400000) + int(i * window_days * 86400000)
        we = ws + int(window_days * 86400000)
        if we <= g_end:
            windows.append((ws, we))
    
    print(f"窗口数: {len(windows)} (每窗口{window_days}天)")
    print()
    
    results = []
    for wi, (ws, we) in enumerate(windows):
        t1 = time.time()
        ws_str = datetime.utcfromtimestamp(ws / 1000).strftime('%m-%d')
        we_str = datetime.utcfromtimestamp(we / 1000).strftime('%m-%d')
        
        all_trades = []
        with ThreadPoolExecutor(max_workers=32) as ex:
            futs = {ex.submit(backtest_window, candles, sym, booster, ws, we, platt_A, platt_B, LONG_THR, SHORT_THR, HOLD_THR): sym for sym in candles}
            for fut in as_completed(futs):
                sym = futs[fut]
                try:
                    trs = fut.result()
                    all_trades.extend([(sym, d, p, r) for _, d, p, r in trs])
                except:
                    pass
        
        pnls = [p for _, _, p, _ in all_trades]
        buys = [p for _, d, p, _ in all_trades if d == 'buy']
        sells = [p for _, d, p, _ in all_trades if d == 'sell']
        
        rpf = pf(pnls) if pnls else 0
        rb_pf = pf(buys) if buys else 0
        rs_pf = pf(sells) if sells else 0
        wr = sum(1 for p in pnls if p > 0) / len(pnls) * 100 if pnls else 0
        
        results.append({
            'window': f"{ws_str}~{we_str}",
            'total': len(all_trades),
            'pf': rpf, 'wr': wr,
            'buy_pf': rb_pf, 'buy_n': len(buys),
            'sell_pf': rs_pf, 'sell_n': len(sells),
        })
        print(f"  [{wi+1}/{len(windows)}] {ws_str}~{we_str}: n={len(all_trades):4} PF={rpf:.2f} WR={wr:.1f}% | 多PF={rb_pf:.2f}(n{len(buys)}) 空PF={rs_pf:.2f}(n{len(sells)}) | {time.time()-t1:.1f}s")
    
    # 汇总
    print()
    print("=" * 60)
    print("汇总 (过拟合判断)")
    print("=" * 60)
    pfs = [r['pf'] for r in results]
    wrs = [r['wr'] for r in results]
    print(f"  PF 范围: {min(pfs):.2f} ~ {max(pfs):.2f} | 均值={np.mean(pfs):.2f} 标准差={np.std(pfs):.2f}")
    print(f"  WR 范围: {min(wrs):.1f}% ~ {max(wrs):.1f}% | 均值={np.mean(wrs):.1f}%")
    all_buys = sum(r['buy_n'] for r in results)
    all_sells = sum(r['sell_n'] for r in results)
    print(f"  多空交易比: {all_buys}:{all_sells} = {all_buys/max(all_sells,1):.2f}")
    
    if min(pfs) > 1.3 and np.std(pfs) < 0.5:
        verdict = "✅ 稳健 (各窗口 PF 稳定 >1.3)"
    elif min(pfs) < 1.0:
        verdict = "❌ 过拟合 (存在窗口 PF<1.0)"
    else:
        verdict = "⚠️ 中等 (PF 波动大, 部分窗口不稳定)"
    print(f"  判定: {verdict}")
    print(f"耗时: {time.time()-t0:.0f}s")

if __name__ == '__main__':
    main()
