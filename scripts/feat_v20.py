#!/usr/bin/env python3
"""feat_v20.py — 20维特征工程，5组独立信号，去冗余+加市场上下文"""
import numpy as np

def calc_adx(h, l, c, period=14):
    """真实ADX计算（非EMA派生）"""
    n = len(c)
    if n < period * 2 + 2:
        return np.zeros(n)
    tr = np.zeros(n)
    plus_dm = np.zeros(n)
    minus_dm = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
        up = h[i] - h[i-1]
        down = l[i-1] - l[i]
        plus_dm[i] = up if up > down and up > 0 else 0
        minus_dm[i] = down if down > up and down > 0 else 0
    atr = np.convolve(tr, np.ones(period)/period, mode='same')
    plus_di = np.where(atr > 0, np.convolve(plus_dm, np.ones(period)/period, 'same')/atr*100, 0)
    minus_di = np.where(atr > 0, np.convolve(minus_dm, np.ones(period)/period, 'same')/atr*100, 0)
    di_sum = plus_di + minus_di
    dx = np.where(di_sum > 0, abs(plus_di - minus_di)/di_sum*100, 0)
    adx = np.convolve(dx, np.ones(period)/period, mode='same')
    return adx

def extract_feat_v20(bars, btc_bars=None):
    """
    提取20维特征向量。
    
    bars: dict with keys ts/o/h/l/c/v (该币)
    btc_bars: dict with keys ts/o/h/l/c/v (BTC-USDT-SWAP), 可选
    
    返回: (n, 20) numpy array 或 None
    
    特征设计:
      [0]  ADX(14) — 真实趋势强度
      [1]  EMA20-50 cross — 简单趋势方向
      [2]  Price vs EMA80 — 长期位置
      [3]  ATR%(14) — 波动率
      [4]  RSI(14) — 超买超卖
      [5]  MACD hist — 动量
      [6]  1bar return — 短动量
      [7]  3bar return — 中动量
      [8]  5bar return — 长动量
      [9]  BTC 24h return — 市场方向
      [10] BTC.D change — BTC dominance变化
      [11] Market breadth — 市场广度（当日涨幅币占比，需外部传入）
      [12] Relative strength — 该币收益 - BTC收益
      [13] Rank — 该币在全部币中收益百分位
      [14] Hour sin — 时间编码
      [15] Hour cos — 时间编码
      [16] Session code — 0=亚洲, 1=欧洲, 2=美股
      [17] Close vs High(20) — 距20日高距离
      [18] Close vs Low(20) — 距20日低距离
      [19] Volume ratio — 成交量相对20日均量
    """
    if not bars or 'ts' not in bars or len(bars['ts']) < 100:
        return None
    
    n = len(bars['ts'])
    o = np.array(bars.get('o', [0]*n), float)
    h = np.array(bars.get('h', [0]*n), float)
    l = np.array(bars.get('l', [0]*n), float)
    cl = np.array(bars.get('c', [0]*n), float)
    v = np.array(bars.get('v', [0]*n), float)
    
    if n < 100:
        return None
    
    f = np.zeros((n, 20))
    
    # === 第1组：趋势 (4维) ===
    
    # [0] ADX(14) — 真实趋势强度
    f[:, 0] = calc_adx(h, l, cl, 14)
    
    # [1] EMA20-50 cross — 简单趋势方向
    e20 = np.convolve(cl, np.ones(20)/20, mode='same')
    e50 = np.convolve(cl, np.ones(50)/50, mode='same')
    f[:, 1] = (e20 - e50) / np.maximum(e50, 1e-10) * 100
    
    # [2] Price vs EMA80 — 长期位置
    e80 = np.convolve(cl, np.ones(80)/80, mode='same')
    f[:, 2] = (cl - e80) / np.maximum(e80, 1e-10) * 100
    
    # [3] ATR%(14) — 波动率
    atr = np.zeros(n)
    for i in range(1, n):
        tr = max(h[i]-l[i], abs(h[i]-cl[i-1]), abs(l[i]-cl[i-1]))
        atr[i] = tr / cl[i] * 100 if cl[i] > 0 else 1.0
    f[:, 3] = atr
    
    # === 第2组：动量 (5维) ===
    
    # [4] RSI(14) — 超买超卖
    rsi = np.zeros(n)
    for i in range(1, n):
        gains = max(cl[i]-cl[i-1], 0)
        losses = max(cl[i-1]-cl[i], 0)
        if i <= 14:
            avg_gain = gains
            avg_loss = losses
        else:
            avg_gain = (rsi[i-1] * 13 + gains) / 14
            avg_loss = (rsi[i-1] * 13 + losses) / 14
        rsi[i] = 100 - 100/(1 + avg_gain/max(avg_loss, 1e-10)) if avg_loss > 0 else 100
    f[:, 4] = rsi
    
    # [5] MACD hist — 动量
    e12 = np.convolve(cl, np.ones(12)/12, mode='same')
    e26 = np.convolve(cl, np.ones(26)/26, mode='same')
    macd_line = e12 - e26
    signal_line = np.convolve(macd_line, np.ones(9)/9, mode='same')
    f[:, 5] = macd_line - signal_line
    
    # [6] 1bar return — 短动量
    ret1 = np.zeros(n)
    ret1[1:] = (cl[1:] / np.maximum(cl[:-1], 1e-10) - 1) * 100
    f[:, 6] = ret1
    
    # [7] 3bar return — 中动量
    ret3 = np.zeros(n)
    ret3[3:] = (cl[3:] / np.maximum(cl[:-3], 1e-10) - 1) * 100
    f[:, 7] = ret3
    
    # [8] 5bar return — 长动量
    ret5 = np.zeros(n)
    ret5[5:] = (cl[5:] / np.maximum(cl[:-5], 1e-10) - 1) * 100
    f[:, 8] = ret5
    
    # === 第3组：市场上下文 (3维) ===
    
    if btc_bars is not None and 'c' in btc_bars and len(btc_bars['c']) > 0:
        btc_c = np.array(btc_bars['c'], float)
        btc_n = len(btc_c)
        
        # [9] BTC 24h return — 市场方向
        btc_ret24 = np.zeros(n)
        if btc_n >= 288:  # 288根5m = 24h
            for i in range(n):
                # 找到当前bar对应的BTC bar索引
                ts_i = bars['ts'][i] if isinstance(bars['ts'], list) else bars['ts'][i]
                btc_idx = min(int(i * btc_n / max(n, 1)), btc_n - 1)
                if btc_idx >= 288:
                    btc_ret24[i] = (btc_c[btc_idx] / btc_c[btc_idx-288] - 1) * 100
        f[:, 9] = btc_ret24
        
        # [10] Relative strength — 该币收益 - BTC收益
        rel_strength = np.zeros(n)
        for i in range(1, n):
            sym_ret = (cl[i] / max(cl[i-1], 1e-10) - 1) * 100
            btc_idx = min(int(i * btc_n / max(n, 1)), btc_n - 1)
            if btc_idx > 0:
                btc_ret = (btc_c[btc_idx] / max(btc_c[btc_idx-1], 1e-10) - 1) * 100
                rel_strength[i] = sym_ret - btc_ret
        f[:, 10] = rel_strength
    else:
        f[:, 9] = 0
        f[:, 10] = 0
    
    # [11] Market breadth — 默认0（需外部计算后传入）
    f[:, 11] = 0
    
    # [12] Rank — 默认0（需外部计算后传入）
    f[:, 12] = 0
    
    # === 第4组：相对强度 (1维，上面已算) ===
    
    # [13] 保留（兼容35维的index 13）
    f[:, 13] = 0
    
    # === 第5组：时间 (3维) ===
    
    ts_arr = np.array(bars['ts'], dtype=np.int64)
    from datetime import datetime, timezone
    utc_times = ts_arr / 1000
    hours = np.array([datetime.fromtimestamp(t, tz=timezone.utc).hour for t in utc_times])
    
    # [14] Hour sin
    f[:, 14] = np.sin(2*np.pi*hours/24)
    
    # [15] Hour cos
    f[:, 15] = np.cos(2*np.pi*hours/24)
    
    # [16] Session code: 0=亚洲(0-8), 1=欧洲(8-16), 2=美股(16-24)
    f[:, 16] = np.where(hours < 8, 0, np.where(hours < 16, 1, 2))
    
    # === 第6组：价格位置 (3维) ===
    
    # [17] Close vs 20-bar High — 距20根K线高点距离（滚动窗口）
    high20 = np.zeros(n)
    for i in range(n):
        start = max(0, i-20)
        high20[i] = np.max(h[start:i+1])
    f[:, 17] = np.where(high20 > 0, (cl / high20 - 1) * 100, 0)
    
    # [18] Close vs 20-bar Low — 距20根K线低点距离（滚动窗口）
    low20 = np.zeros(n)
    for i in range(n):
        start = max(0, i-20)
        low20[i] = np.min(l[start:i+1])
    f[:, 18] = np.where(low20 > 0, (cl / low20 - 1) * 100, 0)
    
    # [19] Volume ratio — 成交量相对20日均量
    vol_mean20 = np.convolve(v, np.ones(20)/20, mode='same')
    f[:, 19] = np.where(vol_mean20 > 0, (v/vol_mean20 - 1) * 100, 0)
    
    return f


def get_feature_names():
    """返回特征名称列表（用于SHAP/重要性分析）"""
    return [
        'adx_14',           # [0]
        'ema_20_50_cross',  # [1]
        'price_vs_ema80',   # [2]
        'atr_14_pct',       # [3]
        'rsi_14',           # [4]
        'macd_hist',        # [5]
        'ret_1bar',         # [6]
        'ret_3bar',         # [7]
        'ret_5bar',         # [8]
        'btc_ret_24h',      # [9]
        'relative_strength', # [10]
        'market_breadth',   # [11]
        'sym_rank',         # [12]
        'reserved_13',      # [13]
        'hour_sin',         # [14]
        'hour_cos',         # [15]
        'session_code',     # [16]
        'close_vs_high20',  # [17]
        'close_vs_low20',   # [18]
        'volume_ratio',     # [19]
    ]


if __name__ == '__main__':
    # 测试
    ts = list(range(1782758100000, 1782758100000 + 500*300000, 300000))
    n = len(ts)
    test_bars = {
        'ts': ts,
        'o': [100 + i*0.01 for i in range(n)],
        'h': [100.5 + i*0.01 for i in range(n)],
        'l': [99.5 + i*0.01 for i in range(n)],
        'c': [100 + i*0.01 for i in range(n)],
        'v': [1000 + i*10 for i in range(n)],
    }
    feat = extract_feat_v20(test_bars)
    print(f"输出维度: {feat.shape}")
    names = get_feature_names()
    for i, name in enumerate(names):
        print(f"  [{i:2d}] {name:20s} mean={feat[:, i].mean():>8.4f} std={feat[:, i].std():>8.4f}")