# -*- coding: utf-8 -*-
"""方向平衡检查: THR=0.55 下 116币并集 两OOS窗口 buy/sell 信号分布
backtest_oos 返回 (sym, direction, pnl) -> direction 在索引1
"""
import json, os, numpy as np, lightgbm as lgb
from ml_train_v6 import backtest_oos, feat35, calc_atr_pct

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT = os.path.join(HERE, 'ml_v6_results')
BOOSTER = os.path.join(OUT, 'model_v6.txt')
THR = float(os.environ.get('THR', '0.55'))
os.environ['THR'] = str(THR)

def main():
    d = json.load(open(CACHE, encoding='utf-8'))['candles']
    booster = lgb.Booster(model_file=BOOSTER)
    g_start = min(int(c['ts'][0]) for c in d.values() if c['ts'])
    w1 = (g_start + int(40*86400000), g_start + int(50*86400000))
    w2 = (g_start + int(50*86400000), g_start + int(60*86400000))
    wf = json.load(open(os.path.join(OUT, 'symbols_v6_wf.json'), encoding='utf-8'))['pf14']

    buy = sell = 0
    buy_w = buy_l = sell_w = sell_l = 0.0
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
                direction = t[1]  # (sym, direction, pnl)
                pnl = t[2]
                if direction == 'buy':
                    buy += 1
                    if pnl > 0: buy_w += pnl
                    else: buy_l += -pnl
                elif direction == 'sell':
                    sell += 1
                    if pnl > 0: sell_w += pnl
                    else: sell_l += -pnl
    tot = buy + sell
    print(f'THR={THR} 方向分布: buy={buy}({buy/tot*100:.1f}%) sell={sell}({sell/tot*100:.1f}%) 总={tot}')
    bpf = buy_w/buy_l if buy_l else 9.9
    spf = sell_w/sell_l if sell_l else 9.9
    print(f'  buy PF={bpf:.3f}(胜率{buy_w/(buy_w+buy_l)*100:.1f}%)  sell PF={spf:.3f}(胜率{sell_w/(sell_w+sell_l)*100:.1f}%)')

if __name__ == '__main__':
    main()
