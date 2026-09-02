#!/usr/bin/env python3
# 严格对齐 Go ExtractMLFeatures (signal/ml_feature.go) 的38维特征
# 取 [:35] 作为模型输入, 与 Go 实盘 featSlice[:35] 完全一致
import numpy as np

def ema_series(c, p):
    n = len(c)
    out = np.zeros(n)
    if n < p:
        return out
    k = 2.0 / (p + 1)
    s = sum(c[:p])
    ema = s / p
    out[p - 1] = ema
    for i in range(p, n):
        ema = c[i] * k + ema * (1 - k)
        out[i] = ema
    return out

def rsi_series(closes, period):
    n = len(closes)
    out = np.full(n, 50.0)
    if n < period + 1:
        return out
    gains = np.zeros(n - 1)
    losses = np.zeros(n - 1)
    for i in range(1, n):
        d = closes[i] - closes[i - 1]
        if d > 0:
            gains[i - 1] = d
        else:
            losses[i - 1] = -d
    avg_gain = sum(gains[:period]) / period
    avg_loss = sum(losses[:period]) / period
    for i in range(period, n):
        if i > period:  # Go: if i > period 才递推 (从 period+1 开始)
            avg_gain = (avg_gain * (period - 1) + gains[i - 1]) / period
            avg_loss = (avg_loss * (period - 1) + losses[i - 1]) / period
        if avg_loss > 0:
            out[i] = 100.0 - 100.0 / (1.0 + avg_gain / avg_loss)
        else:
            out[i] = 100.0
    return out

def std_dev(vals):
    if len(vals) == 0:
        return 0.0
    m = np.mean(vals)
    return float(np.sqrt(np.mean((vals - m) ** 2)))

def extract_ml_features_aligned(ts, o, h, l, c, v, funding_rate=0.0, obi=0.0):
    """对齐 Go ExtractMLFeatures. 返回 (n,38) 整段矩阵, 调用方取 [valid, :35].
    ts: int ms; o,h,l,c,v: float arrays (已收盘bar)."""
    n = len(c)
    if n < 80:
        return None
    c = np.array(c, float); o = np.array(o, float)
    h = np.array(h, float); l = np.array(l, float)
    v = np.array(v, float)

    ema20 = ema_series(c, 20)
    ema50 = ema_series(c, 50)
    ema80 = ema_series(c, 80)
    rsi = rsi_series(c, 14)

    # ATR%
    atr_pct = np.zeros(n)
    if n > 15:
        tr = np.zeros(n)
        tr[1:] = np.maximum.reduce([h[1:]-l[1:], np.abs(h[1:]-c[:-1]), np.abs(l[1:]-c[:-1])])
        atr = np.sum(tr[1:15]) / 14.0
        atr_pct[14] = atr / c[14] * 100 if c[14] > 0 else 0
        for i in range(15, n):
            atr = (atr * 13 + tr[i]) / 14
            atr_pct[i] = atr / c[i] * 100 if c[i] > 0 else 0

    ema12 = ema_series(c, 12)
    ema26 = ema_series(c, 26)
    macd_dif = ema12 - ema26
    macd_dea = ema_series(macd_dif, 9)

    # BB (20,2.0) 向量化滑动窗口
    w = 20
    pad = np.concatenate([[c[0]]*(w-1), c])
    from numpy.lib.stride_tricks import sliding_window_view
    rolls = sliding_window_view(pad, w)  # (n, w)
    basis = rolls.mean(axis=1)
    std = rolls.std(axis=1)
    upper = basis + 2.0*std
    lower = basis - 2.0*std
    bb_width = np.where(basis > 0, (upper-lower)/basis*100, 0.0)
    bb_pos = np.where(upper-lower > 0, (c-lower)/(upper-lower)*100-50, 0.0)

    f = np.zeros((n, 38))
    with np.errstate(divide='ignore', invalid='ignore'):
        f[:,0] = np.where(ema20>0, (c-ema20)/ema20*100, 0)
        f[:,1] = np.where(ema50>0, (c-ema50)/ema50*100, 0)
        f[:,2] = np.where(ema80>0, (c-ema80)/ema80*100, 0)
        f[:,3] = np.where(ema50>0, (ema20-ema50)/ema50*100, 0)
        f[:,4] = np.where(ema80>0, (ema50-ema80)/ema80*100, 0)
    f[:,5] = rsi
    f[:,6] = atr_pct
    # [2026-09-03 v7修复] MACD 绝对价格差→百分比(对齐Go ml_feature.go): 跨币可比, 消除价格水平代理
    f[:,7] = np.where(c>0, macd_dif/c*100, 0)
    f[:,8] = np.where(c>0, macd_dea/c*100, 0)
    f[:,9] = np.where(c>0, 2*(macd_dif-macd_dea)/c*100, 0)
    f[:,10] = bb_width
    f[:,11] = bb_pos
    for pi, p in enumerate([1,3,6,12,24,48]):
        f[p:, 12+pi] = np.where(c[p:]>0, (c[p:]-c[:-p])/c[:-p]*100, 0)
    f[:,18] = np.where(c>0, (h-l)/c*100, 0)
    f[:,19] = np.where(h>l, (c-o)/(h-l)*100, 0)
    for pi, p in enumerate([5,10,20]):
        f[p:, 20+pi] = np.where(c[p:]>0, (c[p:]-c[:-p])/c[:-p]*100, 0)
    # 波动率维度 23/24/25 (10/20/40根收益std)
    for pi, vp in enumerate([10,20,40]):
        if n >= vp+1:
            rets_all = (c[1:]-c[:-1])/c[:-1]*100
            rets_all = np.where(np.isfinite(rets_all), rets_all, 0)
            if n >= vp:
                sw = sliding_window_view(rets_all, vp-1)  # (n-vp+1, vp-1)
                sd = sw.std(axis=1)
                f[vp:n, 23+pi] = sd[:n-vp]
    hour = (ts/1000/3600) % 24
    f[:,26] = np.sin(2*np.pi*hour/24)
    f[:,27] = np.cos(2*np.pi*hour/24)
    if n >= 20:
        # 修复未来泄漏: 改为截至i的trailing窗口(对齐Go ml_feature.go:180-189, 仅后者推理只用末行故等价)
        vol_mean20 = np.zeros(n)
        csum = np.cumsum(v)
        vol_mean20[19:] = (csum[19:] - np.concatenate([[0.0], csum[:-20]])) / 20.0
        for j in range(19):
            vol_mean20[j] = csum[j] / (j + 1)
        f[:,28] = np.where(vol_mean20>0, (v/vol_mean20-1)*100, 0)
    f[:,29] = np.zeros(n)
    # 价格加速度: (c[i]-c[i-1]) - (c[i-1]-c[i-2]) [2026-09-03 v7修复] 绝对→百分比
    d1 = c[1:]-c[:-1]
    accel = d1[1:] - d1[:-1]
    f[2:,29] = np.where(c[2:]>0, accel/c[2:]*100, 0)
    f[:,30] = np.zeros(n)
    if n > 5:
        f[5:,30] = rsi[5:] - rsi[:-5]
    # 波动比 31 (短std/长std) - 修复：当前ATR / 24h均值ATR (全序列计算)
    if n >= 288:
        cumsum = np.cumsum(atr_pct)
        window_sum = np.zeros(n)
        window_sum[:288] = cumsum[:288]
        window_sum[288:] = cumsum[288:] - cumsum[:-288]
        counts = np.minimum(np.arange(1, n + 1), 288)
        atr_24h_mean = window_sum / counts
        f[:, 31] = np.where(atr_24h_mean > 0.01, atr_pct / atr_24h_mean, 1.0)
    else:
        f[:, 31] = 1.0
    # 影线比 32/33
    upper_w = np.where(h>np.maximum(c,o), h-np.maximum(c,o), 0)
    f[:,32] = np.where(h>l, upper_w/(h-l)*100, 0)
    lower_w = np.where(np.minimum(c,o)>l, np.minimum(c,o)-l, 0)
    f[:,33] = np.where(h>l, lower_w/(h-l)*100, 0)
    if n >= 40:
        # 修复未来泄漏: 改为截至i的trailing窗口(对齐Go ml_feature.go:233-241)
        vol40 = np.zeros(n)
        csum = np.cumsum(v)
        vol40[39:] = (csum[39:] - np.concatenate([[0.0], csum[:-40]])) / 40.0
        for j in range(39):
            vol40[j] = csum[j] / (j + 1)
        f[:,34] = np.where(vol40>0, (v/vol40-1)*100, 0)
    f[:,35] = funding_rate*100
    f[:,36] = 0
    f[:,37] = obi
    return f  # (n,38), 调用方取 [:35]


def extract_ml_features_matrix(c):
    """返回整段 (n,38) 矩阵. c: dict with ts/o/h/l/c/v."""
    n = len(c['ts'])
    ts = np.array(c['ts'], int); o = np.array(c['o'], float)
    h = np.array(c['h'], float); l = np.array(c['l'], float)
    cc = np.array(c['c'], float); v = np.array(c.get('v', [0.0]*n), float)
    return extract_ml_features_aligned(ts, o, h, l, cc, v)
