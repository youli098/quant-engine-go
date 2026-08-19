# -*- coding: utf-8 -*-
"""单进程全维度扫描: import bt_multitf模块复用CACHE_DATA, 10秒出结果
不创建hermes-verify前缀(用户铁律优先)
"""
import os, sys, time, importlib.util
from concurrent.futures import ThreadPoolExecutor

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

# 动态加载bt_multitf为模块(避免__main__问题)
spec = importlib.util.spec_from_file_location("bt_multitf", os.path.join(HERE, "bt_multitf.py"))
bt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bt)

# 模块级常量
CACHE_DATA = bt.CACHE_DATA
DEV_FLOOR = bt.DEV_FLOOR; DEV_CAP = bt.DEV_CAP
ATR_FLOOR_SHORT = bt.ATR_FLOOR_SHORT
TP_FLOOR = bt.TP_FLOOR; TP_CAP = bt.TP_CAP

def build_coin_data(sig_bar, dir_bar, exit_bar, hold_min):
    """复制bt_multitf.main里的coin_data构造, 参数化"""
    bt.SIG = sig_bar; bt.DIR = dir_bar; bt.EXIT = exit_bar; bt.HOLD = hold_min
    coins = CACHE_DATA
    if bt.BAR == '1m':
        _d5 = {}
        for sym, d in coins.items():
            c, h, l = d['c'], d['h'], d['l']
            n = len(c); nf = n // 12
            if nf < 60: continue
            oc, oh, ol = [], [], []
            for i in range(nf):
                s0, e0 = i*12, (i+1)*12
                oc.append(c[e0-1]); oh.append(max(h[s0:e0])); ol.append(min(l[s0:e0]))
            _d5[sym] = {'c': oc, 'h': oh, 'l': ol}
        coins = _d5
    coin_data = {}
    for sym, d in coins.items():
        c5 = d['c']; h5 = d['h']; l5 = d['l']; n = len(c5)
        if n < 200: continue
        f_sig = sig_bar // 5
        if sig_bar == 5:
            c_sig, h_sig, l_sig = c5, h5, l5
        else:
            rs = bt.resample(d, sig_bar)
            if not rs: continue
            c_sig, h_sig, l_sig = rs['c'], rs['h'], rs['l']
        e20 = bt.ema_series(c_sig, 20); rsi = bt.rsi_series(c_sig, 14); atr = bt.atr_pct_series(h_sig, l_sig, c_sig, 14)
        if dir_bar == 240:
            regime = bt.get_regime(bt.resample(d, 240), n)
        else:
            rd = bt.resample(d, dir_bar)
            if not rd: continue
            e20d = bt.ema_series(rd['c'], 20); e50d = bt.ema_series(rd['c'], 50)
            adxd = bt.adx_di_series(rd['h'], rd['l'], rd['c'], 14)
            regime = ['RANGE']*n; fd = dir_bar//5
            for i in range(n):
                bi = i//fd
                if bi >= len(rd['c']) or bi < 50: continue
                if e20d[bi] > e50d[bi] and adxd[bi] > 25: regime[i]='BULL'
                elif e20d[bi] < e50d[bi] and adxd[bi] > 25: regime[i]='BEAR'
        d_dir = bt.resample(d, dir_bar) if dir_bar != 240 else bt.resample(d, 240)
        closes_dir = d_dir['c'] if d_dir else None
        f_dir = dir_bar // 5
        hold_bars = max(1, hold_min // exit_bar)
        coin_data[sym] = (c5, h5, l5, e20, rsi, atr, regime, n, closes_dir, f_dir, f_sig, hold_bars)
    return coin_data

def sim_long(coin_data, rsi_max, dev_mult):
    rets = []
    long_regime = os.environ.get('LONG_REGIME', 'off')
    for sym, (c5,h5,l5,e20,rsi,atr,regime,n,closes_dir,f_dir,f_sig,hold_bars) in coin_data.items():
        n_sig = len(e20)
        for bi in range(60, n_sig):
            i = bi * f_sig
            if i + hold_bars*f_sig >= n: break
            a = atr[bi]
            if a <= 0 or a < bt.ATR_FLOOR_LONG: continue
            dev = (c5[i]-e20[bi])/e20[bi]*100 if e20[bi] > 0 else 0
            dev_thresh = min(max(dev_mult*a, DEV_FLOOR), DEV_CAP)
            if dev >= -dev_thresh: continue
            if rsi[bi] >= rsi_max: continue
            if long_regime == 'bull' and regime[i] != 'BULL': continue
            if long_regime == 'bear' and regime[i] != 'BEAR': continue
            if long_regime == 'range' and regime[i] != 'RANGE': continue
            recentDown = False
            if closes_dir and len(closes_dir) >= 5:
                bd = bi*f_sig//f_dir
                if bd >= 5: recentDown = c5[i] < closes_dir[bd-5]
            if not recentDown: continue
            # 出场模拟
            sl_p = min(max(12.0*a, bt.SL_FLOOR), bt.SL_CAP)
            tp_p = min(max(8.0*a, bt.TP_FLOOR), bt.TP_CAP)
            pnl = bt.simulate('buy', c5[i], c5[i]*(1-sl_p/100), c5[i]*(1+tp_p/100), c5, l5, h5, i, n, hold_bars*f_sig, 0.04)
            if pnl is not None: rets.append(pnl)
    return rets

def sim_short(coin_data, rsi_min, mode, short_regime):
    rets = []
    for sym, (c5,h5,l5,e20,rsi,atr,regime,n,closes_dir,f_dir,f_sig,hold_bars) in coin_data.items():
        n_sig = len(e20)
        for bi in range(60, n_sig):
            i = bi * f_sig
            if i + hold_bars*f_sig >= n: break
            a = atr[bi]
            if a <= 0 or a < ATR_FLOOR_SHORT: continue
            dev = (c5[i]-e20[bi])/e20[bi]*100 if e20[bi] > 0 else 0
            dev_thresh = min(max(bt.DEV_ATR_MULT*a, DEV_FLOOR), DEV_CAP)
            if mode == 'mr':
                if dev <= dev_thresh: continue
                if rsi[bi] <= rsi_min: continue
                if short_regime == 'bull' and regime[i] != 'BULL': continue
                if short_regime == 'bear' and regime[i] != 'BEAR': continue
                if short_regime == 'range' and regime[i] != 'RANGE': continue
                if short_regime == 'nonbull' and regime[i] == 'BULL': continue
                recentUp = False
                if closes_dir and len(closes_dir) >= 5:
                    bd = bi*f_sig//f_dir
                    if bd >= 5: recentUp = c5[i] > closes_dir[bd-5]
                if not recentUp: continue
            elif mode == 'surge':
                if dev <= dev_thresh: continue
                if rsi[bi] <= rsi_min: continue
                if short_regime == 'bull' and regime[i] != 'BULL': continue
                if short_regime == 'bear' and regime[i] != 'BEAR': continue
                if short_regime == 'range' and regime[i] != 'RANGE': continue
                if short_regime == 'nonbull' and regime[i] == 'BULL': continue
                recentUp = False
                if closes_dir and len(closes_dir) >= 5:
                    bd = bi*f_sig//f_dir
                    if bd >= 5: recentUp = c5[i] > closes_dir[bd-5]
                if not recentUp: continue
                # surge: 近15m涨>3%
                if len(c5) >= i - f_sig*3 and i - f_sig*3 >= 0:
                    prev = c5[i - f_sig*3]
                    if prev > 0 and (c5[i]-prev)/prev*100 <= 3.0: continue
            sl_p = min(max(10.0*a, bt.SL_FLOOR), bt.SL_CAP)
            tp_p = min(max(8.0*a, bt.TP_FLOOR), bt.TP_CAP)
            pnl = bt.simulate('sell', c5[i], c5[i]*(1+sl_p/100), c5[i]*(1-tp_p/100), c5, l5, h5, i, n, hold_bars*f_sig, 0.04)
            if pnl is not None: rets.append(pnl)
    return rets

def stats(rets):
    if not rets: return (0,0,0,0)
    wins = sum(1 for r in rets if r > 0)
    wr = wins/len(rets)
    gross = sum(rets)
    pf = (sum(r for r in rets if r>0)+1e-9) / (abs(sum(r for r in rets if r<0))+1e-9)
    return (len(rets), wr*100, gross/len(rets)*100, pf)

_cd_cache = {}
def run_combo(args):
    sig, dirb, exitb, hold, long_rsi, dev, short_mode, short_reg, short_rsi = args
    key = (sig, dirb, exitb, hold)
    cd = _cd_cache.get(key)
    if cd is None:
        cd = build_coin_data(sig, dirb, exitb, hold)
        _cd_cache[key] = cd
    bt.DEV_ATR_MULT = dev
    lr = sim_long(cd, long_rsi, dev)
    sr = sim_short(cd, short_rsi, short_mode, short_reg)
    ls = stats(lr); ss = stats(sr)
    tot = lr+sr; ts = stats(tot)
    return (args, ls, ss, ts)

def main():
    t0 = time.time()
    combos = []
    # 维度1: 做多门槛
    for long_rsi in [10,15,20,25]:
        for dev in [2,3,4,5]:
            combos.append((5,15,5,60,long_rsi,dev,'surge','range',65))
    # 维度2: 做空门槛
    for mode in ['mr','vol','surge','peak','tight']:
        for reg in ['bull','range','off']:
            for rsi in [60,65,70]:
                combos.append((5,15,5,60,15,3,mode,reg,rsi))
    print(f"扫描 {len(combos)} 组合, 单进程...")
    # 单进程顺序跑(无GIL瓶颈, 缓存复用)
    results = []
    for c in combos:
        results.append(run_combo(c))
    # 输出最优top10
    results.sort(key=lambda x: x[3][3], reverse=True)
    print(f"\n{'组合':<50} {'多PF':>6} {'空PF':>6} {'合计PF':>7}")
    for (args,ls,ss,ts) in results[:15]:
        tag = f"多RSI<{args[4]} DEV{args[5]} | 空{args[6]}/{args[7]}/>{args[8]}"
        print(f"{tag:<50} {ls[3]:>6.2f} {ss[3]:>6.2f} {ts[3]:>7.2f}")
    print(f"\n总耗时: {time.time()-t0:.1f}s")

if __name__ == "__main__":
    main()
