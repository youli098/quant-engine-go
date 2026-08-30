# -*- coding: utf-8 -*-
"""
Phase 4: SL/TP 盈利+回撤最优参数扫描 (对齐实盘口径)
在已训练的对齐模型上, 扫描 TP_MULT × MAX_HOLD 网格, 计算聚合 PF / WR / 交易数 / 最大回撤,
找出盈利与回撤最优组合, 与实盘当前参数 (TP=8xATR, MAX_HOLD=18) 对比。
SL 分档逻辑与实盘一致 (conf>0.7→12, >0.55→10, >0.4→8, else→6), 不扫描 (实盘硬编码)。
"""
import json, os, time, numpy as np, lightgbm as lgb
from feat_align import extract_ml_features_aligned
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT = os.path.join(HERE, 'ml_v6_results')
BOOSTER = os.path.join(OUT, 'model_v6.txt')
FEE = 0.08

# 回测参数 (与实盘一致, 不扫描的部分)
SL_FLOOR = 1.5; SL_CAP = 12.0
TP_CAP = 12.0
THR_L = 0.50; THR_S = 0.50; THR_H = 0.90

TP_GRID = [5.0, 6.0, 7.0, 8.0, 9.0, 10.0]
MH_GRID = [12, 15, 18, 21, 24]


def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n):
        a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c > 0, a/c*100, 0)


def feat35(ts, o, h, l, cl, v):
    n = len(ts)
    if n < 80: return None
    f = extract_ml_features_aligned(np.array(ts, int), o, h, l, cl, v)
    return f[:n, :35] if f is not None else None


def dyn_sl(conf, atr_v):
    if conf > 0.7: sl = 12.0
    elif conf > 0.55: sl = 10.0
    elif conf > 0.4: sl = 8.0
    else: sl = 6.0
    return min(max(atr_v*sl, SL_FLOOR), SL_CAP)


def backtest_coin(sym, bars, booster, tp_mult, max_hold):
    """返回该币在给定参数下的有序 pnl 列表"""
    c = bars
    ts = np.array(c['ts'], int)
    n = len(ts)
    if n < 200: return []
    g_start = min(ts)
    oos_s = g_start + int(50*86400000)
    oos_e = g_start + int(60*86400000)
    mask = (ts >= oos_s) & (ts < oos_e)
    vi = np.where(mask)[0]
    if len(vi) < 80: return []
    s, e = vi[0], vi[-1]+1
    cl = np.array(c['c'], float)[s:e]; h = np.array(c['h'], float)[s:e]
    l = np.array(c['l'], float)[s:e]; v = np.array(c['v'], float)[s:e]
    feat = feat35(ts[s:e], c['o'][s:e], c['h'][s:e], c['l'][s:e], cl, v)
    if feat is None or len(feat) == 0: return []
    ap = atr_pct(h, l, cl, 14)
    probs = booster.predict(feat)
    pnls = []
    for i in range(len(probs)):
        lp, sp, hp = probs[i, 0], probs[i, 1], probs[i, 2]
        atr_v = float(ap[i]) if ap[i] > 0 else 1.0
        tl, ts_ = THR_L, THR_S
        if atr_v > 1.5: tl += 0.05; ts_ += 0.05
        if hp > THR_H: continue
        longP = (lp >= tl) and (lp >= sp)
        shortP = (sp >= ts_) and (sp >= lp)
        if not longP and not shortP: continue
        d = 'buy' if longP else 'sell'
        conf = max(lp, sp)
        sl_pct = dyn_sl(conf, atr_v)
        tp_pct = min(max(atr_v*tp_mult, 2.0), TP_CAP)
        if d == 'buy':
            slp = cl[i]*(1-sl_pct/100); tpp = cl[i]*(1+tp_pct/100)
            je = min(i+max_hold+1, len(cl))
            hsl = np.argmax(l[i+1:je] <= slp) if je > i+1 else 0
            htp = np.argmax(h[i+1:je] >= tpp) if je > i+1 else 0
        else:
            slp = cl[i]*(1+sl_pct/100); tpp = cl[i]*(1-tp_pct/100)
            je = min(i+max_hold+1, len(cl))
            hsl = np.argmax(h[i+1:je] >= slp) if je > i+1 else 0
            htp = np.argmax(l[i+1:je] <= tpp) if je > i+1 else 0
        if hsl == 0 and htp == 0:
            ep = cl[min(i+max_hold, len(cl)-1)]
        elif hsl > 0 and (htp == 0 or hsl < htp):
            ep = slp
        else:
            ep = tpp
        pnl = ((ep/cl[i]-1)*100-FEE) if d == 'buy' else ((1-ep/cl[i])*100-FEE)
        pnls.append(pnl)
    return pnls


def max_drawdown(pnls):
    if not pnls: return 0.0
    eq = np.cumsum(pnls)
    peak = np.maximum.accumulate(eq)
    dd = peak - eq
    return float(dd.max())


def main():
    t0 = time.time()
    d = json.load(open(CACHE, encoding='utf-8'))['candles']
    booster = lgb.Booster(model_file=BOOSTER)
    # 只在 PF>=1.4 入选币上扫 (可操作集合)
    full = json.load(open(os.path.join(OUT, 'symbols_v6_full.json'), encoding='utf-8'))['pf14']
    passed = list(full.keys())
    print(f"扫描币数: {len(passed)} (PF>=1.4 入选集), 网格: TP={TP_GRID} MH={MH_GRID}")

    results = []
    for tp in TP_GRID:
        for mh in MH_GRID:
            all_pn = []
            with ThreadPoolExecutor(max_workers=32) as ex:
                futs = {ex.submit(backtest_coin, s, d[s], booster, tp, mh): s for s in passed}
                for fu in as_completed(futs):
                    all_pn.extend(fu.result())
            if not all_pn:
                continue
            w = [p for p in all_pn if p > 0]; lo = [p for p in all_pn if p < 0]
            pf = abs(sum(w)/sum(lo)) if lo else 9.9
            wr = len(w)/len(all_pn)*100
            dd = max_drawdown(all_pn)
            results.append((tp, mh, pf, wr, len(all_pn), dd))
            print(f"  TP={tp} MH={mh} -> PF={pf:.3f} WR={wr:.1f}% n={len(all_pn)} maxDD={dd:.2f}%", flush=True)

    results.sort(key=lambda r: (r[2], -r[5]), reverse=True)
    print("\n=== 扫描结果 (按PF降序, 回撤升序) ===")
    print(f"{'TP':>5} {'MH':>4} {'PF':>8} {'WR%':>7} {'n':>6} {'maxDD%':>8}")
    for r in results:
        mark = " <== 实盘当前" if (abs(r[0]-8.0) < 1e-9 and r[1] == 18) else ""
        print(f"{r[0]:>5.1f} {r[1]:>4} {r[2]:>8.3f} {r[3]:>7.1f} {r[4]:>6} {r[5]:>8.2f}{mark}")
    print(f"\n耗时 {time.time()-t0:.0f}s")
    # 保存
    with open(os.path.join(OUT, 'sweep_sltp_result.json'), 'w', encoding='utf-8') as f:
        json.dump(results, f, ensure_ascii=False, indent=2)


if __name__ == '__main__':
    main()
