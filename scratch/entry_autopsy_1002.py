# -*- coding: utf-8 -*-
"""10-02 全天15笔+在持仓: 入场时刻K线画像 × 盈亏归因
   指标: 入场前1h/6h/24h涨幅, 24h区间位置, 前6h连阳占比, 时段(北京)"""
import json
import numpy as np
from datetime import datetime, timezone, timedelta

CST = timezone(timedelta(hours=8))
DATA = 'D:/okx/5m/{}_5m.json'

# (入场时间CST, 币, 入价, 平仓盈亏%或None, 原因)
TRADES = [
    ('2026-10-01 23:31', 'CASHCAT-USDT-SWAP', 0.1653, -3.65, '止损'),
    ('2026-10-02 00:05', 'MEGA-USDT-SWAP', 0.05191, 0.32, '超时'),
    ('2026-10-02 04:45', 'CASHCAT-USDT-SWAP', 0.1707, -0.49, '超时'),
    ('2026-10-02 05:52', 'DATA-USDT-SWAP', 0.2169, 0.01, '超时'),
    ('2026-10-02 08:16', 'SONY-USDT-SWAP', 23.74, -0.25, '超时'),
    ('2026-10-02 08:41', 'MEGA-USDT-SWAP', 0.05409, 2.34, 'TP'),
    ('2026-10-02 11:01', 'CASHCAT-USDT-SWAP', 0.1724, -3.62, '止损'),
    ('2026-10-02 11:06', 'FWDI-USDT-SWAP', 8.051, -2.12, '止损'),
    ('2026-10-02 16:07', 'SAND-USDT-SWAP', 0.05861, -8.13, '止损'),
    ('2026-10-02 17:56', 'SAND-USDT-SWAP', 0.0612, -8.12, '止损'),
    ('2026-10-02 20:46', 'CASHCAT-USDT-SWAP', 0.1771, -3.58, '止损'),
    ('2026-10-02 20:46', 'MAGIC-USDT-SWAP', 0.06031, 0.73, 'TP'),
]

def analyze():
    rows = []
    for tstr, coin, epx, pnl, why in TRADES:
        try:
            d = json.load(open(DATA.format(coin)))
        except Exception as e:
            rows.append((tstr, coin, pnl, why, None)); continue
        r = d['rows']
        ts = np.array([x[0] for x in r], np.int64)
        c = np.array([float(x[4]) for x in r], np.float64)
        o = np.array([float(x[1]) for x in r], np.float64)
        t_dt = datetime.strptime(tstr, '%Y-%m-%d %H:%M').replace(tzinfo=CST)
        t_ms = int(t_dt.timestamp() * 1000)
        i = int(np.searchsorted(ts, t_ms, side='right')) - 1
        if i < 288:
            rows.append((tstr, coin, pnl, why, None)); continue
        px0 = c[i]
        pre1h = (px0 / c[i-12] - 1) * 100 if c[i-12] > 0 else np.nan
        pre6h = (px0 / c[i-72] - 1) * 100 if c[i-72] > 0 else np.nan
        pre24h = (px0 / c[i-288] - 1) * 100 if c[i-288] > 0 else np.nan
        h24 = c[i-288:i+1].max(); l24 = c[i-288:i+1].min()
        rng = (px0 - l24) / (h24 - l24) * 100 if h24 > l24 else 50
        ups = float((c[i-72:i] > o[i-72:i]).mean()) * 100
        rows.append((tstr, coin, pnl, why, (pre1h, pre6h, pre24h, rng, ups, int(t_dt.strftime('%H')))))
    print(f'{"时间":16s} {"币":22s} {"盈亏%":>7s} {"结局":4s} | {"前1h":>6s} {"前6h":>6s} {"前24h":>6s} {"区间%":>5s} {"连阳%":>5s} 时段')
    losers, winners = [], []
    for tstr, coin, pnl, why, m in rows:
        if m is None:
            print(f'{tstr:16s} {coin:22s} {pnl:>7.2f} {why:4s} | 数据不足'); continue
        pre1h, pre6h, pre24h, rng, ups, hh = m
        print(f'{tstr:16s} {coin:22s} {pnl:>7.2f} {why:4s} | {pre1h:>5.1f}% {pre6h:>5.1f}% {pre24h:>5.1f}% {rng:>5.0f} {ups:>5.0f} {hh:02d}点')
        (losers if pnl < 0 else winners).append(m)
    for name, grp in (('亏损单', losers), ('盈利单', winners)):
        if not grp: continue
        a = np.array(grp)
        print(f'\n{name}均值: 前1h {a[:,0].mean():+.1f}% 前6h {a[:,1].mean():+.1f}% 前24h {a[:,2].mean():+.1f}% 区间位置 {a[:,3].mean():.0f}% 连阳 {a[:,4].mean():.0f}%')
    # 关键分层: 前6h>0(追空) vs <=0
    print('\n=== 前6h动量分层(追空检验) ===')
    for label, pred in (('前6h>0(顺势追空)', lambda m: m[1] > 0), ('前6h<=0(逆势做空)', lambda m: m[1] <= 0)):
        g = [(p, m) for t, co, p, w, m in rows if m and pred(m)]
        if g:
            pnl_sum = sum(p for p, m in g)
            print(f'{label}: {len(g)}笔 合计{pnl_sum:+.2f}% 均{pnl_sum/len(g):+.2f}%')

if __name__ == '__main__':
    analyze()
