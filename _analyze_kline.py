import numpy as np
from datetime import datetime

NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lgbrel12_full.npz'
d = np.load(NPZ, allow_pickle=True)
tl = d['timeline']
syms = d['syms']
CL = d['CL']
H = d['H']
L = d['L']
ATR = d['ATR']
PV = d['PV']
OK = d['OK']

def ms(s):
    return int(datetime.strptime(s, '%Y-%m-%d %H:%M:%S').timestamp() * 1000)

def find_idx(t_ms):
    return int(np.searchsorted(tl, t_ms))

def analyze(sym_name, entry_time_str, direction='sell', lookback_bars=72, forward_bars=72):
    """lookback 6小时(72根5m), forward 6小时"""
    si = list(syms).index(sym_name)
    t_ms = ms(entry_time_str)
    idx = find_idx(t_ms)
    if idx >= len(tl):
        print(f'{sym_name}: 时间超出范围')
        return

    print(f'\n{"="*80}')
    print(f'{sym_name}  开仓: {entry_time_str}  方向: {direction}')
    print(f'{"="*80}')

    start = max(0, idx - lookback_bars)
    end = min(len(tl), idx + forward_bars)

    # 开仓前 6 小时的走势
    prices_before = CL[start:idx, si]
    prices_after = CL[idx:end, si]
    atr_val = ATR[idx, si] if not np.isnan(ATR[idx, si]) else 0
    pv_val = PV[idx, si] if not np.isnan(PV[idx, si]) else 0

    if len(prices_before) == 0:
        print('  无历史数据')
        return

    p_now = CL[idx, si]
    p_6h_ago = prices_before[0]
    p_1h_ago = prices_before[-12] if len(prices_before) >= 12 else prices_before[0]
    p_30m_ago = prices_before[-6] if len(prices_before) >= 6 else prices_before[0]

    print(f'  开仓价: {p_now:.6g}  ATR: {atr_val:.6g} ({atr_val/p_now*100:.2f}%)  PV: {pv_val:.4f}')
    print(f'  6h前: {p_6h_ago:.6g}  1h前: {p_1h_ago:.6g}  30m前: {p_30m_ago:.6g}')
    print(f'  开仓前6h涨跌: {(p_now/p_6h_ago-1)*100:+.2f}%  1h: {(p_now/p_1h_ago-1)*100:+.2f}%  30m: {(p_now/p_30m_ago-1)*100:+.2f}%')

    # 开仓前趋势: 分段看
    print(f'\n  === 开仓前6小时每小时走势 ===')
    for h in range(6):
        s = max(0, idx - (6-h)*12)
        e = idx - (5-h)*12
        if e <= s:
            continue
        seg = CL[s:e, si]
        seg_h = H[s:e, si]
        seg_l = L[s:e, si]
        if len(seg) < 2 or np.isnan(seg[0]):
            continue
        o, c = seg[0], seg[-1]
        hi, lo = np.nanmax(seg_h), np.nanmin(seg_l)
        t_str = datetime.fromtimestamp(tl[s]/1000).strftime('%H:%M')
        print(f'    {t_str}  开{o:.6g} 收{c:.6g} 高{hi:.6g} 低{lo:.6g}  涨跌{(c/o-1)*100:+.2f}%')

    # 开仓后6小时(实际结果)
    print(f'\n  === 开仓后6小时每小时走势 ===')
    for h in range(6):
        s = idx + h*12
        e = idx + (h+1)*12
        if e > len(tl):
            e = len(tl)
        if e <= s:
            continue
        seg = CL[s:e, si]
        seg_h = H[s:e, si]
        seg_l = L[s:e, si]
        if len(seg) < 2 or np.isnan(seg[0]):
            continue
        o, c = seg[0], seg[-1]
        hi, lo = np.nanmax(seg_h), np.nanmin(seg_l)
        t_str = datetime.fromtimestamp(tl[s]/1000).strftime('%H:%M')
        pnl_str = ''
        if direction == 'sell':
            pnl_str = f'  空盈亏{(1-c/p_now)*100:+.2f}%'
        else:
            pnl_str = f'  多盈亏{(c/p_now-1)*100:+.2f}%'
        print(f'    {t_str}  开{o:.6g} 收{c:.6g} 高{hi:.6g} 低{lo:.6g}  涨跌{(c/o-1)*100:+.2f}%{pnl_str}')

    # 关键指标
    if len(prices_before) >= 20:
        ma20 = np.nanmean(prices_before[-20:])
        ma60 = np.nanmean(prices_before[-60:]) if len(prices_before) >= 60 else np.nanmean(prices_before)
        print(f'\n  === 技术面 ===')
        print(f'  MA20: {ma20:.6g}  MA60: {ma60:.6g}')
        print(f'  价格 vs MA20: {(p_now/ma20-1)*100:+.2f}%  vs MA60: {(p_now/ma60-1)*100:+.2f}%')
        # 连续涨跌
        streak = 0
        for i in range(len(prices_before)-1, 0, -1):
            if np.isnan(prices_before[i]) or np.isnan(prices_before[i-1]):
                break
            if direction == 'sell':
                if prices_before[i] > prices_before[i-1]:
                    streak += 1
                else:
                    break
            else:
                if prices_before[i] < prices_before[i-1]:
                    streak += 1
                else:
                    break
        print(f'  开仓前连续{"涨" if direction=="sell" else "跌"}: {streak} 根5m')
        # 距离6h高点/低点
        h6_high = np.nanmax(H[start:idx, si])
        h6_low = np.nanmin(L[start:idx, si])
        print(f'  6h高点: {h6_high:.6g} ({(p_now/h6_high-1)*100:+.2f}%)  6h低点: {h6_low:.6g} ({(p_now/h6_low-1)*100:+.2f}%)')

# 分析所有夜间大亏交易
trades = [
    ('BB-USDT-SWAP',   '2026-09-28 23:06:52', 'sell', -3.05),
    ('ONE-USDT-SWAP',  '2026-09-28 23:14:12', 'sell', -1.38),
    ('NMR-USDT-SWAP',  '2026-09-29 02:39:17', 'sell', -3.11),
    ('NMR-USDT-SWAP',  '2026-09-29 06:18:37', 'sell', -2.87),
    ('STRC-USDT-SWAP', '2026-09-28 22:39:50', 'sell', -0.21),
    ('GRT-USDT-SWAP',  '2026-09-29 03:15:09', 'sell', -0.17),
    # 对比: 同期盈利的
    ('HBAR-USDT-SWAP', '2026-09-29 02:17:39', 'sell', +1.75),
    ('GRAM-USDT-SWAP', '2026-09-29 03:10:24', 'sell', +1.83),
    ('ONE-USDT-SWAP',  '2026-09-28 22:38:45', 'sell', +1.43),
    ('KIOXIA-USDT-SWAP','2026-09-28 22:38:51', 'sell', +0.87),
]

for sym, t, d, pnl in trades:
    print(f'\n\n>>> {sym} {t} {d} PnL={pnl:+.2f}U')
    analyze(sym, t, d)
