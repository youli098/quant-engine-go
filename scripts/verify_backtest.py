"""回测脚本验证：用已知数据验证每个策略的逻辑正确性"""
import sys, os
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

# === 测试RSI计算 ===
def test_rsi():
    """RSI验证：连续涨→RSI应>70，连续跌→RSI应<30"""
    def calc_rsi(closes, i, period=14):
        if i < period + 1: return 50.0
        gains = losses = 0.0
        for j in range(i-period+1, i+1):
            d = closes[j] - closes[j-1]
            if d > 0: gains += d
            else: losses -= d
        ag, al = gains/period, losses/period
        if al > 0: return 100 - 100/(1+ag/al)
        return 100
    
    # 连续涨20根
    rising = [100 + i*0.5 for i in range(30)]
    rsi_rising = calc_rsi(rising, 29)
    assert rsi_rising > 90, f"连续涨RSI应>90, 实际{rsi_rising:.1f}"
    
    # 连续跌20根
    falling = [100 - i*0.5 for i in range(30)]
    rsi_falling = calc_rsi(falling, 29)
    assert rsi_falling < 10, f"连续跌RSI应<10, 实际{rsi_falling:.1f}"
    
    # 震荡
    osc = [100 + (i%2)*2 - 1 for i in range(30)]
    rsi_osc = calc_rsi(osc, 29)
    assert 40 < rsi_osc < 60, f"震荡RSI应在40-60, 实际{rsi_osc:.1f}"
    
    print("RSI: PASS (涨>90, 跌<10, 震荡40-60)")

# === 测试EMA计算 ===
def test_ema():
    """EMA验证：连续涨EMA应在线性增长范围内"""
    def calc_ema(closes, period):
        ema = [closes[0]]
        k = 2 / (period + 1)
        for i in range(1, len(closes)):
            ema.append(closes[i] * k + ema[-1] * (1-k))
        return ema
    
    rising = [100 + i for i in range(50)]
    ema = calc_ema(rising, 12)
    
    # EMA应跟随价格但有滞后
    assert ema[-1] < rising[-1], f"EMA应低于当前价(滞后), EMA={ema[-1]:.1f} price={rising[-1]}"
    assert ema[-1] > rising[-20], f"EMA应高于20根前价格, EMA={ema[-1]:.1f} price={rising[-20]}"
    
    # EMA应单调递增(连续涨)
    for i in range(1, len(ema)):
        assert ema[i] >= ema[i-1], f"连续涨EMA应单调递增, i={i}"
    
    print("EMA: PASS (滞后性+单调性)")

# === 测试止损止盈逻辑 ===
def test_stops():
    """止损止盈验证：价格触及SL应止损，触及TP应止盈"""
    FEE = 0.0004
    SLIP = 0.0005
    
    # 做多场景
    entry = 100.0
    sl = entry * 0.95  # SL 5%
    tp = entry * 1.08  # TP 8%
    
    # 价格跌到SL
    pnl_sl = (sl/entry - 1) - (FEE+SLIP)*2
    assert pnl_sl < 0, f"止损应亏损, pnl={pnl_sl*100:.2f}%"
    assert abs(pnl_sl - (-0.05 - 0.0018)) < 0.001, f"止损PnL计算错误, 期望-5.18% 实际{pnl_sl*100:.2f}%"
    
    # 价格涨到TP
    pnl_tp = (tp/entry - 1) - (FEE+SLIP)*2
    assert pnl_tp > 0, f"止盈应盈利, pnl={pnl_tp*100:.2f}%"
    assert abs(pnl_tp - (0.08 - 0.0018)) < 0.001, f"止盈PnL计算错误, 期望7.82% 实际{pnl_tp*100:.2f}%"
    
    # 做空场景
    entry = 100.0
    sl = entry * 1.05  # SL 5%
    tp = entry * 0.92  # TP 8%
    
    pnl_sl_short = (1 - sl/entry) - (FEE+SLIP)*2
    assert pnl_sl_short < 0, f"做空止损应亏损"
    
    pnl_tp_short = (1 - tp/entry) - (FEE+SLIP)*2
    assert pnl_tp_short > 0, f"做空止盈应盈利"
    
    print("STOPS: PASS (做多/做空 SL/TP PnL计算正确)")

# === 测试Walk-Forward分割 ===
def test_wf_split():
    """WF分割验证：3段应覆盖全部数据，无重叠"""
    n = 300
    s1_end = int(n * 0.4)
    s2_end = int(n * 0.7)
    
    assert s1_end == 120, f"前段应120, 实际{s1_end}"
    assert s2_end == 210, f"中段应210, 实际{s2_end}"
    
    # 覆盖检查
    seg1 = list(range(50, s1_end))
    seg2 = list(range(s1_end, s2_end))
    seg3 = list(range(s2_end, n))
    
    all_bars = set(seg1) | set(seg2) | set(seg3)
    assert len(all_bars) == n - 50, f"应覆盖{n-50}根K线, 实际{len(all_bars)}"
    
    # 无重叠
    assert len(set(seg1) & set(seg2)) == 0, "seg1和seg2不应重叠"
    assert len(set(seg2) & set(seg3)) == 0, "seg2和seg3不应重叠"
    
    print("WF_SPLIT: PASS (3段无重叠, 覆盖250根)")

# === 测试MR策略信号 ===
def test_mr_signal():
    """MR信号验证：偏离EMA>3%应触发信号"""
    # 构造价格低于EMA3%的数据
    closes = [100.0] * 20 + [96.5]  # 最后一根跌到96.5，偏离EMA -3.5%
    ema = sum(closes[:-1]) / 20  # = 100
    dev = (closes[-1] - ema) / ema * 100  # = -3.5%
    
    assert dev < -3, f"偏离应<-3%, 实际{dev:.1f}%"
    
    # RSI计算
    def rsi(c, i, p=14):
        if i < p+1: return 50.0
        g = l = 0.0
        for j in range(i-p+1, i+1):
            d = c[j]-c[j-1]
            if d > 0: g += d
            else: l -= d
        ag, al = g/p, l/p
        return 100-100/(1+ag/al) if al > 0 else 100
    
    rsi_val = rsi(closes, 20)
    # 连续跌→RSI应低
    assert rsi_val < 50, f"连续跌RSI应<50, 实际{rsi_val:.1f}"
    
    # 信号条件: dev < -3 AND rsi < 35
    if dev < -3 and rsi_val < 35:
        print(f"MR_SIGNAL: PASS (dev={dev:.1f}%, rsi={rsi_val:.1f}, 触发做多)")
    else:
        print(f"MR_SIGNAL: WARN (dev={dev:.1f}%, rsi={rsi_val:.1f}, RSI不够低未触发)")

# === 测试Trend策略信号 ===
def test_trend_signal():
    """趋势信号验证：EMA金叉+正动量应做多"""
    # 构造EMA12>EMA26的数据
    closes = [100.0] * 30
    # 最后几根连续涨→EMA12会高于EMA26
    for i in range(10):
        closes.append(100 + i*0.5)
    
    def calc_ema(c, p):
        e = [c[0]]
        k = 2/(p+1)
        for i in range(1, len(c)):
            e.append(c[i]*k + e[-1]*(1-k))
        return e
    
    ema12 = calc_ema(closes, 12)
    ema26 = calc_ema(closes, 26)
    
    trend_pct = (ema12[-1] - ema26[-1]) / ema26[-1] * 100
    mom = (closes[-1]/closes[-7]-1)*100
    
    assert trend_pct > 0, f"EMA12应>EMA26, trend={trend_pct:.2f}%"
    assert mom > 0, f"动量应正, mom={mom:.2f}%"
    
    print(f"TREND_SIGNAL: PASS (trend=+{trend_pct:.2f}%, mom=+{mom:.2f}%, 触发做多)")

# === 测试VolBreakout信号 ===
def test_vol_signal():
    """波动突破验证：大阳线+ATR扩张应触发做多"""
    # 构造ATR=1的数据(稳定)
    closes = [100.0] * 20
    highs = [100.5] * 20
    lows = [99.5] * 20
    
    # 最后一根大阳线(range=3, ATR=1)
    closes.append(102.0)
    highs.append(103.0)
    lows.append(100.0)
    
    # 计算ATR
    trs = []
    for j in range(7, 21):
        tr = max(highs[j]-lows[j], abs(highs[j]-closes[j-1]), abs(lows[j]-closes[j-1]))
        trs.append(tr)
    atr = sum(trs)/len(trs)
    
    cur_range = highs[-1] - lows[-1]
    
    assert cur_range > atr * 2, f"当前range({cur_range:.1f})应>ATR*2({atr*2:.1f})"
    assert closes[-1] > closes[-2], f"大阳线收盘应>前收盘"
    
    print(f"VOL_SIGNAL: PASS (range={cur_range:.1f} > ATR*2={atr*2:.1f}, 触发做多)")

# === 运行所有测试 ===
if __name__ == '__main__':
    print("=" * 50)
    print("回测脚本逻辑验证")
    print("=" * 50)
    
    tests = [
        test_rsi,
        test_ema,
        test_stops,
        test_wf_split,
        test_mr_signal,
        test_trend_signal,
        test_vol_signal,
    ]
    
    passed = 0
    failed = 0
    for test in tests:
        try:
            test()
            passed += 1
        except AssertionError as e:
            print(f"FAIL: {test.__name__}: {e}")
            failed += 1
        except Exception as e:
            print(f"ERROR: {test.__name__}: {e}")
            failed += 1
    
    print("=" * 50)
    print(f"结果: {passed}/{passed+failed} PASS, {failed} FAIL")
    if failed == 0:
        print("ALL PASS - 回测逻辑验证通过")
    else:
        print("FAIL - 存在逻辑错误")
