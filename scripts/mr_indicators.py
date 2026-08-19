"""均值回归回测共用指标 —— 逐点对齐 Go 引擎实现，避免各脚本各抄一份抄出分歧。

对照关系（改 Go 侧参数后这里必须同步，verify 脚本会断言）：
  ema      ↔ signal.go calcEMA        种子 = 前 period 根均值
  rsi      ↔ signal.go calcRSI        Wilder 平滑；avgLoss≈0 时 avgGain≈0→50 否则→100
  agg      5m 聚合成 1H(12) / 4H(48)  丢弃不足一窗的尾巴
  adx      ↔ regime.go calcRegimeADX  DX 的 period 周期 EMA
  regime   ↔ regime.go Update         ADX>25 看 pdi/mdi；>20 看 EMA20-50 偏离；否则 range
"""
import numpy as np

RANGE, BULL, BEAR = 0, 1, 2  # regime 编码（int8 存储，比字符串快且省内存）


def ema(a, period):
    """逐点 EMA 序列，前 period-1 根为 NaN。"""
    n = len(a)
    out = np.full(n, np.nan)
    if n < period:
        return out
    k = 2.0 / (period + 1)
    e = a[:period].mean()
    out[period - 1] = e
    for i in range(period, n):
        e = a[i] * k + e * (1 - k)
        out[i] = e
    return out


def rsi(c, period=14):
    """逐点 Wilder RSI，前 period 根为 NaN。"""
    n = len(c)
    out = np.full(n, np.nan)
    if n < period + 1:
        return out
    d = np.diff(c)
    gain = np.where(d > 0, d, 0.0)
    loss = np.where(d < 0, -d, 0.0)
    ag, al = gain[:period].mean(), loss[:period].mean()
    for i in range(period, len(d) + 1):
        if i > period:
            ag = (ag * (period - 1) + gain[i - 1]) / period
            al = (al * (period - 1) + loss[i - 1]) / period
        out[i] = (50.0 if ag < 1e-10 else 100.0) if al < 1e-10 else 100 - 100 / (1 + ag / al)
    return out


def agg(o, h, l, c, factor):
    """5m → 更大周期。不足一个窗口的尾巴丢弃（不能用半根冒充整根）。"""
    n = (len(c) // factor) * factor
    return (o[:n].reshape(-1, factor)[:, 0],
            h[:n].reshape(-1, factor).max(axis=1),
            l[:n].reshape(-1, factor).min(axis=1),
            c[:n].reshape(-1, factor)[:, -1])


def adx_series(h, l, c, period=14):
    """逐根的 (adx, pdi, mdi) 序列，单次前向递推 O(n)。

    Wilder 平滑是纯递推的，每步只依赖上一步状态，一次遍历就能拿到每根的值。
    旧实现对每根 bar 重算完整 ADX（adx(h[:i+1])）是 O(n²)：实测 n=250 要 1.4s、
    n=1000 要 8.9s，1999 根 × 410 币 直接跑不完。

    前 period 个 DX 尚未攒够时 ADX 记 0（regime 判据里 0 落入 range，语义不变）。
    """
    n = len(c)
    adx = np.zeros(n)
    pdi_s, mdi_s = np.zeros(n), np.zeros(n)
    if n < period * 2 + 2:
        return adx, pdi_s, mdi_s

    up, dn = h[1:] - h[:-1], l[:-1] - l[1:]
    pdm = np.where((up > dn) & (up > 0), up, 0.0)
    mdm = np.where((dn > up) & (dn > 0), dn, 0.0)
    tr = np.maximum.reduce([h[1:] - l[1:], np.abs(h[1:] - c[:-1]), np.abs(l[1:] - c[:-1])])

    atr, apd, amd = tr[:period].mean(), pdm[:period].mean(), mdm[:period].mean()
    dx_seed, val = [], 0.0
    pdi = mdi = 0.0
    for i in range(period, len(tr)):
        atr = (atr * (period - 1) + tr[i]) / period
        apd = (apd * (period - 1) + pdm[i]) / period
        amd = (amd * (period - 1) + mdm[i]) / period
        if atr > 0:
            pdi, mdi = 100 * apd / atr, 100 * amd / atr
            if pdi + mdi > 0:
                dx = 100 * abs(pdi - mdi) / (pdi + mdi)
                if len(dx_seed) < period:       # 种子期：攒满 period 个才取均值
                    dx_seed.append(dx)
                    val = sum(dx_seed) / period if len(dx_seed) == period else 0.0
                else:
                    val = (val * (period - 1) + dx) / period
        adx[i + 1], pdi_s[i + 1], mdi_s[i + 1] = val, pdi, mdi   # tr[i] 对应原序列第 i+1 根
    return adx, pdi_s, mdi_s


def regime_4h(H4, L4, C4):
    """逐根 4H 的 regime（int8 数组）。前 60 根数据不足按 range。

    ADX>25 看 ±DI 定方向；20<ADX≤25 属弱趋势，改看 EMA20 相对 EMA50 的偏离；
    其余为震荡。判据与 engine/regime.go 的 Update() 一致。
    """
    n = len(C4)
    out = np.zeros(n, dtype=np.int8)
    if n <= 60:
        return out
    adx, pdi, mdi = adx_series(H4, L4, C4, 14)
    e20, e50 = ema(C4, 20), ema(C4, 50)
    # 只用符号，不用幅度；e50 无效（NaN/≤0）处留 0 → 判为 BEAR，与旧实现一致
    trend = np.divide(e20 - e50, e50, out=np.zeros(n), where=e50 > 0)

    live = np.arange(n) >= 60
    strong = live & (adx > 25)
    weak = live & (adx > 20) & ~strong
    out[strong] = np.where(pdi[strong] > mdi[strong], BULL, BEAR)
    out[weak] = np.where(trend[weak] > 0, BULL, BEAR)
    return out


def atr_pct(h, l, c, period=14):
    """ATR 占价格的百分比。Wilder 平滑，前 period 根为 NaN。

    用百分比而非绝对值：跨币可比（BTC 的 $50 波动和某山寨的 $0.001 同量级）。
    """
    n = len(c)
    out = np.full(n, np.nan)
    if n < period + 2:
        return out
    tr = np.maximum.reduce([h[1:] - l[1:], np.abs(h[1:] - c[:-1]), np.abs(l[1:] - c[:-1])])
    a = tr[:period].mean()
    out[period] = a
    for i in range(period, len(tr)):
        a = (a * (period - 1) + tr[i]) / period
        out[i + 1] = a
    return out / c * 100


def broadcast(series, n_5m, factor, causal=True):
    """把大周期序列映射回每根 5m。

    causal=True（默认）：bar i 只看得到**已收盘**的上一根大周期 bar。
    这是回测唯一安全的选择 —— 朴素的 i//factor 映射会让 bar i 读到
    自己所在那根大周期 bar 的收盘价，而那个收盘价来自 bar i 之后的数据。
    实测这个前瞻能把「1H 趋势闸门」的 t 值从 ~2 虚拉到 14。

    causal=False：朴素映射，仅用于复现引擎实时行为（引擎拿到的是
    正在形成中的 bar，其 close=当前价，不含未来）。回测不要用。
    """
    idx = np.arange(n_5m) // factor
    if causal:
        idx = idx - 1
    return series[np.clip(idx, 0, len(series) - 1)]
