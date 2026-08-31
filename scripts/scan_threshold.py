# -*- coding: utf-8 -*-
"""阈值敏感性: global 0.5 vs 0.6 (对 WF 并集116币, 两 OOS 窗口)
复用 backtest_oos 实盘口径(thr base=THR env, atr>1.5 +0.05, hold>0.9 观望)
THR 通过环境变量传入 (backtest_oos 内部读取)
输出: 日均信号量 / 聚合PF / WR / 笔数
"""
import json, os, numpy as np, lightgbm as lgb
from ml_train_v6 import backtest_oos, feat35, calc_atr_pct

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT = os.path.join(HERE, 'ml_v6_results')
BOOSTER = os.path.join(OUT, 'model_v6.txt')
THR = float(os.environ.get('THR', '0.5'))

def main():
    d = json.load(open(CACHE, encoding='utf-8'))['candles']
    booster = lgb.Booster(model_file=BOOSTER)
    g_start = min(int(c['ts'][0]) for c in d.values() if c['ts'])
    w1 = (g_start + int(40*86400000), g_start + int(50*86400000))
    w2 = (g_start + int(50*86400000), g_start + int(60*86400000))
    wf = json.load(open(os.path.join(OUT, 'symbols_v6_wf.json'), encoding='utf-8'))['pf14']
    print(f'阈值扫描 THR={THR} | 币数={len(wf)} | 窗口 W1[40,50d) W2[50,60d)')

    all_t, wins, gross_w, gross_l = [], 0, 0.0, 0.0
    for sym in wf:
        bars = d[sym]
        ts = np.array(bars['ts'], int); n = len(ts)
        if n < 200: continue
        for (s, e) in (w1, w2):
            mask = (ts >= s) & (ts < e); vi = np.where(mask)[0]
            if len(vi) < 80: continue
            ss, ee = vi[0], vi[-1] + 1
            cl = np.array(bars['c'], float)[ss:ee]; h = np.array(bars['h'], float)[ss:ee]
            l = np.array(bars['l'], float)[ss:ee]; v = np.array(bars['v'], float)[ss:ee]
            feat = feat35({'ts': ts[ss:ee], 'o': bars['o'][ss:ee], 'h': bars['h'][ss:ee],
                           'l': bars['l'][ss:ee], 'c': cl, 'v': v})
            if feat is None or len(feat) == 0: continue
            ap = calc_atr_pct(h, l, cl, 14)
            trades = backtest_oos(cl, h, l, feat, ap, lambda f: booster.predict(f), 0, len(cl), sym)
            for t in trades:
                p = t[2]
                all_t.append(p)
                if p > 0:
                    wins += 1; gross_w += p
                elif p < 0:
                    gross_l += -p
    n_t = len(all_t)
    pf = (gross_w / gross_l) if gross_l > 0 else 9.9
    wr = wins / n_t * 100 if n_t else 0
    daily = n_t / 20.0
    print(f'  THR={THR}: 笔数={n_t} 日均信号={daily:.1f} 聚合PF={pf:.3f} WR={wr:.1f}%')

if __name__ == '__main__':
    main()
