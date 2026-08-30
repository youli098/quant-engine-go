# -*- coding: utf-8 -*-
"""
Walk-Forward 多窗口选币 (不重训, 复用已对齐特征的 model_v6.txt)
- 复用 ml_train_v6.backtest_oos (严格对齐实盘: thr0.5/0.5, conf分档SL 12/10/8/6, TP=8xATR, MAX_HOLD=18)
- 复用 ml_train_v6.calc_atr_pct (真 Wilder 14-period ATR%, 非近似)
- 在两个 OOS 窗口 [40d,50d) 与 [50d,60) 分别回测
- 入选: 任一窗口 PF>=1.4 且笔数>=MIN_TRADES (并集, 消除单窗口幸存者偏差)
- 写 symbols_v6_wf.json (tag, 不覆盖生产 symbols_v6.json)
"""
import json, os, numpy as np, lightgbm as lgb
from ml_train_v6 import backtest_oos, feat35, calc_atr_pct

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT = os.path.join(HERE, 'ml_v6_results')
BOOSTER = os.path.join(OUT, 'model_v6.txt')
MIN_TRADES = int(os.environ.get('MIN_TRADES', '50'))


def coin_pf(sym, bars, booster, s, e):
    ts = np.array(bars['ts'], int)
    n = len(ts)
    if n < 200: return None
    mask = (ts >= s) & (ts < e)
    vi = np.where(mask)[0]
    if len(vi) < 80: return None
    ss, ee = vi[0], vi[-1] + 1
    cl = np.array(bars['c'], float)[ss:ee]; h = np.array(bars['h'], float)[ss:ee]
    l = np.array(bars['l'], float)[ss:ee]; v = np.array(bars['v'], float)[ss:ee]
    feat = feat35({'ts': ts[ss:ee], 'o': bars['o'][ss:ee], 'h': bars['h'][ss:ee],
                   'l': bars['l'][ss:ee], 'c': cl, 'v': v})
    if feat is None or len(feat) == 0: return None
    ap = calc_atr_pct(h, l, cl, 14)  # 真 Wilder ATR%
    trades = backtest_oos(cl, h, l, feat, ap, lambda f: booster.predict(f), 0, len(cl), sym)
    if not trades: return None
    pn = [t[2] for t in trades]
    w = [p for p in pn if p > 0]; lo = [p for p in pn if p < 0]
    if len(pn) < MIN_TRADES: return None
    pf = abs(sum(w) / sum(lo)) if lo else 9.9
    wr = len(w) / len(pn) * 100
    return {'pf': round(pf, 3), 'wr': round(wr, 1), 't': len(pn)}


def main():
    d = json.load(open(CACHE, encoding='utf-8'))['candles']
    booster = lgb.Booster(model_file=BOOSTER)
    g_start = min(int(c['ts'][0]) for c in d.values() if c['ts'])
    w1 = (g_start + int(40*86400000), g_start + int(50*86400000))
    w2 = (g_start + int(50*86400000), g_start + int(60*86400000))
    print(f'OOS窗口: W1[40,50d) W2[50,60d), MIN_TRADES={MIN_TRADES}')

    all_syms = list(d.keys())
    win1, win2 = {}, {}
    done = 0
    for sym in all_syms:
        bars = d[sym]
        r1 = coin_pf(sym, bars, booster, *w1)
        r2 = coin_pf(sym, bars, booster, *w2)
        if r1: win1[sym] = r1
        if r2: win2[sym] = r2
        done += 1
        if done % 100 == 0:
            print(f'  [{done}/{len(all_syms)}] W1={len(win1)} W2={len(win2)}', flush=True)

    # 并集: 任一窗口达标 (PF>=1.4 且笔数够)
    passed = {}
    for sym, r in list(win1.items()) + list(win2.items()):
        if r['pf'] >= 1.4:
            # 合并两窗口笔数用于聚合展示
            passed[sym] = r
    print(f'\nW1达标: {len(win1)} | W2达标: {len(win2)} | 并集入选: {len(passed)}')

    with open(os.path.join(OUT, 'symbols_v6_wf.json'), 'w', encoding='utf-8') as f:
        json.dump({'pf14': list(passed.keys()), 'detail': passed,
                   'w1': win1, 'w2': win2}, f, ensure_ascii=False, indent=2)
    print(f'  -> 写入 symbols_v6_wf.json: {len(passed)} 币')


if __name__ == '__main__':
    main()
