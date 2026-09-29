# -*- coding: utf-8 -*-
"""12h涨幅>5% 禁空回测 — 内存优化版 (memmap + 按币分块)
信号源: sig_lrshort_full.npz (实盘口径)
参数: THR=0.30 SL=min(8*ATR%,8%) TP=12*ATR% HOLD=48bar fee=21.32bp
"""
import numpy as np
import os, datetime, gc

NPZ = r'E:\quant-cache\exp077_pool_npz\sig_lrshort_full.npz'
CACHE = r'C:\Users\A\AppData\Local\hermes\cache\scratch\btcache'

def load_cached():
    """优先用 btcache 的 .npy mmap, 没有则从 npz 加载"""
    os.makedirs(CACHE, exist_ok=True)
    files = {}
    for name in ['timeline', 'CL', 'ATR', 'PV', 'OK']:
        npy = os.path.join(CACHE, name + '.npy')
        if os.path.exists(npy):
            files[name] = np.load(npy, mmap_mode='r')
        else:
            print(f'  cache miss: {name}, loading from npz...')
            d = np.load(NPZ, allow_pickle=True)
            arr = d[name]
            np.save(npy, arr)
            files[name] = np.load(npy, mmap_mode='r')
            del d, arr
            gc.collect()
    return files

def run_backtest(tl, CL, ATR, PV, OK, thr=0.30, sl_cap=8.0, sl_atr=8.0,
                 tp_atr=12.0, hold_bars=48, fee_bp=21.32,
                 block_12h_pct=None, tag=''):
    """
    block_12h_pct: None=不过滤; >0 = 12h涨幅超过此%则禁止开空
    """
    n_bars = len(tl)
    n_syms = CL.shape[1]
    fee = fee_bp / 10000

    # 预计算 12h 涨幅 (144 根 5m bar)
    if block_12h_pct is not None:
        h12_shift = 144
    else:
        h12_shift = 0

    trades = []
    in_pos = np.zeros(n_syms, dtype=bool)
    entry_px = np.zeros(n_syms)
    entry_sl = np.zeros(n_syms)
    entry_tp = np.zeros(n_syms)
    entry_bar = np.zeros(n_syms, dtype=np.int64)

    CL_np = np.asarray(CL)  # mmap -> ndarray (read)
    ATR_np = np.asarray(ATR)
    PV_np = np.asarray(PV)
    OK_np = np.asarray(OK)
    tl_np = np.asarray(tl)

    for i in range(n_bars):
        # 平仓检查
        for s in range(n_syms):
            if not in_pos[s]:
                continue
            px = float(CL_np[i, s])
            if np.isnan(px) or px <= 0:
                continue
            if px >= entry_sl[s]:
                pnl = (1 - px/entry_px[s]) - fee*2
                trades.append(pnl)
                in_pos[s] = False
            elif px <= entry_tp[s]:
                pnl = (1 - px/entry_px[s]) - fee*2
                trades.append(pnl)
                in_pos[s] = False
            elif (i - entry_bar[s]) >= hold_bars:
                pnl = (1 - px/entry_px[s]) - fee*2
                trades.append(pnl)
                in_pos[s] = False

        # 开仓
        for s in range(n_syms):
            if in_pos[s]:
                continue
            if not OK_np[i, s]:
                continue
            pv = float(PV_np[i, s])
            if np.isnan(pv) or pv >= thr:
                continue
            px = float(CL_np[i, s])
            atr = float(ATR_np[i, s])
            if np.isnan(px) or px <= 0 or np.isnan(atr) or atr <= 0:
                continue
            # ATR 下限
            if atr / px * 100 < 0.3:
                continue
            # 12h 涨幅过滤
            if block_12h_pct is not None:
                if i >= h12_shift:
                    px_12h_ago = float(CL_np[i - h12_shift, s])
                    if not np.isnan(px_12h_ago) and px_12h_ago > 0:
                        chg = (px / px_12h_ago - 1) * 100
                        if chg > block_12h_pct:
                            continue
                # i < 144 时数据不够, 放行

            sl_pct = min(sl_atr * atr / px * 100, sl_cap)
            tp_pct = tp_atr * atr / px * 100
            in_pos[s] = True
            entry_px[s] = px
            entry_bar[s] = i
            entry_sl[s] = px * (1 + sl_pct / 100)
            entry_tp[s] = px * (1 - tp_pct / 100)

    # 收尾
    for s in range(n_syms):
        if in_pos[s]:
            px = float(CL_np[-1, s])
            if not np.isnan(px) and px > 0:
                pnl = (1 - px/entry_px[s]) - fee*2
                trades.append(pnl)

    return trades

def stats(pnls, label):
    if not pnls:
        print(f'{label}: 0 笔')
        return
    arr = np.array(pnls)
    n = len(arr)
    wins = (arr > 0).sum()
    total = arr.sum()
    wr = wins / n * 100
    eq = np.prod(1 + arr)  # 连乘
    pf = arr[arr > 0].sum() / abs(arr[arr < 0].sum()) if (arr < 0).any() else float('inf')
    avg = arr.mean() * 100
    print(f'{label:<30} n={n:>5}  胜率={wr:.1f}%  PF={pf:.2f}  连乘={eq:.4f}  均盈亏={avg:.3f}%  合计={total*100:.1f}%')
    return {'n': n, 'wr': wr, 'pf': pf, 'eq': eq, 'total': total*100}

def main():
    print('加载数据...')
    f = load_cached()
    tl = f['timeline']
    print(f'  bars={tl.shape[0]}  syms={CL_shape(f)}')
    print(f'  时间: {datetime.datetime.fromtimestamp(tl[0]/1000)} ~ {datetime.datetime.fromtimestamp(tl[-1]/1000)}')

    # 只跑最近 1 年
    cutoff = tl[-1] - 365*24*3600*1000
    mask = np.asarray(tl) >= cutoff
    idx = np.where(mask)[0]
    i0, i1 = idx[0], idx[-1] + 1
    print(f'  回测区间: {datetime.datetime.fromtimestamp(tl[i0]/1000)} ~ {datetime.datetime.fromtimestamp(tl[i1-1]/1000)}  ({i1-i0} bars)')

    # 切片 (mmap 切片不复制, 转 ndarray 时才加载)
    tl_s = np.asarray(tl[i0:i1])
    CL_s = np.asarray(f['CL'][i0:i1])
    ATR_s = np.asarray(f['ATR'][i0:i1])
    PV_s = np.asarray(f['PV'][i0:i1])
    OK_s = np.asarray(f['OK'][i0:i1])

    print(f'  内存占用: CL={CL_s.nbytes/1e6:.0f}MB ATR={ATR_s.nbytes/1e6:.0f}MB PV={PV_s.nbytes/1e6:.0f}MB')

    configs = [
        ('基线(无过滤)', None),
        ('12h>3%禁空', 3.0),
        ('12h>5%禁空', 5.0),
        ('12h>8%禁空', 8.0),
        ('12h>10%禁空', 10.0),
        ('12h>15%禁空', 15.0),
    ]

    print(f'\n{"="*75}')
    print(f'做空回测: 12h涨幅过滤 (thr=0.30 SL=min(8*ATR%,8%) TP=12*ATR% HOLD=240min fee=21.32bp)')
    print(f'{"="*75}')

    results = []
    for tag, thresh in configs:
        pnls = run_backtest(tl_s, CL_s, ATR_s, PV_s, OK_s,
                            block_12h_pct=thresh, tag=tag)
        r = stats(pnls, tag)
        if r:
            r['tag'] = tag
            results.append(r)

    print(f'\n{"="*75}')
    print('汇总')
    print(f'{"="*75}')
    print(f'{"方案":<20} {"笔数":>6} {"胜率":>6} {"PF":>6} {"连乘":>8} {"合计%":>10}')
    print('-' * 65)
    for r in results:
        print(f'{r["tag"]:<20} {r["n"]:>6} {r["wr"]:>5.1f}% {r["pf"]:>6.2f} {r["eq"]:>8.4f} {r["total"]:>10.1f}')

def CL_shape(f):
    return f['CL'].shape

if __name__ == '__main__':
    main()
