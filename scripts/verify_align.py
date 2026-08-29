#!/usr/bin/env python3
# 对齐验证: 1) feat_align(Go移植版) vs feat35(旧训练版) 逐维对比
#           2) feat_align 向量化 vs 逐bar循环 交叉验证(防手写错)
import json, os, numpy as np
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')

def feat35_old(c):
    """旧训练版 feat35 (从 bt_threshold_scan.py 复制, 仅用于对比)"""
    n = len(c['ts'])
    if n < 80: return None
    cl = np.array(c['c'], float); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    def ema(s, p):
        k = 2.0/(p+1); r = np.zeros_like(s, float); r[0] = s[0]
        for i in range(1, len(s)): r[i] = s[i]*k + r[i-1]*(1-k)
        return r
    def rsi(c, p=14):
        n = len(c); r = np.full(n, 50.0)
        if n < p+1: return r
        ag, al = 0.0, 0.0
        for i in range(1, p+1):
            d = c[i]-c[i-1]
            if d > 0: ag += d
            else: al -= d
        ag /= p; al /= p
        if al == 0: r[p] = 100.0
        else: r[p] = 100 - 100/(1+ag/al)
        for i in range(p+1, n):
            d = c[i]-c[i-1]; g, l_ = (d, 0.0) if d > 0 else (0.0, -d)
            ag = (ag*(p-1)+g)/p; al = (al*(p-1)+l_)/p
            r[i] = 100.0 if al == 0 else 100-100/(1+ag/al)
        return r
    def atr_pct(h, l, c, p=14):
        n = len(c)
        if n < p+1: return np.zeros(n)
        tr = np.zeros(n)
        for i in range(1, n): tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
        a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
        for i in range(p+1, n): a[i] = (a[i-1]*(p-1)+tr[i])/p
        return np.where(c > 0, a/c*100, 0)
    e12 = ema(cl, 12); e20 = ema(cl, 20); e26 = ema(cl, 26); e50 = ema(cl, 50); e80 = ema(cl, 80)
    r14 = rsi(cl, 14); ap = atr_pct(h, l, cl, 14); dif = e12-e26; dea = ema(dif, 9); hist = 2*(dif-dea)
    basis = np.convolve(cl, np.ones(20)/20, mode='same')
    std = np.array([np.std(cl[max(0, i-19):i+1]) for i in range(n)]); bm = basis; bs = std
    f = np.zeros((n, 35))
    f[:, 0] = np.where(e20 > 1e-10, (cl-e20)/np.where(e20 > 1e-10, e20, 1)*100, 0)
    f[:, 1] = np.where(e50 > 1e-10, (cl-e50)/np.where(e50 > 1e-10, e50, 1)*100, 0)
    f[:, 2] = np.where(e80 > 1e-10, (cl-e80)/np.where(e80 > 1e-10, e80, 1)*100, 0)
    f[:, 3] = np.where(e50 > 1e-10, (e20-e50)/np.where(e50 > 1e-10, e50, 1)*100, 0)
    f[:, 4] = np.where(e80 > 1e-10, (e50-e80)/np.where(e80 > 1e-10, e80, 1)*100, 0)
    f[:, 5] = r14; f[:, 6] = ap; f[:, 7] = dif; f[:, 8] = dea; f[:, 9] = hist
    f[:, 10] = np.where(bm > 1e-10, (bm-2*bs)/np.where(bm > 1e-10, bm, 1)*100, 0)
    f[:, 11] = np.where(bs > 1e-10, (cl-(bm-2*bs))/(4*np.where(bs > 1e-10, bs, 1))*100-50, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p] > 1e-10, cl[:-p], 1)*100
        f[:, 12+pi] = ret
    f[:, 18] = np.where(cl > 1e-10, (h-l)/np.where(cl > 1e-10, cl, 1)*100, 0)
    f[:, 19] = np.where((h-l) > 1e-10, (cl-o)/np.where((h-l) > 1e-10, (h-l), 1)*100, 0)
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p] > 1e-10, cl[:-p], 1)*100
        f[:, 20+pi] = mom
    logret = np.diff(np.log(cl+1e-10))
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n): vol[i] = np.std(logret[i-p:i])*100 if i-p > 0 else 0
        f[:, 23+pi] = vol
    return np.nan_to_num(f, 0)

# 逐bar循环版 (防手写错的二次实现)
def extract_ml_features_loop(ts, o, h, l, c, v, fr=0.0, obi=0.0):
    n = len(c)
    if n < 80: return None
    c = list(c); o = list(o); h = list(h); l = list(l); v = list(v)
    def ema_s(cl, p):
        out = [0.0]*n; 
        if n < p: return out
        k = 2.0/(p+1); ema = sum(cl[:p])/p; out[p-1] = ema
        for i in range(p, n):
            ema = cl[i]*k + ema*(1-k); out[i] = ema
        return out
    ema20 = ema_s(c, 20); ema50 = ema_s(c, 50); ema80 = ema_s(c, 80)
    def rsi_s(cl, period):
        out = [50.0]*n
        if n < period+1: return out
        gains = [0.0]*(n-1); losses = [0.0]*(n-1)
        for i in range(1, n):
            d = cl[i]-cl[i-1]
            if d > 0: gains[i-1] = d
            else: losses[i-1] = -d
        ag = sum(gains[:period])/period; al = sum(losses[:period])/period
        for i in range(period, n):
            if i > period:
                ag = (ag*(period-1)+gains[i-1])/period
                al = (al*(period-1)+losses[i-1])/period
            out[i] = 100.0 if al <= 0 else 100.0 - 100.0/(1.0+ag/al)
        return out
    rsi = rsi_s(c, 14)
    atr_pct = [0.0]*n
    if n > 15:
        tr = [0.0]*n
        for i in range(1, n): tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
        atr = sum(tr[1:15])/14.0
        atr_pct[14] = atr/c[14]*100 if c[14] > 0 else 0
        for i in range(15, n):
            atr = (atr*13+tr[i])/14
            atr_pct[i] = atr/c[i]*100 if c[i] > 0 else 0
    ema12 = ema_s(c, 12); ema26 = ema_s(c, 26)
    dif = [ema12[i]-ema26[i] for i in range(n)]
    dea = ema_s(dif, 9)
    bw = [0.0]*n; bp = [0.0]*n
    for i in range(n):
        start = 0 if i < 19 else i-19; cnt = i-start+1
        window = c[start:i+1]; basis = sum(window)/cnt
        var = sum((x-basis)**2 for x in window)/cnt; std = var**0.5
        up = basis+2*std; lo = basis-2*std
        if basis > 0: bw[i] = (up-lo)/basis*100
        if up-lo > 0: bp[i] = (c[i]-lo)/(up-lo)*100-50
    i = n-1; f = [0.0]*38
    if ema20[i] > 0: f[0] = (c[i]-ema20[i])/ema20[i]*100
    if ema50[i] > 0: f[1] = (c[i]-ema50[i])/ema50[i]*100
    if ema80[i] > 0: f[2] = (c[i]-ema80[i])/ema80[i]*100
    if ema50[i] > 0: f[3] = (ema20[i]-ema50[i])/ema50[i]*100
    if ema80[i] > 0: f[4] = (ema50[i]-ema80[i])/ema80[i]*100
    f[5] = rsi[i]; f[6] = atr_pct[i]; f[7] = dif[i]; f[8] = dea[i]; f[9] = 2*(dif[i]-dea[i])
    f[10] = bw[i]; f[11] = bp[i]
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        if i >= p and c[i-p] > 0: f[12+pi] = (c[i]-c[i-p])/c[i-p]*100
    if c[i] > 0: f[18] = (h[i]-l[i])/c[i]*100
    if h[i] > l[i]: f[19] = (c[i]-o[i])/(h[i]-l[i])*100
    for pi, p in enumerate([5, 10, 20]):
        if i >= p and c[i-p] > 0: f[20+pi] = (c[i]-c[i-p])/c[i-p]*100
    for pi, vp in enumerate([10, 20, 40]):
        if i >= vp:
            start = i-vp; rets = [(c[start+k+1]-c[start+k])/c[start+k] for k in range(vp-1) if c[start+k] > 0]
            f[23+pi] = (sum((x-sum(rets)/len(rets))**2 for x in rets)/len(rets))**0.5*100 if rets else 0
    hour = (ts[i]/1000/3600) % 24
    f[26] = np.sin(2*np.pi*hour/24); f[27] = np.cos(2*np.pi*hour/24)
    if n >= 20:
        vm = sum(v[n-20:n])/20.0
        if vm > 0: f[28] = (v[i]/vm-1)*100
    if n >= 3 and i >= 2: f[29] = ((c[i]-c[i-1])-(c[i-1]-c[i-2]))*100
    if i >= 5: f[30] = rsi[i]-rsi[i-5]
    if n >= 40:
        ss = [(c[n-10+k+1]-c[n-10+k])/c[n-10+k] for k in range(9) if c[n-10+k] > 0]
        ls = [(c[n-40+k+1]-c[n-40+k])/c[n-40+k] for k in range(39) if c[n-40+k] > 0]
        sS = (sum((x-sum(ss)/len(ss))**2 for x in ss)/len(ss))**0.5/np.sqrt(252)*100*np.sqrt(252)
        lS = (sum((x-sum(ls)/len(ls))**2 for x in ls)/len(ls))**0.5
        f[31] = sS/lS if lS > 0 else 1.0
    uw = h[i]-max(c[i], o[i]) if h[i] > max(c[i], o[i]) else 0
    if h[i] > l[i]: f[32] = uw/(h[i]-l[i])*100
    lw = min(c[i], o[i])-l[i] if min(c[i], o[i]) > l[i] else 0
    if h[i] > l[i]: f[33] = lw/(h[i]-l[i])*100
    if n >= 40:
        v40 = sum(v[n-40:n])/40.0
        if v40 > 0: f[34] = (v[i]/v40-1)*100
    f[35] = fr*100
    return np.array(f)

def main():
    if not os.path.exists(CACHE):
        print("CACHE 不存在 (数据未拉完)")
        return
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    syms = [s for s in candles if 'v' in candles[s] and len(candles[s]['ts']) >= 100]
    if not syms:
        print("CACHE 无 vol 字段, 数据未就绪")
        return
    print(f"数据就绪: {len(syms)}币含vol")
    # 取若干币验证
    test_syms = syms[:5] + [syms[-3:][0]] if len(syms) >= 8 else syms[:min(5,len(syms))]
    max_err_vec_vs_loop = 0.0
    dim_mismatch_count = {d_: 0 for d_ in range(35)}
    compared = 0
    for sym in test_syms:
        c = candles[sym]
        ts = np.array(c['ts'], int); o = np.array(c['o'], float)
        h = np.array(c['h'], float); l = np.array(c['l'], float)
        cc = np.array(c['c'], float); v = np.array(c['v'], float)
        f_vec = extract_ml_features_aligned(ts, o, h, l, cc, v)
        f_loop = extract_ml_features_loop(ts.tolist(), o.tolist(), h.tolist(), l.tolist(), cc.tolist(), v.tolist())
        if f_vec is None or f_loop is None:
            continue
        # 向量化 vs 逐bar循环 (0-34)
        for d_ in range(35):
            err = abs(f_vec[d_] - f_loop[d_])
            max_err_vec_vs_loop = max(max_err_vec_vs_loop, err)
            if err > 1e-6: dim_mismatch_count[d_] += 1
        compared += 1
    print(f"=== 交叉验证 (向量化 vs 逐bar循环), 对比{compared}币 ===")
    print(f"0-34维最大误差 = {max_err_vec_vs_loop:.2e} (应<1e-6)")
    bad = [d_ for d_ in range(35) if dim_mismatch_count[d_] > 0]
    print(f"有误差的维度 = {bad if bad else '无 (移植正确)'}")

    # 对齐版 vs 旧feat35 (验证0-25一致, 26-34不同)
    sym = test_syms[0]
    c = candles[sym]
    n = len(c['ts'])
    f_align = extract_ml_features_aligned(np.array(c['ts'], int), np.array(c['o'], float),
                                          np.array(c['h'], float), np.array(c['l'], float),
                                          np.array(c['c'], float), np.array(c['v'], float))
    f_old = feat35_old(c)
    if f_align is not None and f_old is not None:
        print(f"\n=== 对齐版 vs 旧feat35 (取最后一根 {n-1}) ===")
        for d_ in range(35):
            a = f_align[d_]; b = f_old[n-1, d_]
            mark = '✅' if abs(a-b) < 1e-6 else '❌'
            if d_ in (0,5,6,12,18,23,25,26,30,33,34):
                print(f"  [{d_:2d}] 对齐={a:10.4f} 旧={b:10.4f} {mark}")

if __name__ == '__main__':
    main()
