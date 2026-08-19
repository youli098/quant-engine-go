"""独立验证趋势回测: 纯Python, 不依赖Go代码.
Donchian N=20根4H突破, 持仓最多18根(3天). SL/TP用固定百分比(独立验证, 不拷Go的clamp).
目的: 交叉验证 Go回测器 trend_cmd.exe 的 PF 是否真实(若Python也算出~0.75说明没灌水).
"""
import json, math, sys

CACHE = "scripts/.cache_4h_v.json"
N = 20          # Donchian窗口
HOLD = 18       # 最大持仓根数(3天)
SL_PCT = 6.0    # 做空止损%
SL_PCT_LONG = 12.0
TP_PCT = 8.0
FEE = 0.0004 * 2  # 往返maker费

def atr_pct(h, l, c, n=14):
    tr = [0.0]*len(c)
    for i in range(1, len(c)):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    out = [0.0]*len(c)
    if len(c) < n: return out
    s = sum(tr[1:n+1])
    out[n] = s/n
    for i in range(n+1, len(c)):
        out[i] = (out[i-1]*(n-1)+tr[i])/n
    for i in range(len(c)):
        if c[i] > 0: out[i] = out[i]/c[i]*100
    return out

def backtest(sym_data):
    ts, o, h, l, c = sym_data['ts'], sym_data['o'], sym_data['h'], sym_data['l'], sym_data['c']
    n = len(c)
    if n < N+50: return []
    atrp = atr_pct(h, l, c)
    trades = []
    pos = None  # (dir, entry, entry_i, sl, tp)
    for i in range(N, n):
        if pos is not None:
            dir_, entry, ei, sl, tp = pos
            hi, lo, cl = h[i], l[i], c[i]
            cur = (cl/entry-1)*100 if dir_=='buy' else (1-cl/entry)*100
            exit_px, reason = None, None
            if dir_=='buy':
                if lo <= sl: exit_px, reason = sl, 'SL'
                elif hi >= tp: exit_px, reason = tp, 'TP'
            else:
                if hi >= sl: exit_px, reason = sl, 'SL'
                elif lo <= tp: exit_px, reason = tp, 'TP'
            if reason is None and i-ei >= HOLD:
                exit_px, reason = cl, 'timeout'
            if reason is not None:
                pnl = (exit_px/entry-1)*100 if dir_=='buy' else (1-exit_px/entry)*100
                pnl -= FEE*100
                trades.append(pnl)
                pos = None
            continue
        # 信号
        hh = max(h[i-N:i])
        ll = min(l[i-N:i])
        px = c[i]
        if px > hh:
            dir_ = 'buy'
        elif px < ll:
            dir_ = 'sell'
        else:
            continue
        slm = SL_PCT_LONG if dir_=='buy' else SL_PCT
        sl = px*(1-slm/100) if dir_=='buy' else px*(1+slm/100)
        tp = px*(1+TP_PCT/100) if dir_=='buy' else px*(1-TP_PCT/100)
        pos = (dir_, px, i, sl, tp)
    return trades

def main():
    d = json.load(open(CACHE))
    c = d['candles']
    allt = []
    for sym, v in c.items():
        allt += backtest(v)
    n = len(allt)
    win = sum(1 for x in allt if x > 0)
    w = sum(x for x in allt if x > 0)
    l = -sum(x for x in allt if x < 0)
    pf = w/l if l > 0 else 0
    print(f"Python独立验证 Donchian N={N} HOLD={HOLD}根 SL={SL_PCT}/{SL_PCT_LONG} TP={TP_PCT}")
    print(f"币数={len(c)} 笔数={n} 胜率={win/n*100:.1f}% PF={pf:.3f} 总={sum(allt):.1f}%")

if __name__ == '__main__':
    main()
