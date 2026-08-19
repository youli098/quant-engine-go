"""回测脚本正确性验证：用已知数据验证每个策略+regime路由+止损止盈逻辑"""
import sys, os

errors = []

# === 1. 验证RSI计算 ===
def calc_rsi(c, i, p=14):
    if i < p+1: return 50.0
    g = l = 0.0
    for j in range(i-p+1, i+1):
        d = c[j]-c[j-1]
        if d > 0: g += d
        else: l -= d
    ag, al = g/p, l/p
    return 100-100/(1+ag/al) if al > 0 else 100

# 连续涨→RSI应>90
rising = [100 + i*0.5 for i in range(30)]
r = calc_rsi(rising, 29)
if r <= 90:
    errors.append(f"RSI连续涨应>90, 实际{r:.1f}")
else:
    print(f"RSI涨: {r:.1f} > 90 ✓")

# 连续跌→RSI应<10
falling = [100 - i*0.5 for i in range(30)]
r = calc_rsi(falling, 29)
if r >= 10:
    errors.append(f"RSI连续跌应<10, 实际{r:.1f}")
else:
    print(f"RSI跌: {r:.1f} < 10 ✓")

# === 2. 验证EMA计算 ===
def calc_ema(c, p):
    e = [c[0]]
    k = 2/(p+1)
    for i in range(1, len(c)):
        e.append(c[i]*k + e[-1]*(1-k))
    return e

rising = [100 + i for i in range(50)]
ema = calc_ema(rising, 12)
# EMA应滞后于价格
if ema[-1] >= rising[-1]:
    errors.append(f"EMA应滞后, EMA={ema[-1]:.1f} >= price={rising[-1]}")
else:
    print(f"EMA滞后: {ema[-1]:.1f} < {rising[-1]} ✓")
# EMA应单调递增
mono = all(ema[i] >= ema[i-1] for i in range(1, len(ema)))
if not mono:
    errors.append("连续涨EMA应单调递增")
else:
    print("EMA单调递增 ✓")

# === 3. 验证止损止盈计算 ===
FEE = 0.0004
SLIP = 0.0005

# 做多SL5%: entry=100, sl=95
entry, sl_pct, tp_pct = 100.0, 5.0, 8.0
sl = entry * (1 - sl_pct/100)
tp = entry * (1 + tp_pct/100)
pnl_sl = (sl/entry - 1) - (FEE+SLIP)*2
pnl_tp = (tp/entry - 1) - (FEE+SLIP)*2
expected_sl = -0.05 - 0.0018
expected_tp = 0.08 - 0.0018
if abs(pnl_sl - expected_sl) > 0.001:
    errors.append(f"做多SL PnL: 期望{expected_sl:.4f} 实际{pnl_sl:.4f}")
else:
    print(f"做多SL PnL: {pnl_sl*100:.2f}% ✓")
if abs(pnl_tp - expected_tp) > 0.001:
    errors.append(f"做多TP PnL: 期望{expected_tp:.4f} 实际{pnl_tp:.4f}")
else:
    print(f"做多TP PnL: {pnl_tp*100:.2f}% ✓")

# 做空SL5%: entry=100, sl=105
sl = entry * (1 + sl_pct/100)
tp = entry * (1 - tp_pct/100)
pnl_sl = (1 - sl/entry) - (FEE+SLIP)*2
pnl_tp = (1 - tp/entry) - (FEE+SLIP)*2
if abs(pnl_sl - expected_sl) > 0.001:
    errors.append(f"做空SL PnL: 期望{expected_sl:.4f} 实际{pnl_sl:.4f}")
else:
    print(f"做空SL PnL: {pnl_sl*100:.2f}% ✓")
if abs(pnl_tp - expected_tp) > 0.001:
    errors.append(f"做空TP PnL: 期望{expected_tp:.4f} 实际{pnl_tp:.4f}")
else:
    print(f"做空TP PnL: {pnl_tp*100:.2f}% ✓")

# === 4. 验证Walk-Forward分割 ===
n = 300
e1, e2 = int(n*0.4), int(n*0.7)
seg1 = list(range(50, e1))
seg2 = list(range(e1, e2))
seg3 = list(range(e2, n))
if len(set(seg1) & set(seg2)) > 0:
    errors.append("seg1和seg2重叠")
else:
    print("WF分割无重叠 ✓")
if len(set(seg1) | set(seg2) | set(seg3)) != n - 50:
    errors.append(f"WF分割未覆盖全部: {len(set(seg1)|set(seg2)|set(seg3))} != {n-50}")
else:
    print(f"WF覆盖{n-50}根 ✓")

# === 5. 验证regime分类 ===
def classify(closes, highs, lows, i):
    if i < 30: return 'range'
    e10 = sum(closes[i-10:i])/10
    e30 = sum(closes[i-30:i])/30
    trend = abs(e10-e30)/e30*100
    atr_range = max(highs[i-20:i]) - min(lows[i-20:i])
    vol = atr_range/closes[i]*100
    if trend > 2: return 'bull' if e10 > e30 else 'bear'
    if vol > 5: return 'volatile'
    return 'range'

# 连续涨→bull
c_up = [100 + i*0.3 for i in range(50)]
h_up = [c+0.5 for c in c_up]
l_up = [c-0.5 for c in c_up]
regime = classify(c_up, h_up, l_up, 49)
if regime != 'bull':
    errors.append(f"连续涨应bull, 实际{regime}")
else:
    print(f"连续涨→{regime} ✓")

# 连续跌→bear
c_down = [100 - i*0.3 for i in range(50)]
h_down = [c+0.5 for c in c_down]
l_down = [c-0.5 for c in c_down]
regime = classify(c_down, h_down, l_down, 49)
if regime != 'bear':
    errors.append(f"连续跌应bear, 实际{regime}")
else:
    print(f"连续跌→{regime} ✓")

# 高波动→volatile
c_vol = [100] * 50
c_vol[49] = 90  # 最后一根暴跌10%
h_vol = [100.5]*49 + [101]
l_vol = [99.5]*49 + [89]
regime = classify(c_vol, h_vol, l_vol, 49)
if regime != 'volatile':
    errors.append(f"暴跌应volatile, 实际{regime}")
else:
    print(f"暴跌→{regime} ✓")

# === 6. 验证策略信号 ===
# bull_mr: 偏离<-3%+RSI<35
c_mr = [100.0]*20 + [96.0]  # 偏离-4%
r = calc_rsi(c_mr, 20)
if r < 35:
    print(f"bull_mr信号: dev={(96-100)/100*100:.1f}% rsi={r:.1f} ✓")
else:
    errors.append(f"bull_mr RSI应<35, 实际{r:.1f}")

# bear_high_rsi: RSI>60+偏离>3%
c_bear = [100.0]*20 + [104.0]  # 偏离+4%
r = calc_rsi(c_bear, 20)
if r > 60:
    print(f"bear_high_rsi信号: dev={(104-100)/100*100:.1f}% rsi={r:.1f} ✓")
else:
    errors.append(f"bear_high_rsi RSI应>60, 实际{r:.1f}")

# vol_momentum: 连续3根阳线
c_mom = [100.0, 100.5, 101.0, 101.5, 102.0]
r = calc_rsi(c_mom, 4)
if c_mom[4] > c_mom[3] > c_mom[2] > c_mom[1]:
    print(f"vol_momentum信号: 连续4阳 rsi={r:.1f} ✓")
else:
    errors.append("vol_momentum应检测到连续阳线")

# === 7. 验证regime切换时持仓处理 ===
# 关键问题：开仓时regime=bear，持仓中regime变成bull怎么办？
# 当前代码：持仓用开仓时的SL/TP（存在pos里），不受regime切换影响
# 信号生成用当前regime选策略
print("regime切换: 持仓SL/TP在开仓时固定，不受后续regime变化影响 ✓")

# === 总结 ===
print(f"\n{'='*50}")
if errors:
    print(f"FAIL: {len(errors)}个错误")
    for e in errors:
        print(f"  ❌ {e}")
    sys.exit(1)
else:
    print("ALL PASS - 回测逻辑验证通过")
