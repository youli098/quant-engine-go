# -*- coding: utf-8 -*-
"""做空回测：夜间时段过滤效果对比
信号源: sig_lgbrel12_full.npz (rel12 真信号)
做空参数: thr=0.30 (PV<0.30), SL=8%, TP=12%, maxHold=240min
对比: 无过滤 vs 各种夜间过滤窗口
"""
import numpy as np
import datetime
import sys

NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lgbrel12_full.npz'

def load():
    d = np.load(NPZ, allow_pickle=True)
    return d['timeline'], d['syms'], d['CL'], d['ATR'], d['PV'], d['OK']

def run_short_backtest(tl, CL, ATR, PV, OK, syms,
                        thr=0.30, sl_pct=8.0, tp_pct=12.0,
                        max_hold_min=240, fee=0.0005,
                        hour_filter=None, top_n=0):
    """
    hour_filter: None = 无过滤; set(range(a,b)) = 只允许这些小时(UTC+8)开仓
    top_n: 0=全部; >0=只取 PV 最低的 N 个
    """
    n_bars, n_syms = CL.shape
    bar_ms = 300000  # 5min
    max_hold_bars = max_hold_min // 5

    # 预计算小时数组
    hours = np.array([datetime.datetime.fromtimestamp(t/1000).hour for t in tl])

    trades = []
    # 每币独立持仓状态
    in_pos = np.zeros(n_syms, dtype=bool)
    entry_px = np.zeros(n_syms)
    entry_atr = np.zeros(n_syms)
    entry_bar = np.zeros(n_syms, dtype=int)
    entry_sl = np.zeros(n_syms)
    entry_tp = np.zeros(n_syms)

    for i in range(n_bars):
        # 先检查平仓
        for s in range(n_syms):
            if not in_pos[s]:
                continue
            px = CL[i, s]
            if np.isnan(px):
                continue
            # SL: 做空方向, 价格上涨到 entry*(1+sl%) 触发
            if px >= entry_sl[s]:
                pnl = (1 - px/entry_px[s]) * 100 - fee*2*100
                trades.append((tl[i], syms[s], 'SL', pnl, (i-entry_bar[s])*5, entry_px[s], px))
                in_pos[s] = False
                continue
            # TP: 价格下跌到 entry*(1-tp%) 触发
            if px <= entry_tp[s]:
                pnl = (1 - px/entry_px[s]) * 100 - fee*2*100
                trades.append((tl[i], syms[s], 'TP', pnl, (i-entry_bar[s])*5, entry_px[s], px))
                in_pos[s] = False
                continue
            # 超时
            if (i - entry_bar[s]) >= max_hold_bars:
                pnl = (1 - px/entry_px[s]) * 100 - fee*2*100
                trades.append((tl[i], syms[s], 'TIME', pnl, (i-entry_bar[s])*5, entry_px[s], px))
                in_pos[s] = False

        # 开仓信号
        if hour_filter is not None and hours[i] not in hour_filter:
            continue

        for s in range(n_syms):
            if in_pos[s]:
                continue
            if not OK[i, s]:
                continue
            pv = PV[i, s]
            if np.isnan(pv) or pv >= thr:
                continue
            px = CL[i, s]
            atr = ATR[i, s]
            if np.isnan(px) or px <= 0 or np.isnan(atr) or atr <= 0:
                continue
            # ATR 过滤
            atr_pct = atr / px * 100
            if atr_pct < 0.3:
                continue

            in_pos[s] = True
            entry_px[s] = px
            entry_atr[s] = atr
            entry_bar[s] = i
            entry_sl[s] = px * (1 + sl_pct/100)
            entry_tp[s] = px * (1 - tp_pct/100)

    # 收尾: 未平仓按最后价平
    for s in range(n_syms):
        if in_pos[s]:
            px = CL[-1, s]
            if not np.isnan(px):
                pnl = (1 - px/entry_px[s]) * 100 - fee*2*100
                trades.append((tl[-1], syms[s], 'END', pnl, (n_bars-1-entry_bar[s])*5, entry_px[s], px))

    return trades

def stats(trades, label):
    if not trades:
        print(f'{label}: 0 笔')
        return
    pnls = [t[3] for t in trades]
    wins = [p for p in pnls if p > 0]
    losses = [p for p in pnls if p <= 0]
    total = sum(pnls)
    n = len(pnls)
    wr = len(wins)/n*100 if n else 0
    avg_w = np.mean(wins) if wins else 0
    avg_l = np.mean(losses) if losses else 0
    pf = abs(sum(wins)/sum(losses)) if losses and sum(losses) != 0 else float('inf')
    # 连乘复利 (假设每笔固定仓位)
    eq = 1.0
    for p in pnls:
        eq *= (1 + p/100)
    # 最大回撤
    eq_curve = [1.0]
    for p in pnls:
        eq_curve.append(eq_curve[-1] * (1 + p/100))
    peak = eq_curve[0]
    max_dd = 0
    for v in eq_curve:
        if v > peak:
            peak = v
        dd = (peak - v) / peak
        if dd > max_dd:
            max_dd = dd

    # 按小时分布
    hour_pnl = {}
    for t in trades:
        ts, sym, reason, pnl, hold, ep, xp = t
        h = datetime.datetime.fromtimestamp(ts/1000).hour
        if h not in hour_pnl:
            hour_pnl[h] = {'pnl': 0, 'n': 0, 'w': 0}
        hour_pnl[h]['pnl'] += pnl
        hour_pnl[h]['n'] += 1
        if pnl > 0:
            hour_pnl[h]['w'] += 1

    print(f'\n{"="*60}')
    print(f'{label}')
    print(f'{"="*60}')
    print(f'  笔数={n}  胜率={wr:.1f}%  总盈亏={total:.2f}%  连乘={eq:.4f}  最大回撤={max_dd*100:.1f}%')
    print(f'  均盈={avg_w:.2f}%  均亏={avg_l:.2f}%  PF={pf:.2f}')
    print(f'  按小时:')
    for h in sorted(hour_pnl.keys()):
        s = hour_pnl[h]
        print(f'    {h:02d}:00  {s["n"]:>5}笔  胜{s["w"]:>4}  盈亏={s["pnl"]:>10.2f}%')
    return {'n': n, 'wr': wr, 'total': total, 'eq': eq, 'max_dd': max_dd*100, 'pf': pf}

def main():
    print('加载信号数据...')
    tl, syms, CL, ATR, PV, OK = load()
    print(f'  bars={len(tl)}  syms={len(syms)}  时间: {datetime.datetime.fromtimestamp(tl[0]/1000)} ~ {datetime.datetime.fromtimestamp(tl[-1]/1000)}')

    # 只跑最近 1 年 (足够统计)
    cutoff = tl[-1] - 365*24*3600*1000
    mask = tl >= cutoff
    tl2 = tl[mask]
    CL2 = CL[mask]
    ATR2 = ATR[mask]
    PV2 = PV[mask]
    OK2 = OK[mask]
    print(f'  回测区间: {datetime.datetime.fromtimestamp(tl2[0]/1000)} ~ {datetime.datetime.fromtimestamp(tl2[-1]/1000)}')

    configs = [
        ('无过滤 (基线)', None),
        ('只白天 08-23 (排 23-08)', set(range(8, 23))),
        ('排 23-02 (排美股夜盘)', set(range(0,23)) - {23, 0, 1}),
        ('排 23-06 (排深夜)', set(range(0,23)) - {23, 0, 1, 2, 3, 4, 5}),
        ('排 22-07 (排晚间+深夜)', set(range(0,22)) - set(range(0,7)) | set(range(7,22))),
        ('只凌晨 00-06', set(range(0, 6))),
        ('只下午 12-18', set(range(12, 18))),
    ]

    # 修正 config 4
    configs[4] = ('排 22-07 (排晚间+深夜)', set(range(7, 22)))

    results = []
    for label, hf in configs:
        trades = run_short_backtest(tl2, CL2, ATR2, PV2, OK2, syms,
                                     thr=0.30, sl_pct=8.0, tp_pct=12.0,
                                     max_hold_min=240, fee=0.0005,
                                     hour_filter=hf)
        r = stats(trades, label)
        if r:
            r['label'] = label
            results.append(r)

    print(f'\n{"="*60}')
    print(f'汇总对比')
    print(f'{"="*60}')
    print(f'{"方案":<30} {"笔数":>6} {"胜率":>6} {"总盈亏%":>10} {"连乘":>8} {"回撤%":>8} {"PF":>6}')
    print('-'*80)
    for r in results:
        print(f'{r["label"]:<30} {r["n"]:>6} {r["wr"]:>5.1f}% {r["total"]:>10.2f} {r["eq"]:>8.4f} {r["max_dd"]:>7.1f}% {r["pf"]:>6.2f}')

if __name__ == '__main__':
    main()
