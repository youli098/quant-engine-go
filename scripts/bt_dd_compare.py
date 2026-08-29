#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""
盈利回撤门槛(ddThresholdLong)对比回测
==========================================
目的: 验证 dd=1.2 / 1.5 / 2.0 三档 + peak计算方式(收盘价 vs K线内high/low)
      对 PF / 胜率 / 日均笔数 的影响。

严格对齐 trade/executor.go 现行实盘逻辑:
  - 出场优先级: SL/TP硬线(OCO) > 硬回撤 > 超时 > 软评分器
  - ddThresholdLong=2.0 ddThresholdShort=3.0  (executor.go L2072-2073)
  - ddRatio = max(0.10, 0.50 - peak*0.05)      (executor.go L2093-2096)
  - 软评分器 gate=40, 需 pnlPct>=1.0            (executor.go L2131,2160)
  - 权重 W_PNL25/W_DD25/W_WICK20/W_MOM0/W_OBI15/W_TIME15 (executor.go L2165-2170)
  - minHold=5min                                (executor.go L2141)
  - maxHold: long120/short120                   (config.json mr_max_hold_min_long/short)
  - 入场: 均值回归 dev_atr_mult=2.0(long)/3.0(short) (config.json L4-5)
  - SL: sl_atr_mult_long=12 / sl_atr_mult=8, TP: tp_atr_mult=5 (config.json)

PEAK_MODE:
  'close' = 只用收盘价更新peak (旧回测口径, 系统性低估peak)
  'intra' = 用K线内high(做多)/low(做空)更新peak (对齐实盘秒级轮询)
"""
import json, os, sys, math
from concurrent.futures import ThreadPoolExecutor

CACHE = os.path.join(os.path.dirname(__file__), '.cache_5m_60d.json')

# ── 实盘参数(对齐 config.json + executor.go) ──────────────────
LEV        = 12.0
FEE        = 0.10          # taker 双边约0.10%(用户实测)
GATE       = 40.0
W_PNL, W_DD, W_WICK, W_MOM, W_OBI, W_TIME = 25.0, 25.0, 20.0, 0.0, 15.0, 15.0
WICK_TH    = 0.6
MIN_HOLD   = 5.0           # min
MAX_HOLD_L = 120.0
MAX_HOLD_S = 120.0
DD_TH_SHORT= 3.0
DEV_L      = 2.0           # dev_atr_mult
DEV_S      = 3.0           # dev_atr_mult_short
SL_MULT_L  = 12.0
SL_MULT_S  = 8.0
TP_MULT    = 5.0
BAR_MIN    = 5.0
# ── 入场准入过滤(signal/signal.go L839-855) ──
ATR_FLOOR_L = 0.35         # atrFloorLong  做多ATR准入下限
ATR_FLOOR_S = 0.25         # atrFloorShort 做空ATR准入下限
RSI_LONG_MAX = 25.0        # RsiLongBase   做多RSI上限
RSI_SHORT_MIN = 60.0       # RsiShortFloor 做空RSI下限
SL_FLOOR_PCT = 3.0         # slFloorPct    SL下限(夹取)


def rsi_series(c, p=14):
    """Wilder RSI"""
    n = len(c)
    out = [50.0]*n
    if n <= p:
        return out
    gains = losses = 0.0
    for i in range(1, p+1):
        d = c[i]-c[i-1]
        gains += d if d > 0 else 0.0
        losses += -d if d < 0 else 0.0
    ag, al = gains/p, losses/p
    out[p] = 100.0 - 100.0/(1.0+ag/al) if al > 0 else 100.0
    for i in range(p+1, n):
        d = c[i]-c[i-1]
        g = d if d > 0 else 0.0
        ls = -d if d < 0 else 0.0
        ag = (ag*(p-1)+g)/p
        al = (al*(p-1)+ls)/p
        out[i] = 100.0 - 100.0/(1.0+ag/al) if al > 0 else 100.0
    return out


def ema(xs, p):
    k = 2.0 / (p + 1.0)
    out = [0.0] * len(xs)
    out[0] = xs[0]
    for i in range(1, len(xs)):
        out[i] = xs[i] * k + out[i-1] * (1 - k)
    return out


def atr_pct(h, l, c, p=14):
    """ATR百分比序列"""
    n = len(c)
    tr = [0.0] * n
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    out = [0.0] * n
    if n <= p:
        return out
    s = sum(tr[1:p+1]) / p
    out[p] = s / c[p] * 100.0 if c[p] > 0 else 0.0
    for i in range(p+1, n):
        s = (s * (p-1) + tr[i]) / p
        out[i] = s / c[i] * 100.0 if c[i] > 0 else 0.0
    return out


def dd_ratio(peak):
    r = 0.50 - peak * 0.05
    return r if r >= 0.10 else 0.10


def run_symbol(bars, dd_th_long, peak_mode):
    """单币回测, 返回 [(dir, pnl_after_fee), ...]"""
    o, h, l, c = bars['o'], bars['h'], bars['l'], bars['c']
    n = len(c)
    if n < 100:
        return []
    e20  = ema(c, 20)
    atrp = atr_pct(h, l, c, 14)
    rsi  = rsi_series(c, 14)

    trades = []
    pos = None   # dict(dir, entry, ts, peak, sl, tp)

    for i in range(20, n - 1):
        if pos is not None:
            held = (i - pos['ts']) * BAR_MIN
            d, ent = pos['dir'], pos['entry']

            # ── 1) SL/TP 硬线 (OCO服务端, 最高优先) ──
            if d == 'buy':
                if l[i] <= ent * (1 - pos['sl']/100):
                    trades.append((d, -pos['sl']*LEV - FEE)); pos = None; continue
                if h[i] >= ent * (1 + pos['tp']/100):
                    trades.append((d,  pos['tp']*LEV - FEE)); pos = None; continue
            else:
                if h[i] >= ent * (1 + pos['sl']/100):
                    trades.append((d, -pos['sl']*LEV - FEE)); pos = None; continue
                if l[i] <= ent * (1 - pos['tp']/100):
                    trades.append((d,  pos['tp']*LEV - FEE)); pos = None; continue

            # 当前浮盈(收盘价)
            pnl = (c[i]/ent - 1)*100 if d == 'buy' else (1 - c[i]/ent)*100

            # ── peak 更新 ──
            if peak_mode == 'intra':
                # 对齐实盘秒级轮询: K线内极值即可能被捕捉到
                pk = (h[i]/ent - 1)*100 if d == 'buy' else (1 - l[i]/ent)*100
            else:
                pk = pnl
            if pk > pos['peak']:
                pos['peak'] = pk

            # ── 2) 硬回撤 (executor.go L2149-2157) ──
            dd_th = dd_th_long if d == 'buy' else DD_TH_SHORT
            if held >= MIN_HOLD and pos['peak'] >= dd_th and pos['peak'] > 0:
                ratio = dd_ratio(pos['peak'])
                if (pos['peak'] - pnl) / pos['peak'] > ratio:
                    trades.append((d, pnl*LEV - FEE)); pos = None; continue

            # ── 3) 超时硬平 (executor.go L2213) ──
            mh = MAX_HOLD_L if d == 'buy' else MAX_HOLD_S
            if held >= mh:
                trades.append((d, pnl*LEV - FEE)); pos = None; continue

            # ── 4) 软评分器 (executor.go L2160-2224) ──
            if held >= MIN_HOLD and pnl >= 1.0:
                pnl_t = max(0.0, min(pnl, 3.0)/3.0*W_PNL)
                dd_t = 0.0
                if pos['peak'] > 0.5:
                    ddv = max(0.0, (pos['peak'] - pnl)/pos['peak'])
                    dd_t = min(ddv, 1.0)*W_DD
                rng = h[i] - l[i]
                wick_t = 0.0
                if rng > 0:
                    if d == 'buy' and (h[i]-max(o[i],c[i]))/rng > WICK_TH:
                        wick_t = W_WICK
                    elif d == 'sell' and (min(o[i],c[i])-l[i])/rng > WICK_TH:
                        wick_t = W_WICK
                time_t = min(held/mh, 1.0)*W_TIME if held >= 0.5 else 0.0
                # obi/mom 回测无盘口数据, 置0(实盘 W_MOM=0, OBI需实时盘口)
                if pnl_t + dd_t + wick_t + time_t > GATE:
                    trades.append((d, pnl*LEV - FEE)); pos = None; continue
            continue

        # ── 入场: 均值回归 + ATR准入 + RSI过滤 (signal.go EvaluateMTF) ──
        a = atrp[i]
        if a <= 0 or e20[i] <= 0:
            continue
        dev = (c[i]/e20[i] - 1) * 100
        r = rsi[i]
        if dev <= -DEV_L * a:          # 超跌 → 做多
            if a < ATR_FLOOR_L:        # ATR准入下限
                continue
            if r > RSI_LONG_MAX:       # 做多RSI上限
                continue
            sl = max(SL_MULT_L*a, SL_FLOOR_PCT)   # SL下限夹取
            tp = TP_MULT*a
            if sl > 0 and tp > 0:
                pos = {'dir':'buy','entry':c[i],'ts':i,'peak':0.0,'sl':sl,'tp':tp}
        elif dev >= DEV_S * a:         # 超涨 → 做空
            if a < ATR_FLOOR_S:        # ATR准入下限
                continue
            if r < RSI_SHORT_MIN:      # 做空RSI下限
                continue
            sl = max(SL_MULT_S*a, SL_FLOOR_PCT)
            tp = TP_MULT*a
            if sl > 0 and tp > 0:
                pos = {'dir':'sell','entry':c[i],'ts':i,'peak':0.0,'sl':sl,'tp':tp}
    return trades


def stats(trades, days):
    if not trades:
        return None
    pnls = [t[1] for t in trades]
    wins = [p for p in pnls if p > 0]
    loss = [p for p in pnls if p <= 0]
    gp = sum(wins); gl = -sum(loss)
    pf = gp/gl if gl > 0 else float('inf')
    n = len(pnls)
    mean = sum(pnls)/n
    var = sum((p-mean)**2 for p in pnls)/n if n > 1 else 0.0
    sd = math.sqrt(var)
    t_stat = mean/(sd/math.sqrt(n)) if sd > 0 else 0.0
    return {
        'n': n, 'wr': len(wins)/n*100, 'pf': pf, 'total': sum(pnls),
        'mean': mean, 't': t_stat, 'per_day': n/days,
        'buy': sum(1 for x in trades if x[0]=='buy'),
        'sell': sum(1 for x in trades if x[0]=='sell'),
    }


def main():
    print('加载 418币 5m/60d 缓存...', flush=True)
    with open(CACHE, 'r', encoding='utf-8') as f:
        data = json.load(f)
    cd = data.get('candles', data)
    syms = list(cd.keys())
    bars_n = len(cd[syms[0]]['c'])
    days = bars_n * 5 / 60 / 24
    print(f'币种 {len(syms)}  每币{bars_n}根  ≈{days:.1f}天\n', flush=True)

    configs = [
        ('A 基线 dd=2.0 close-peak', 2.0, 'close'),
        ('B dd=2.0 intra-peak',      2.0, 'intra'),
        ('C dd=1.5 intra-peak',      1.5, 'intra'),
        ('D dd=1.2 intra-peak',      1.2, 'intra'),
        ('E dd=1.0 intra-peak',      1.0, 'intra'),
        ('F dd=1.2 close-peak',      1.2, 'close'),
    ]

    results = {}
    for name, ddth, pmode in configs:
        allt = []
        with ThreadPoolExecutor(max_workers=64) as ex:
            futs = {ex.submit(run_symbol, cd[s], ddth, pmode): s for s in syms}
            for fu in futs:
                try:
                    allt.extend(fu.result())
                except Exception:
                    pass
        results[name] = stats(allt, days)
        st = results[name]
        if st:
            print(f'{name:28s} n={st["n"]:6d} WR={st["wr"]:5.1f}% PF={st["pf"]:5.3f} '
                  f'总PnL={st["total"]:+9.1f}% 均={st["mean"]:+.3f}% t={st["t"]:6.2f} '
                  f'{st["per_day"]:6.1f}笔/天 B/S={st["buy"]}/{st["sell"]}', flush=True)
        else:
            print(f'{name:28s} 无成交', flush=True)

    print('\n' + '='*100)
    print('对比结论')
    print('='*100)
    base = results.get('A 基线 dd=2.0 close-peak')
    if base:
        for name, st in results.items():
            if not st or name.startswith('A '):
                continue
            print(f'{name:28s} ΔPF={st["pf"]-base["pf"]:+.3f}  ΔWR={st["wr"]-base["wr"]:+.1f}pp  '
                  f'Δ笔/天={st["per_day"]-base["per_day"]:+.1f}  Δ总PnL={st["total"]-base["total"]:+.1f}%')

    out = os.path.join(os.path.dirname(__file__), 'bt_dd_compare_result.json')
    with open(out, 'w', encoding='utf-8') as f:
        json.dump(results, f, ensure_ascii=False, indent=2)
    print(f'\n结果已存: {out}')


if __name__ == '__main__':
    main()
