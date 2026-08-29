#!/usr/bin/env python3
"""5仓位限制回测 - 修复版"""
import numpy as np, json, lightgbm as lgb, time
from collections import defaultdict

# 加载新 precompute
import sys, os
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from ml_train_v3_fast import compute_features

with open('.cache_5m_60d.json', encoding='utf-8') as f:
    raw = json.load(f)
candles = raw['candles']

all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start = min(all_ts)
train_end = g_start + 50 * 86400000
val_end = train_end + 10 * 86400000

cd = {}
for sym in sorted(candles.keys()):
    bars = candles[sym]; ts = np.array(bars['ts']); n = len(ts)
    if n < 200: continue
    mask_t = ts < train_end
    if mask_t.sum() < 100: continue
    train_bars = {k: np.array(v)[mask_t].tolist() for k,v in bars.items()}
    feats_t = compute_features(train_bars)
    if feats_t is None: continue
    mask_o = (ts >= train_end) & (ts < val_end)
    if mask_o.sum() < 50: continue
    oos_bars = {k: np.array(v)[mask_o].tolist() for k,v in bars.items()}
    feats_o = compute_features(oos_bars)
    if feats_o is None: continue
    cd[sym] = {
        'train': {'feats': feats_t, 'c': np.array(train_bars['c']), 'n': feats_t.shape[0]},
        'oos': {'feats': feats_o, 'c': np.array(oos_bars['c']), 'h': np.array(oos_bars['h']), 'l': np.array(oos_bars['l']), 'ts': np.array(oos_bars['ts']), 'n': feats_o.shape[0]}
    }

print(f'precompute: {len(cd)} 币')

booster = lgb.Booster(model_file='ml_v6_results/model_v6.txt')
DEV=2.0; DEV_SHORT=3.0; SL_S=8.0; SL_L=12.0; TP=5.0; MAX_HOLD=120; FEE=0.04; MAX_POS=5

# 收集所有信号
all_signals = []
for sym in cd:
    seg = cd[sym]['oos']
    F = seg['feats'][:seg['n']]
    feat = F[:, :35] if F.shape[1] > 35 else F
    try:
        all_probs = booster.predict(feat)
    except:
        continue
    atrs = feat[:, 6]; devs = np.abs(feat[:, 0])
    c = np.array(seg['c']); h = np.array(seg['h']); l = np.array(seg['l']); ts = np.array(seg['ts'])
    
    for i in range(50, len(c)):
        atr = atrs[i]; dev = devs[i]
        if atr <= 0: continue
        th_l = max(DEV * atr, 0.35); th_s = max(DEV_SHORT * atr, 0.25)
        if dev < th_l and dev < th_s: continue
        prob = all_probs[i]; lp, sp, hp = prob[0], prob[1], prob[2] if len(prob) > 2 else 0
        side = None
        if lp > 0.50 and lp > sp and lp > hp and dev >= th_l: side = 0
        elif sp > 0.50 and sp > lp and sp > hp and dev >= th_s: side = 1
        if side is None: continue
        price = c[i]
        if side == 0:
            sl_pct = max(SL_L * atr, 3.0); tp_pct = max(TP * atr, 3.0)
            sl = price * (1 - sl_pct / 100); tp = price * (1 + tp_pct / 100)
        else:
            sl_pct = max(SL_S * atr, 3.0); tp_pct = max(TP * atr, 3.0)
            sl = price * (1 + sl_pct / 100); tp = price * (1 - tp_pct / 100)
        all_signals.append({
            'sym': sym, 'side': side, 'entry': price, 'sl': sl, 'tp': tp,
            'bar_idx': i, 'ts': ts[i]
        })

all_signals.sort(key=lambda x: x['ts'])
print(f'总信号: {len(all_signals)}')

# 模拟: 按时间顺序处理
# 关键修复: 每个持仓独立跟踪自己的 bar_idx，用该币的价格检查 SL/TP
positions = {}  # sym -> {side, entry, sl, tp, bar_idx, ets}
trades = []
daily_pnl = defaultdict(float)

# 按信号时间顺序处理
for sig in all_signals:
    ts = sig['ts']; sym = sig['sym']
    
    # 检查所有活跃持仓是否需要平仓
    to_close = []
    for psym, pos in list(positions.items()):
        # 用该币自己的价格序列检查
        pseg = cd[psym]['oos']
        p_idx = pos['bar_idx']
        
        # 找到当前 ts 对应的 bar
        cur_idx = np.searchsorted(pseg['ts'], ts)
        if cur_idx >= len(pseg['ts']):
            cur_idx = len(pseg['ts']) - 1
        
        # 从开仓到当前遍历所有 bar
        for check_i in range(pos['bar_idx'] + 1, cur_idx + 1):
            heldMin = (pseg['ts'][check_i] - pseg['ts'][pos['bar_idx']]) / 60000
            high = pseg['h'][check_i]
            low = pseg['l'][check_i]
            close = False
            reason = ""
            
            if heldMin >= MAX_HOLD:
                close = True; reason = "硬超时"
            elif heldMin >= 30:
                if pos['side'] == 0:
                    if high <= pos['sl']:
                        close = True; reason = "SL"
                    elif low >= pos['tp']:
                        close = True; reason = "TP"
                else:
                    if high >= pos['sl']:
                        close = True; reason = "SL"
                    elif low <= pos['tp']:
                        close = True; reason = "TP"
            
            if close:
                price = pseg['c'][check_i]
                if pos['side'] == 0:
                    fpnl = (price / pos['entry'] - 1) * 100 - FEE
                else:
                    fpnl = (1 - price / pos['entry']) * 100 - FEE
                trades.append({'pnl': fpnl, 'side': pos['side'], 'reason': reason, 'day': pseg['ts'][check_i] // 86400000})
                daily_pnl[pseg['ts'][check_i] // 86400000] += fpnl
                to_close.append(psym)
                break
    
    for psym in to_close:
        if psym in positions:
            del positions[psym]
    
    # 处理当前信号
    if sym in positions:
        continue
    if len(positions) >= MAX_POS:
        continue
    
    positions[sym] = {**sig, 'bar_idx': sig['bar_idx']}

print(f'完成')

pnls = np.array([t['pnl'] for t in trades])
buy = pnls[[t['side'] == 0 for t in trades]]; sell = pnls[[t['side'] == 1 for t in trades]]
wins = pnls[pnls > 0]; losses = pnls[pnls <= 0]
pf = wins.sum() / abs(losses.sum()) if len(losses) > 0 else 99
daily_v = list(daily_pnl.values())
win_days = sum(1 for v in daily_v if v > 0)
sharpe = np.array(daily_v).mean() / np.array(daily_v).std() * np.sqrt(252) if len(daily_v) > 1 and np.array(daily_v).std() > 0 else 0
buy_pf = (buy[buy > 0].sum() / abs(buy[buy <= 0].sum())) if len(buy[buy <= 0]) > 0 else 99
sell_pf = (sell[sell > 0].sum() / abs(sell[sell <= 0].sum())) if len(sell[sell <= 0]) > 0 else 99

print(f'\n{"=" * 60}')
print(f'=== 5仓位限制 + 新数据 ===')
print(f'{"=" * 60}')
print(f'总交易: {len(pnls)}, 日均: {len(pnls) // 10}')
print(f'PF: {pf:.2f}')
print(f'胜率: {100 * len(wins) / len(pnls):.1f}%, 均PnL: {pnls.mean():.3f}%')
print(f'做多: PF={buy_pf:.2f}, 胜率={100 * (buy > 0).mean():.1f}%, 笔数={len(buy)}')
print(f'做空: PF={sell_pf:.2f}, 胜率={100 * (sell > 0).mean():.1f}%, 笔数={len(sell)}')
print(f'盈利天数: {win_days}/{len(daily_v)}')
print(f'夏普率: {sharpe:.2f}')
